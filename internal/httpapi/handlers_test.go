package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/genesix/nexa-server/internal/auth"
	"github.com/genesix/nexa-server/internal/ice"
	"github.com/genesix/nexa-server/internal/testutil"
)

type spyFirebaseVerifier struct {
	tokens map[string]auth.VerifiedPhone
}

func (s *spyFirebaseVerifier) VerifyPhoneIDToken(_ context.Context, idToken string, _ time.Time) (auth.VerifiedPhone, error) {
	if v, ok := s.tokens[idToken]; ok {
		return v, nil
	}
	return auth.VerifiedPhone{}, auth.ErrInvalidIDToken
}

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
	srv.SetFirebaseVerifier(&spyFirebaseVerifier{
		tokens: map[string]auth.VerifiedPhone{
			"tok_A": {PhoneNumber: "+2348011111111", UID: "uid_A"},
		},
	})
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

	// Unverified device must be gated out of GET /lookup with 403.
	gatedResp := httptest.NewRecorder()
	handler.ServeHTTP(gatedResp, signedReq(
		http.MethodGet,
		"/nexa/lookup?numbers=%2B2348011111111",
		nil,
		"dev_A", secretA, time.Now(),
	))
	if gatedResp.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unverified /lookup, got %d: %s", gatedResp.Code, gatedResp.Body.String())
	}

	// Invalid Firebase token rejected with 401.
	badTok := httptest.NewRecorder()
	handler.ServeHTTP(badTok, signedReq(
		http.MethodPost,
		"/nexa/verify/firebase",
		map[string]string{"id_token": "invalid_tok"},
		"dev_A", secretA, time.Now(),
	))
	if badTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad firebase token, got %d: %s", badTok.Code, badTok.Body.String())
	}

	// Valid Firebase ID token claims +2348011111111.
	okTok := httptest.NewRecorder()
	handler.ServeHTTP(okTok, signedReq(
		http.MethodPost,
		"/nexa/verify/firebase",
		map[string]string{"id_token": "tok_A"},
		"dev_A", secretA, time.Now(),
	))
	if okTok.Code != http.StatusOK {
		t.Fatalf("verify/firebase failed: code=%d body=%s", okTok.Code, okTok.Body.String())
	}

	lookupResp := httptest.NewRecorder()
	handler.ServeHTTP(lookupResp, signedReq(
		http.MethodGet,
		"/nexa/lookup?numbers=%2B2348011111111,%2B14155550100",
		nil,
		"dev_A", secretA, time.Now(),
	))
	if lookupResp.Code != http.StatusOK {
		t.Fatalf("expected 200 on lookup after verification, got %d: %s", lookupResp.Code, lookupResp.Body.String())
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

func TestStagingNoSpoofSameDeviceReactivationAndReclaim(t *testing.T) {
	srv, st := newTestAPI(t)
	srv.SetFirebaseVerifier(&spyFirebaseVerifier{
		tokens: map[string]auth.VerifiedPhone{
			"tok_reclaim": {PhoneNumber: "+2348099999999", UID: "uid_new"},
		},
	})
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

	st.MarkVerifiedForTest("dev_old", "+2348099999999")
	st.MarkVerifiedForTest("dev_new", "+2348077777777")

	// dev_new cannot overwrite or deactivate dev_old's claimed number.
	handler.ServeHTTP(httptest.NewRecorder(), signedReq(
		http.MethodPost,
		"/device/update-numbers",
		map[string]any{"numbers": []string{"+2348099999999", "+2348077777777"}},
		"dev_new", "sec_new", time.Now(),
	))
	handler.ServeHTTP(httptest.NewRecorder(), signedReq(
		http.MethodDelete,
		"/device/number",
		map[string]string{"number": "+2348099999999"},
		"dev_new", "sec_new", time.Now(),
	))
	if res, _ := st.LookupNumbers(t.Context(), []string{"+2348099999999"}); *res["+2348099999999"] != "dev_old" {
		t.Fatalf("expected dev_old to still own +2348099999999, got %+v", res)
	}

	// dev_old swaps out -> soft-flagged inactive (excluded from lookup).
	handler.ServeHTTP(httptest.NewRecorder(), signedReq(
		http.MethodPost,
		"/device/update-numbers",
		map[string]any{"numbers": []string{"+2348044444444"}},
		"dev_old", "sec_old", time.Now(),
	))
	if res, _ := st.LookupNumbers(t.Context(), []string{"+2348099999999"}); res["+2348099999999"] != nil {
		t.Fatalf("expected inactive SIM hidden from lookup, got %+v", res)
	}

	// dev_new cannot auto-reactivate dev_old's inactive SIM.
	handler.ServeHTTP(httptest.NewRecorder(), signedReq(
		http.MethodPost,
		"/device/update-numbers",
		map[string]any{"numbers": []string{"+2348099999999", "+2348077777777"}},
		"dev_new", "sec_new", time.Now(),
	))
	if res, _ := st.LookupNumbers(t.Context(), []string{"+2348099999999"}); res["+2348099999999"] != nil {
		t.Fatalf("different device must not auto-reactivate inactive SIM, got %+v", res)
	}

	// dev_old re-inserts same SIM -> auto-reactivates with NO OTP.
	handler.ServeHTTP(httptest.NewRecorder(), signedReq(
		http.MethodPost,
		"/device/update-numbers",
		map[string]any{"numbers": []string{"+2348099999999"}},
		"dev_old", "sec_old", time.Now(),
	))
	if res, _ := st.LookupNumbers(t.Context(), []string{"+2348099999999"}); res["+2348099999999"] == nil || *res["+2348099999999"] != "dev_old" {
		t.Fatalf("same device re-insert should auto-reactivate without OTP, got %+v", res)
	}

	// dev_new reclaims after verifying via Firebase ID token.
	reclaim := httptest.NewRecorder()
	handler.ServeHTTP(reclaim, signedReq(
		http.MethodPost,
		"/verify/firebase",
		map[string]string{"id_token": "tok_reclaim"},
		"dev_new", "sec_new", time.Now(),
	))
	if reclaim.Code != http.StatusOK {
		t.Fatalf("verify/firebase reclaim failed: %d %s", reclaim.Code, reclaim.Body.String())
	}
	if res, _ := st.LookupNumbers(t.Context(), []string{"+2348099999999"}); res["+2348099999999"] == nil || *res["+2348099999999"] != "dev_new" {
		t.Fatalf("expected dev_new to own reclaimed number, got %+v", res)
	}
}

func TestVerifyFirebaseMaxTwoActiveNumbersAndReplace(t *testing.T) {
	srv, st := newTestAPI(t)
	srv.SetFirebaseVerifier(&spyFirebaseVerifier{
		tokens: map[string]auth.VerifiedPhone{
			"tok_3": {PhoneNumber: "+2348033333333", UID: "uid_1"},
		},
	})
	handler := srv.Handler()

	_ = st.RegisterDevice(t.Context(), "d1", testutil.HashSecret("s1"), nil, "")
	st.MarkVerifiedForTest("d1", "+2348011111111")
	st.MarkVerifiedForTest("d1", "+2348022222222")

	// Claiming 3rd number without replace_number returns 409.
	rMax := httptest.NewRecorder()
	handler.ServeHTTP(rMax, signedReq(
		http.MethodPost,
		"/verify/firebase",
		map[string]string{"id_token": "tok_3"},
		"d1", "s1", time.Now(),
	))
	if rMax.Code != http.StatusConflict {
		t.Fatalf("expected 409 at 2-number limit, got %d: %s", rMax.Code, rMax.Body.String())
	}

	// Claiming with replace_number swaps cleanly.
	rSwap := httptest.NewRecorder()
	handler.ServeHTTP(rSwap, signedReq(
		http.MethodPost,
		"/verify/firebase",
		map[string]string{"id_token": "tok_3", "replace_number": "+2348011111111"},
		"d1", "s1", time.Now(),
	))
	if rSwap.Code != http.StatusOK {
		t.Fatalf("expected 200 with replace_number, got %d: %s", rSwap.Code, rSwap.Body.String())
	}
	res, _ := st.LookupNumbers(t.Context(), []string{"+2348011111111", "+2348022222222", "+2348033333333"})
	if res["+2348011111111"] != nil || *res["+2348022222222"] != "d1" || *res["+2348033333333"] != "d1" {
		t.Fatalf("unexpected slots after swap: %+v", res)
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

func TestGetIceServersAuthAndHMAC(t *testing.T) {
	srv, _ := newTestAPI(t)
	fixedNow := time.Unix(1_700_000_000, 0).UTC()
	srv.now = func() time.Time { return fixedNow }
	srv.SetICEProvider(ice.NewProvider(
		[]string{"stun:stun.example.com:3478"},
		[]string{"turn:turn.example.com:3478?transport=udp", "turns:turn.example.com:5349?transport=tcp"},
		"super_secret_turn_key",
		3600,
	))
	handler := srv.Handler()

	// Unauthenticated request rejected
	unauth := httptest.NewRecorder()
	handler.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/nexa/ice-servers", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /ice-servers, got %d", unauth.Code)
	}

	// Register device and fetch ephemeral credentials
	reg := httptest.NewRecorder()
	handler.ServeHTTP(reg, signedReq(
		http.MethodPost,
		"/device/register",
		map[string]any{
			"device_id":     "dev_turn",
			"hashed_secret": testutil.HashSecret("sec_turn"),
			"numbers":       []string{"+2348066666666"},
		},
		"", "", time.Time{},
	))
	if reg.Code != http.StatusOK {
		t.Fatalf("register failed: %d", reg.Code)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signedReq(
		http.MethodGet,
		"/nexa/ice-servers",
		nil,
		"dev_turn", "sec_turn", fixedNow,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /ice-servers, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}

	var parsed ice.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal /ice-servers: %v", err)
	}
	if parsed.TTLSeconds != 3600 || len(parsed.ICEServers) != 2 {
		t.Fatalf("unexpected response: %+v", parsed)
	}

	turn := parsed.ICEServers[1]
	wantUser := "1700003600:dev_turn"
	if turn.Username != wantUser || !strings.HasPrefix(turn.URLs[0], "turn:") {
		t.Fatalf("unexpected TURN entry: %+v", turn)
	}
	mac := hmac.New(sha1.New, []byte("super_secret_turn_key"))
	_, _ = mac.Write([]byte(wantUser))
	wantCred := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if turn.Credential != wantCred {
		t.Fatalf("credential=%q want %q", turn.Credential, wantCred)
	}
}

func TestRateLimitAndLookupBatchCap(t *testing.T) {
	srv, _ := newTestAPI(t)
	fixedNow := time.Unix(1_700_000_000, 0).UTC()
	srv.now = func() time.Time { return fixedNow }
	handler := srv.Handler()

	// Register burst is 5 per IP; 6th request at same instant must return 429 with Retry-After.
	for i := 0; i < 6; i++ {
		rec := httptest.NewRecorder()
		req := signedReq(
			http.MethodPost,
			"/device/register",
			map[string]any{
				"device_id":     "dev_rl_" + strconv.Itoa(i),
				"hashed_secret": testutil.HashSecret("sec_rl"),
				"numbers":       []string{"+23480100000" + strconv.Itoa(10+i)},
			},
			"", "", time.Time{},
		)
		req.RemoteAddr = "198.51.100.10:12345"
		handler.ServeHTTP(rec, req)
		if i < 5 && rec.Code != http.StatusOK {
			t.Fatalf("request %d expected 200, got %d", i, rec.Code)
		}
		if i == 5 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("request 5 expected 429, got %d", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("expected Retry-After header on 429 response")
			}
			if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatal("expected X-Content-Type-Options: nosniff")
			}
		}
	}

	// Lookup with >100 distinct numbers must be rejected with 400.
	srv.store.(*testutil.MemoryStore).MarkVerifiedForTest("dev_rl_0", "+2348010000010")
	many := make([]string, 101)
	for i := range many {
		many[i] = "+23480" + strconv.Itoa(10000000+i)
	}
	lookupRec := httptest.NewRecorder()
	handler.ServeHTTP(lookupRec, signedReq(
		http.MethodGet,
		"/lookup?numbers="+strings.Join(many, ","),
		nil,
		"dev_rl_0", "sec_rl", fixedNow,
	))
	if lookupRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >100 lookup numbers, got %d: %s", lookupRec.Code, lookupRec.Body.String())
	}
}
