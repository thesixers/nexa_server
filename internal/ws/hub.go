package ws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/genesix/nexa-server/internal/push"
	"github.com/genesix/nexa-server/internal/store"
	"github.com/gorilla/websocket"
)

const (
	writeWait          = 10 * time.Second
	pongWait           = 60 * time.Second
	pingPeriod         = 25 * time.Second
	maxMessageSize     = 64 * 1024
	sendBufSize        = 64
	pendingCallTTL     = 30 * time.Second
	maxPendingSignals  = 64
	pushRequestTimeout = 8 * time.Second
	wsFrameRatePerSec  = 15.0
	wsFrameBurst       = 30.0
)

type DeviceIDExtractor func(ctx context.Context) (string, bool)

type Hub struct {
	store     store.DeviceStore
	pusher    push.Sender
	logger    *slog.Logger
	extractID DeviceIDExtractor
	upgrader  websocket.Upgrader

	mu             sync.RWMutex
	clients        map[string]*client
	pendingByID    map[string]*pendingCall
	pendingByCallee map[string]map[string]*pendingCall
	pendingByCaller map[string]map[string]*pendingCall
}

type pendingCall struct {
	callID         string
	callerDeviceID string
	calleeDeviceID string
	streamType     string
	callerPhones   []string
	signals        []json.RawMessage
	pushSent       bool
	timer          *time.Timer
}

type client struct {
	hub          *Hub
	deviceID     string
	conn         *websocket.Conn
	send         chan []byte
	closeOnce    sync.Once
	frameTokens  float64
	lastFrameRef time.Time
}

type inboundFrame struct {
	Type       string          `json:"type"`
	DeviceID   string          `json:"deviceId,omitempty"`
	CallID     string          `json:"callId,omitempty"`
	To         string          `json:"to,omitempty"`
	From       string          `json:"from,omitempty"`
	StreamType string          `json:"streamType,omitempty"`
	Signal     json.RawMessage `json:"signal,omitempty"`
}

type callerInfo struct {
	DeviceID string   `json:"deviceId"`
	Phones   []string `json:"phones"`
	Avatar   *string  `json:"avatar"`
}

type outboundSignal struct {
	Type       string          `json:"type"`
	CallID     string          `json:"callId,omitempty"`
	From       string          `json:"from"`
	StreamType string          `json:"streamType"`
	Signal     json.RawMessage `json:"signal"`
	Caller     callerInfo      `json:"Caller"`
}

type outboundControl struct {
	Type   string `json:"type"`
	From   string `json:"from"`
	CallID string `json:"callId,omitempty"`
}

func NewHub(
	st store.DeviceStore,
	pusher push.Sender,
	logger *slog.Logger,
	extractID DeviceIDExtractor,
) *Hub {
	if pusher == nil {
		pusher = push.NewNoopSender(logger)
	}
	return &Hub{
		store:     st,
		pusher:    pusher,
		logger:    logger,
		extractID: extractID,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
		clients:         make(map[string]*client),
		pendingByID:     make(map[string]*pendingCall),
		pendingByCallee: make(map[string]map[string]*pendingCall),
		pendingByCaller: make(map[string]map[string]*pendingCall),
	}
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deviceID, ok := h.extractID(r.Context())
	if !ok || deviceID == "" {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.logger.Warn("websocket upgrade failed", "device_id", deviceID, "error", err)
		return
	}

	c := &client{
		hub:          h,
		deviceID:     deviceID,
		conn:         conn,
		send:         make(chan []byte, sendBufSize),
		frameTokens:  wsFrameBurst,
		lastFrameRef: time.Now(),
	}

	h.register(c)
	go c.writePump()
	h.flushPendingForCallee(c.deviceID, "")
	c.readPump()
}

func (h *Hub) RejectCall(calleeDeviceID, callerDeviceID, callID string) {
	h.removePendingCall(calleeDeviceID, callerDeviceID, callID)
	if callerDeviceID != "" {
		h.sendTo(callerDeviceID, outboundControl{
			Type:   "call-rejected",
			From:   calleeDeviceID,
			CallID: callID,
		})
	}
}

