package ws_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genesix/nexa-server/internal/httpapi"
	"github.com/genesix/nexa-server/internal/push"
	"github.com/genesix/nexa-server/internal/testutil"
	"github.com/genesix/nexa-server/internal/ws"
	"github.com/gorilla/websocket"
)

type spyPusher struct {
	mu           sync.Mutex
	incoming     []push.IncomingCallPush
	cancelled    []string
	returnErr    error
	incomingChan chan push.IncomingCallPush
	cancelChan   chan string
}

func newSpyPusher() *spyPusher {
	return &spyPusher{
		incomingChan: make(chan push.IncomingCallPush, 8),
		cancelChan:   make(chan string, 8),
	}
}

func (s *spyPusher) SendIncomingCall(_ context.Context, _ string, call push.IncomingCallPush) error {
	s.mu.Lock()
	s.incoming = append(s.incoming, call)
	err := s.returnErr
	s.mu.Unlock()
	s.incomingChan <- call
	return err
}

func (s *spyPusher) SendCallCancelled(_ context.Context, _ string, callID, _ string) error {
	s.mu.Lock()
	s.cancelled = append(s.cancelled, callID)
	s.mu.Unlock()
	s.cancelChan <- callID
	return nil
}

func authHeaders(deviceID, secret string) http.Header {
	h := http.Header{}
	h.Set("x-device-id", deviceID)
	h.Set("x-secret", secret)
	h.Set("x-timestamp", strconv.FormatInt(time.Now().UnixMilli(), 10))
	return h
}

func TestWebSocketSignalingAndControls(t *testing.T) {
	st := testutil.NewMemoryStore()
	_ = st.RegisterDevice(context.Background(), "dev_A", testutil.HashSecret("sec_A"), []string{"+2348011111111"}, "")
	_ = st.RegisterDevice(context.Background(), "dev_B", testutil.HashSecret("sec_B"), []string{"+2348022222222"}, "")
	st.MarkVerifiedForTest("dev_A", "+2348011111111")
	st.MarkVerifiedForTest("dev_B", "+2348022222222")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := ws.NewHub(st, nil, logger, httpapi.DeviceIDFromContext)
	api := httpapi.NewServer(st, hub, hub, logger, "/nexa")

	ts := httptest.NewServer(api.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/nexa/ws"

	// Unauthenticated upgrade must be rejected
	_, unauthResp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil || unauthResp == nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated ws dial, err=%v resp=%v", err, unauthResp)
	}

	connA, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("dev_A", "sec_A"))
	if err != nil {
		t.Fatalf("dial dev_A: %v", err)
	}
	defer connA.Close()

	connB, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("dev_B", "sec_B"))
	if err != nil {
		t.Fatalf("dial dev_B: %v", err)
	}
	defer connB.Close()

	if err := connA.WriteJSON(map[string]any{
		"type":       "signal",
		"to":         "dev_B",
		"from":       "dev_A",
		"streamType": "video",
		"signal": map[string]any{
			"type": "offer",
			"sdp":  "v=0\r\n",
		},
	}); err != nil {
		t.Fatalf("write signal: %v", err)
	}

	_ = connB.SetReadDeadline(time.Now().Add(3 * time.Second))
	var received struct {
		Type       string          `json:"type"`
		From       string          `json:"from"`
		StreamType string          `json:"streamType"`
		Signal     json.RawMessage `json:"signal"`
		Caller     struct {
			DeviceID string   `json:"deviceId"`
			Phones   []string `json:"phones"`
		} `json:"Caller"`
	}
	if err := connB.ReadJSON(&received); err != nil {
		t.Fatalf("read signal on dev_B: %v", err)
	}
	if received.Type != "signal" || received.From != "dev_A" || received.StreamType != "video" {
		t.Fatalf("unexpected signal envelope: %+v", received)
	}
	if received.Caller.DeviceID != "dev_A" || len(received.Caller.Phones) != 1 || received.Caller.Phones[0] != "+2348011111111" {
		t.Fatalf("unexpected Caller payload: %+v", received.Caller)
	}

	if err := connB.WriteJSON(map[string]any{
		"type": "call-rejected",
		"to":   "dev_A",
		"from": "dev_B",
	}); err != nil {
		t.Fatalf("write call-rejected: %v", err)
	}

	_ = connA.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ctrl struct {
		Type string `json:"type"`
		From string `json:"from"`
	}
	if err := connA.ReadJSON(&ctrl); err != nil {
		t.Fatalf("read call-rejected on dev_A: %v", err)
	}
	if ctrl.Type != "call-rejected" || ctrl.From != "dev_B" {
		t.Fatalf("unexpected control payload: %+v", ctrl)
	}
}

