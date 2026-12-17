package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/genesix/nexa-server/internal/testutil"
)

func newTestAPI(t *testing.T) (*Server, *testutil.MemoryStore) {
	t.Helper()
	st := testutil.NewMemoryStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(st, nil, nil, logger, "/nexa")
	return srv, st
}

func signedReq(method, target string, body any, deviceID, secret string, ts time.Time) *http.Request {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	if deviceID != "" {
		req.Header.Set("x-device-id", deviceID)
	}
	if secret != "" {
		req.Header.Set("x-secret", secret)
	}
	if !ts.IsZero() {
		req.Header.Set("x-timestamp", strconv.FormatInt(ts.UnixMilli(), 10))
	}
	return req
}

func TestRegisterAndLookupFlow(t *testing.T) {
	srv, _ := newTestAPI(t)
	handler := srv.Handler()

	secretA := "secret_a"
	regResp := httptest.NewRecorder()
	handler.ServeHTTP(regResp, signedReq(
		http.MethodPost,
		"/nexa/device/register",
		map[string]any{
			"device_id":     "dev_A",
			"hashed_secret": testutil.HashSecret(secretA),
			"numbers":       []string{"+2348011111111"},
		},
		"", "", time.Time{},
	))
	if regResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on register, got %d: %s", regResp.Code, regResp.Body.String())
	}

	lookupResp := httptest.NewRecorder()
	handler.ServeHTTP(lookupResp, signedReq(
		http.MethodGet,
		"/nexa/lookup?numbers=%2B2348011111111,%2B14155550100",
		nil,
		"dev_A", secretA, time.Now(),
	))
	if lookupResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on lookup, got %d: %s", lookupResp.Code, lookupResp.Body.String())
	}

	var parsed struct {
		Results map[string]*string `json:"results"`
	}
	if err := json.Unmarshal(lookupResp.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal lookup: %v", err)
	}
	if parsed.Results["+2348011111111"] == nil || *parsed.Results["+2348011111111"] != "dev_A" {
		t.Fatalf("expected +2348011111111 -> dev_A, got %+v", parsed.Results)
	}
	if val, exists := parsed.Results["+14155550100"]; !exists || val != nil {
		t.Fatalf("expected +14155550100 -> null, got exists=%v val=%v", exists, val)
	}
}

func TestAuthRejectsExpiredAndBadSecret(t *testing.T) {
	srv, _ := newTestAPI(t)
	handler := srv.Handler()

	secret := "valid_secret"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signedReq(
		http.MethodPost,
		"/device/register",
		map[string]any{
			"device_id":     "dev_1",
			"hashed_secret": testutil.HashSecret(secret),
			"numbers":       []string{"+2348022222222"},
		},
		"", "", time.Time{},
	))

	// Expired timestamp
	expired := httptest.NewRecorder()
	handler.ServeHTTP(expired, signedReq(
		http.MethodGet,
		"/lookup?numbers=%2B2348022222222",
		nil,
		"dev_1", secret, time.Now().Add(-45*time.Second),
	))
	if expired.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on expired timestamp, got %d", expired.Code)
	}

	// Wrong secret
	wrong := httptest.NewRecorder()
	handler.ServeHTTP(wrong, signedReq(
		http.MethodGet,
		"/lookup?numbers=%2B2348022222222",
		nil,
		"dev_1", "bad_secret", time.Now(),
	))
	if wrong.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid secret, got %d", wrong.Code)
	}
}

func TestLastDeviceWinsUpdateAndDelete(t *testing.T) {
	srv, _ := newTestAPI(t)
	handler := srv.Handler()

	for _, d := range []struct {
		id     string
		secret string
		nums   []string
	}{
		{"dev_old", "sec_old", []string{"+2348099999999"}},
		{"dev_new", "sec_new", []string{"+2348099999999", "+2348077777777"}},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, signedReq(
			http.MethodPost,
			"/device/register",
			map[string]any{
				"device_id":     d.id,
				"hashed_secret": testutil.HashSecret(d.secret),
				"numbers":       d.nums,
			},
			"", "", time.Time{},
		))
		if rec.Code != http.StatusOK {
			t.Fatalf("register %s failed: %d", d.id, rec.Code)
		}
	}

	// dev_old trying to delete +2348099999999 must NOT delete dev_new's ownership
	delRec := httptest.NewRecorder()
	handler.ServeHTTP(delRec, signedReq(
		http.MethodDelete,
		"/device/number",
		map[string]string{"number": "+2348099999999"},
		"dev_old", "sec_old", time.Now(),
	))
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete returned %d", delRec.Code)
	}

	// dev_new updates to drop +2348077777777
	updRec := httptest.NewRecorder()
	handler.ServeHTTP(updRec, signedReq(
		http.MethodPost,
		"/device/update-numbers",
		map[string]any{"numbers": []string{"+2348099999999"}},
		"dev_new", "sec_new", time.Now(),
	))
	if updRec.Code != http.StatusOK {
		t.Fatalf("update returned %d", updRec.Code)
	}

	lookupRec := httptest.NewRecorder()
	handler.ServeHTTP(lookupRec, signedReq(
		http.MethodGet,
		"/lookup?numbers=%2B2348099999999,%2B2348077777777",
		nil,
		"dev_new", "sec_new", time.Now(),
	))
	var parsed struct {
		Results map[string]*string `json:"results"`
	}
	_ = json.Unmarshal(lookupRec.Body.Bytes(), &parsed)
	if parsed.Results["+2348099999999"] == nil || *parsed.Results["+2348099999999"] != "dev_new" {
		t.Fatalf("expected +2348099999999 owned by dev_new, got %+v", parsed.Results)
	}
	if parsed.Results["+2348077777777"] != nil {
		t.Fatalf("expected +2348077777777 removed, got %+v", parsed.Results)
	}
}

func TestSavePushToken(t *testing.T) {
	srv, st := newTestAPI(t)
	handler := srv.Handler()

	reg := httptest.NewRecorder()
	handler.ServeHTTP(reg, signedReq(
		http.MethodPost,
		"/device/register",
		map[string]any{
			"device_id":     "dev_push",
			"hashed_secret": testutil.HashSecret("sec_push"),
			"numbers":       []string{"+2348055555555"},
		},
		"", "", time.Time{},
	))
	if reg.Code != http.StatusOK {
		t.Fatalf("register failed: %d", reg.Code)
	}

	tokRec := httptest.NewRecorder()
	handler.ServeHTTP(tokRec, signedReq(
		http.MethodPost,
		"/device/push-token",
		map[string]string{"fcm_token": "fcm_abc_123"},
		"dev_push", "sec_push", time.Now(),
	))
	if tokRec.Code != http.StatusOK {
		t.Fatalf("push-token failed: %d", tokRec.Code)
	}

	stored, err := st.GetPushToken(t.Context(), "dev_push")
	if err != nil || stored != "fcm_abc_123" {
		t.Fatalf("expected stored fcm_abc_123, got %q err=%v", stored, err)
	}
}