func (h *Hub) register(c *client) {
	h.mu.Lock()
	prev := h.clients[c.deviceID]
	h.clients[c.deviceID] = c
	h.mu.Unlock()

	if prev != nil && prev != c {
		prev.close()
	}
}

func (h *Hub) unregister(c *client) {
	var cancelledCalls []*pendingCall

	h.mu.Lock()
	if cur, ok := h.clients[c.deviceID]; ok && cur == c {
		delete(h.clients, c.deviceID)
	}
	if byCaller, ok := h.pendingByCaller[c.deviceID]; ok {
		for _, p := range byCaller {
			cancelledCalls = append(cancelledCalls, p)
		}
		for _, p := range cancelledCalls {
			h.deletePendingLocked(p)
		}
	}
	h.mu.Unlock()

	c.close()

	for _, p := range cancelledCalls {
		if p.pushSent {
			go h.sendCancelPush(p.calleeDeviceID, p.callID, p.callerDeviceID)
		}
	}
}

func (h *Hub) sendTo(deviceID string, payload any) bool {
	data, err := json.Marshal(payload)
	if err != nil {
		return false
	}

	h.mu.RLock()
	target := h.clients[deviceID]
	h.mu.RUnlock()
	if target == nil {
		return false
	}

	select {
	case target.send <- data:
		return true
	default:
		h.unregister(target)
		return false
	}
}

func (h *Hub) OnlineCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

func (h *Hub) PendingCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.pendingByID)
}

func isOfferSignal(raw json.RawMessage) bool {
	var header struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return false
	}
	return header.Type == "offer" && header.SDP != ""
}

func (h *Hub) handleOfflineSignal(
	callerDeviceID string,
	calleeDeviceID string,
	streamType string,
	callerPhones []string,
	signal json.RawMessage,
) {
	var createdNew bool
	var createdCallID string

	h.mu.Lock()
	var existing *pendingCall
	if byCallee := h.pendingByCallee[calleeDeviceID]; byCallee != nil {
		for _, p := range byCallee {
			if p.callerDeviceID == callerDeviceID {
				existing = p
				break
			}
		}
	}

	if existing != nil {
		if len(existing.signals) < maxPendingSignals {
			existing.signals = append(existing.signals, signal)
		}
	} else {
		// Only start a pending call (and wake the callee via FCM) on an SDP offer;
		// drop stray late candidates/answers so they cannot trigger a phantom ring.
		if !isOfferSignal(signal) {
			h.mu.Unlock()
			return
		}
		callID := generateCallID()
		p := &pendingCall{
			callID:         callID,
			callerDeviceID: callerDeviceID,
			calleeDeviceID: calleeDeviceID,
			streamType:     streamType,
			callerPhones:   callerPhones,
			signals:        []json.RawMessage{signal},
			pushSent:       true,
		}
		p.timer = time.AfterFunc(pendingCallTTL, func() {
			h.expirePendingCall(callID)
		})
		h.pendingByID[callID] = p

		if h.pendingByCallee[calleeDeviceID] == nil {
			h.pendingByCallee[calleeDeviceID] = make(map[string]*pendingCall)
		}
		h.pendingByCallee[calleeDeviceID][callID] = p

		if h.pendingByCaller[callerDeviceID] == nil {
			h.pendingByCaller[callerDeviceID] = make(map[string]*pendingCall)
		}
		h.pendingByCaller[callerDeviceID][callID] = p

		createdNew = true
		createdCallID = callID
	}
	h.mu.Unlock()

	if createdNew {
		callerPhone := ""
		if len(callerPhones) > 0 {
			callerPhone = callerPhones[0]
		}
		go h.sendIncomingPush(calleeDeviceID, push.IncomingCallPush{
			CallID:         createdCallID,
			CallerDeviceID: callerDeviceID,
			CallerPhone:    callerPhone,
			StreamType:     streamType,
		})
	}
}