func TestOfflineBufferPushWakeupAndFlushOnConnect(t *testing.T) {
	st := testutil.NewMemoryStore()
	_ = st.RegisterDevice(context.Background(), "caller_1", testutil.HashSecret("sec_1"), []string{"+2348011111111"}, "")
	_ = st.RegisterDevice(context.Background(), "callee_2", testutil.HashSecret("sec_2"), []string{"+2348022222222"}, "fcm_token_callee")
	st.MarkVerifiedForTest("caller_1", "+2348011111111")
	st.MarkVerifiedForTest("callee_2", "+2348022222222")

	spy := newSpyPusher()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := ws.NewHub(st, spy, logger, httpapi.DeviceIDFromContext)
	api := httpapi.NewServer(st, hub, hub, logger, "/nexa")

	ts := httptest.NewServer(api.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/nexa/ws"

	connCaller, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("caller_1", "sec_1"))
	if err != nil {
		t.Fatalf("dial caller: %v", err)
	}
	defer connCaller.Close()

	// Callee is offline: send offer
	if err := connCaller.WriteJSON(map[string]any{
		"type":       "signal",
		"to":         "callee_2",
		"streamType": "audio",
		"signal": map[string]any{
			"type": "offer",
			"sdp":  "v=0\r\noffer-sdp",
		},
	}); err != nil {
		t.Fatalf("write offline signal: %v", err)
	}

	var pushed push.IncomingCallPush
	select {
	case pushed = <-spy.incomingChan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for FCM incoming_call push")
	}
	if pushed.CallerDeviceID != "caller_1" || pushed.CallerPhone != "+2348011111111" || pushed.CallID == "" {
		t.Fatalf("unexpected FCM payload: %+v", pushed)
	}

	// Callee wakes up from FCM and connects WebSocket
	connCallee, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("callee_2", "sec_2"))
	if err != nil {
		t.Fatalf("dial callee: %v", err)
	}
	defer connCallee.Close()

	_ = connCallee.SetReadDeadline(time.Now().Add(2 * time.Second))
	var flushed struct {
		Type   string          `json:"type"`
		CallID string          `json:"callId"`
		From   string          `json:"from"`
		Signal json.RawMessage `json:"signal"`
	}
	if err := connCallee.ReadJSON(&flushed); err != nil {
		t.Fatalf("expected buffered offer flushed on connect: %v", err)
	}
	if flushed.Type != "signal" || flushed.CallID != pushed.CallID || flushed.From != "caller_1" {
		t.Fatalf("unexpected flushed signal: %+v", flushed)
	}
	if hub.PendingCount() != 0 {
		t.Fatalf("expected pending buffer empty after flush, got %d", hub.PendingCount())
	}
}