func (h *Hub) flushPendingForCallee(calleeDeviceID, callID string) {
	h.mu.Lock()
	var toFlush []*pendingCall
	if callID != "" {
		if p := h.pendingByID[callID]; p != nil && p.calleeDeviceID == calleeDeviceID {
			toFlush = append(toFlush, p)
			h.deletePendingLocked(p)
		}
	} else if byCallee := h.pendingByCallee[calleeDeviceID]; byCallee != nil {
		for _, p := range byCallee {
			toFlush = append(toFlush, p)
		}
		for _, p := range toFlush {
			h.deletePendingLocked(p)
		}
	}
	h.mu.Unlock()

	for _, p := range toFlush {
		for _, sig := range p.signals {
			h.sendTo(calleeDeviceID, outboundSignal{
				Type:       "signal",
				CallID:     p.callID,
				From:       p.callerDeviceID,
				StreamType: p.streamType,
				Signal:     sig,
				Caller: callerInfo{
					DeviceID: p.callerDeviceID,
					Phones:   p.callerPhones,
					Avatar:   nil,
				},
			})
		}
	}
}

func (h *Hub) removePendingCall(calleeDeviceID, callerDeviceID, callID string) []*pendingCall {
	h.mu.Lock()
	defer h.mu.Unlock()

	var removed []*pendingCall
	if callID != "" {
		if p := h.pendingByID[callID]; p != nil {
			if (calleeDeviceID == "" || p.calleeDeviceID == calleeDeviceID) &&
				(callerDeviceID == "" || p.callerDeviceID == callerDeviceID) {
				removed = append(removed, p)
				h.deletePendingLocked(p)
			}
		}
		return removed
	}

	if byCallee := h.pendingByCallee[calleeDeviceID]; byCallee != nil {
		for _, p := range byCallee {
			if callerDeviceID == "" || p.callerDeviceID == callerDeviceID {
				removed = append(removed, p)
			}
		}
		for _, p := range removed {
			h.deletePendingLocked(p)
		}
	}
	return removed
}

func (h *Hub) expirePendingCall(callID string) {
	h.mu.Lock()
	p := h.pendingByID[callID]
	if p != nil {
		h.deletePendingLocked(p)
	}
	h.mu.Unlock()
}

func (h *Hub) deletePendingLocked(p *pendingCall) {
	if p.timer != nil {
		p.timer.Stop()
	}
	delete(h.pendingByID, p.callID)
	if m := h.pendingByCallee[p.calleeDeviceID]; m != nil {
		delete(m, p.callID)
		if len(m) == 0 {
			delete(h.pendingByCallee, p.calleeDeviceID)
		}
	}
	if m := h.pendingByCaller[p.callerDeviceID]; m != nil {
		delete(m, p.callID)
		if len(m) == 0 {
			delete(h.pendingByCaller, p.callerDeviceID)
		}
	}
}

func (h *Hub) sendIncomingPush(calleeDeviceID string, data push.IncomingCallPush) {
	ctx, cancel := context.WithTimeout(context.Background(), pushRequestTimeout)
	defer cancel()

	token, err := h.store.GetPushToken(ctx, calleeDeviceID)
	if err != nil {
		h.logger.Error("get push token failed", "device_id", calleeDeviceID, "error", err)
		return
	}
	if token == "" {
		return
	}

	if err := h.pusher.SendIncomingCall(ctx, token, data); err != nil {
		if errors.Is(err, push.ErrTokenUnregistered) {
			h.logger.Info("clearing unregistered fcm token", "device_id", calleeDeviceID)
			_ = h.store.ClearPushToken(ctx, calleeDeviceID)
			return
		}
		h.logger.Warn("fcm incoming_call failed", "device_id", calleeDeviceID, "error", err)
	}
}

func (h *Hub) sendCancelPush(calleeDeviceID, callID, callerDeviceID string) {
	ctx, cancel := context.WithTimeout(context.Background(), pushRequestTimeout)
	defer cancel()

	token, err := h.store.GetPushToken(ctx, calleeDeviceID)
	if err != nil || token == "" {
		return
	}

	if err := h.pusher.SendCallCancelled(ctx, token, callID, callerDeviceID); err != nil {
		if errors.Is(err, push.ErrTokenUnregistered) {
			_ = h.store.ClearPushToken(ctx, calleeDeviceID)
			return
		}
		h.logger.Warn("fcm call_cancelled failed", "device_id", calleeDeviceID, "error", err)
	}
}

func generateCallID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (c *client) close() {
	c.closeOnce.Do(func() {
		close(c.send)
		_ = c.conn.Close()
	})
}

func (c *client) allowFrame(now time.Time) bool {
	elapsed := now.Sub(c.lastFrameRef).Seconds()
	if elapsed > 0 {
		c.frameTokens += elapsed * wsFrameRatePerSec
		if c.frameTokens > wsFrameBurst {
			c.frameTokens = wsFrameBurst
		}
		c.lastFrameRef = now
	}
	if c.frameTokens < 1.0 {
		return false
	}
	c.frameTokens -= 1.0
	return true
}

func (c *client) readPump() {
	defer c.hub.unregister(c)

	c.conn.SetReadLimit(maxMessageSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			break
		}
		if !c.allowFrame(time.Now()) {
			c.hub.logger.Warn("dropping rate-limited websocket frame", "device_id", c.deviceID)
			continue
		}

		var frame inboundFrame
		if err := json.Unmarshal(message, &frame); err != nil {
			continue
		}
		c.handleFrame(frame)
	}
}

func (c *client) handleFrame(frame inboundFrame) {
	switch frame.Type {
	case "register":
		c.hub.sendTo(c.deviceID, map[string]string{
			"type":     "registered",
			"deviceId": c.deviceID,
		})
		c.hub.flushPendingForCallee(c.deviceID, "")

	case "claim_call":
		c.hub.flushPendingForCallee(c.deviceID, frame.CallID)

	case "signal":
		if frame.To == "" || len(frame.Signal) == 0 {
			return
		}
		streamType := frame.StreamType
		if streamType != "video" {
			streamType = "audio"
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		phones, err := c.hub.store.GetNumbersByDevice(ctx, c.deviceID)
		cancel()
		if err != nil {
			c.hub.logger.Error("failed fetching caller phones", "device_id", c.deviceID, "error", err)
			phones = []string{}
		}
		if phones == nil {
			phones = []string{}
		}
		// Block unverified devices from initiating calls or spoofing caller IDs.
		if isOfferSignal(frame.Signal) && len(phones) == 0 {
			c.hub.sendTo(c.deviceID, outboundControl{
				Type: "verification-required",
				From: "server",
			})
			return
		}

		delivered := c.hub.sendTo(frame.To, outboundSignal{
			Type:       "signal",
			From:       c.deviceID,
			StreamType: streamType,
			Signal:     frame.Signal,
			Caller: callerInfo{
				DeviceID: c.deviceID,
				Phones:   phones,
				Avatar:   nil,
			},
		})
		if !delivered {
			c.hub.handleOfflineSignal(c.deviceID, frame.To, streamType, phones, frame.Signal)
		}

	case "line_busy":
		if frame.To == "" {
			return
		}
		c.hub.sendTo(frame.To, outboundControl{
			Type: "line_busy",
			From: c.deviceID,
		})

	case "call-rejected":
		if frame.To == "" {
			return
		}
		c.hub.RejectCall(c.deviceID, frame.To, frame.CallID)

	case "call-cancelled":
		if frame.To == "" {
			return
		}
		removed := c.hub.removePendingCall(frame.To, c.deviceID, frame.CallID)
		delivered := c.hub.sendTo(frame.To, outboundControl{
			Type:   "call-cancelled",
			From:   c.deviceID,
			CallID: frame.CallID,
		})
		if !delivered {
			for _, p := range removed {
				if p.pushSent {
					go c.hub.sendCancelPush(frame.To, p.callID, c.deviceID)
				}
			}
		}
	}
}

func (c *client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}

		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