func TestCallerCancelAndRestReject(t *testing.T) {
	st := testutil.NewMemoryStore()
	_ = st.RegisterDevice(context.Background(), "caller_1", testutil.HashSecret("sec_1"), []string{"+2348011111111"}, "")
	_ = st.RegisterDevice(context.Background(), "callee_2", testutil.HashSecret("sec_2"), []string{"+2348022222222"}, "fcm_token_callee")
	st.MarkVerifiedForTest("caller_1", "+2348011111111")
	st.MarkVerifiedForTest("callee_2", "+2348022222222")

	spy := newSpyPusher()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := ws.NewHub(st, spy, logger, httpapi.DeviceIDFromContext)
	api := httpapi.NewServer(st, hub, hub, logger, "/nexa")

	ts := httptest.NewServer(api.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/nexa/ws"
	connCaller, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("caller_1", "sec_1"))
	if err != nil {
		t.Fatalf("dial caller: %v", err)
	}
	defer connCaller.Close()

	// Send offline signal
	_ = connCaller.WriteJSON(map[string]any{
		"type":       "signal",
		"to":         "callee_2",
		"streamType": "audio",
		"signal":     map[string]any{"type": "offer", "sdp": "v=0"},
	})
	pushed := <-spy.incomingChan

	// Caller cancels before callee connects
	_ = connCaller.WriteJSON(map[string]any{
		"type": "call-cancelled",
		"to":   "callee_2",
	})

	select {
	case cancelID := <-spy.cancelChan:
		if cancelID != pushed.CallID {
			t.Fatalf("expected cancel for %s, got %s", pushed.CallID, cancelID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected cancel push")
	}

	// Send another offline signal, then callee rejects via REST /call/reject
	_ = connCaller.WriteJSON(map[string]any{
		"type":       "signal",
		"to":         "callee_2",
		"streamType": "audio",
		"signal":     map[string]any{"type": "offer", "sdp": "v=0"},
	})
	pushed2 := <-spy.incomingChan

	body, _ := json.Marshal(map[string]string{
		"call_id": pushed2.CallID,
		"to":      "caller_1",
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/nexa/call/reject", bytes.NewReader(body))
	req.Header = authHeaders("callee_2", "sec_2")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("REST /call/reject failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	_ = connCaller.SetReadDeadline(time.Now().Add(2 * time.Second))
	var rej struct {
		Type   string `json:"type"`
		From   string `json:"from"`
		CallID string `json:"callId"`
	}
	if err := connCaller.ReadJSON(&rej); err != nil {
		t.Fatalf("expected call-rejected relayed to caller: %v", err)
	}
	if rej.Type != "call-rejected" || rej.From != "callee_2" || rej.CallID != pushed2.CallID {
		t.Fatalf("unexpected reject frame: %+v", rej)
	}
}

func TestOfflineTrickleIceBufferingAndOrphanCandidateIgnored(t *testing.T) {
	st := testutil.NewMemoryStore()
	_ = st.RegisterDevice(context.Background(), "caller_1", testutil.HashSecret("sec_1"), []string{"+2348011111111"}, "")
	_ = st.RegisterDevice(context.Background(), "callee_2", testutil.HashSecret("sec_2"), []string{"+2348022222222"}, "fcm_token_callee")
	st.MarkVerifiedForTest("caller_1", "+2348011111111")
	st.MarkVerifiedForTest("callee_2", "+2348022222222")

	spy := newSpyPusher()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := ws.NewHub(st, spy, logger, httpapi.DeviceIDFromContext)
	api := httpapi.NewServer(st, hub, hub, logger, "/nexa")

	ts := httptest.NewServer(api.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/nexa/ws"
	connCaller, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("caller_1", "sec_1"))
	if err != nil {
		t.Fatalf("dial caller: %v", err)
	}
	defer connCaller.Close()

	// Stray candidate with no active pending call must not buffer or trigger FCM push
	if err := connCaller.WriteJSON(map[string]any{
		"type":       "signal",
		"to":         "callee_2",
		"streamType": "audio",
		"signal": map[string]any{
			"type": "candidate",
			"candidate": map[string]any{
				"candidate":     "candidate:orphan 1 udp 2122260223 10.0.0.1 50000 typ host",
				"sdpMid":        "0",
				"sdpMLineIndex": 0,
			},
		},
	}); err != nil {
		t.Fatalf("write orphan candidate: %v", err)
	}
	select {
	case unexpected := <-spy.incomingChan:
		t.Fatalf("orphan candidate must not trigger FCM push, got %+v", unexpected)
	case <-time.After(150 * time.Millisecond):
	}
	if hub.PendingCount() != 0 {
		t.Fatalf("expected 0 pending calls after orphan candidate, got %d", hub.PendingCount())
	}

	// Send offer followed by two trickled candidates while callee is offline
	signalsToSend := []map[string]any{
		{"type": "offer", "sdp": "v=0\r\na=ice-options:trickle\r\n"},
		{
			"type": "candidate",
			"candidate": map[string]any{
				"candidate":     "candidate:1 1 udp 2122260223 10.0.0.1 50001 typ host",
				"sdpMid":        "0",
				"sdpMLineIndex": 0,
			},
		},
		{
			"type": "candidate",
			"candidate": map[string]any{
				"candidate":     "candidate:2 1 udp 1686052607 203.0.113.5 50002 typ srflx",
				"sdpMid":        "0",
				"sdpMLineIndex": 0,
			},
		},
	}
	for _, sig := range signalsToSend {
		if err := connCaller.WriteJSON(map[string]any{
			"type":       "signal",
			"to":         "callee_2",
			"streamType": "video",
			"signal":     sig,
		}); err != nil {
			t.Fatalf("write signal %v: %v", sig["type"], err)
		}
	}

	var pushed push.IncomingCallPush
	select {
	case pushed = <-spy.incomingChan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for offer FCM push")
	}

	// Callee connects and must receive [offer, cand1, cand2] in exact order
	connCallee, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("callee_2", "sec_2"))
	if err != nil {
		t.Fatalf("dial callee: %v", err)
	}
	defer connCallee.Close()

	_ = connCallee.SetReadDeadline(time.Now().Add(2 * time.Second))
	expectedTypes := []string{"offer", "candidate", "candidate"}
	expectedCands := []string{"", "candidate:1 1 udp 2122260223 10.0.0.1 50001 typ host", "candidate:2 1 udp 1686052607 203.0.113.5 50002 typ srflx"}
	for i, wantType := range expectedTypes {
		var frame struct {
			CallID string `json:"callId"`
			Signal struct {
				Type      string `json:"type"`
				Candidate struct {
					Candidate string `json:"candidate"`
				} `json:"candidate"`
			} `json:"signal"`
		}
		if err := connCallee.ReadJSON(&frame); err != nil {
			t.Fatalf("read flushed frame %d: %v", i, err)
		}
		if frame.CallID != pushed.CallID {
			t.Fatalf("frame %d callId=%q want %q", i, frame.CallID, pushed.CallID)
		}
		if frame.Signal.Type != wantType {
			t.Fatalf("frame %d type=%q want %q", i, frame.Signal.Type, wantType)
		}
		if i > 0 && frame.Signal.Candidate.Candidate != expectedCands[i] {
			t.Fatalf("frame %d candidate=%q want %q", i, frame.Signal.Candidate.Candidate, expectedCands[i])
		}
	}

	// Verify only 1 FCM push was sent across offer + both candidates
	select {
	case extra := <-spy.incomingChan:
		t.Fatalf("expected exactly 1 FCM push, got extra %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestUnverifiedDeviceOfferBlockedOnWebSocket(t *testing.T) {
	st := testutil.NewMemoryStore()
	_ = st.RegisterDevice(context.Background(), "unverified_1", testutil.HashSecret("sec_u"), []string{"+2348099900001"}, "")
	_ = st.RegisterDevice(context.Background(), "callee_2", testutil.HashSecret("sec_2"), []string{"+2348022222222"}, "fcm_token_callee")
	st.MarkVerifiedForTest("callee_2", "+2348022222222")

	spy := newSpyPusher()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := ws.NewHub(st, spy, logger, httpapi.DeviceIDFromContext)
	api := httpapi.NewServer(st, hub, hub, logger, "/nexa")

	ts := httptest.NewServer(api.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/nexa/ws"
	connCaller, _, err := websocket.DefaultDialer.Dial(wsURL, authHeaders("unverified_1", "sec_u"))
	if err != nil {
		t.Fatalf("dial unverified caller: %v", err)
	}
	defer connCaller.Close()

	_ = connCaller.WriteJSON(map[string]any{
		"type":       "signal",
		"to":         "callee_2",
		"streamType": "audio",
		"signal":     map[string]any{"type": "offer", "sdp": "v=0\r\n"},
	})

	_ = connCaller.SetReadDeadline(time.Now().Add(2 * time.Second))
	var ctrl struct {
		Type string `json:"type"`
	}
	if err := connCaller.ReadJSON(&ctrl); err != nil {
		t.Fatalf("expected verification-required frame: %v", err)
	}
	if ctrl.Type != "verification-required" {
		t.Fatalf("expected verification-required, got %+v", ctrl)
	}
	if hub.PendingCount() != 0 {
		t.Fatalf("expected 0 pending calls for blocked offer, got %d", hub.PendingCount())
	}
}
