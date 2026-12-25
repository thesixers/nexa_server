package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/genesix/nexa-server/internal/auth"
	"github.com/genesix/nexa-server/internal/ice"
	"github.com/genesix/nexa-server/internal/store"
)

const maxLookupNumbers = 100

var e164Pattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

type CallRejector interface {
	RejectCall(calleeDeviceID, callerDeviceID, callID string)
}

type Server struct {
	store            store.DeviceStore
	callRejector     CallRejector
	iceProvider      *ice.Provider
	firebaseVerifier auth.IDTokenVerifier
	logger           *slog.Logger
	now              func() time.Time
	basePath         string
	wsHandler        http.Handler
	trustProxy       bool
	registerLimiter  *RateLimiter
	lookupLimiter    *RateLimiter
	iceLimiter       *RateLimiter
	mutationLimiter  *RateLimiter
	verifyLimiter    *RateLimiter
	wsUpgradeLimiter *RateLimiter
}

func NewServer(
	st store.DeviceStore,
	wsHandler http.Handler,
	callRejector CallRejector,
	logger *slog.Logger,
	basePath string,
) *Server {
	return &Server{
		store:            st,
		callRejector:     callRejector,
		iceProvider:      ice.NewProvider(nil, nil, "", ice.DefaultTTLSeconds),
		firebaseVerifier: auth.NewFirebaseVerifier(""),
		logger:           logger,
		now:              time.Now,
		basePath:         strings.TrimSuffix(basePath, "/"),
		wsHandler:        wsHandler,
		registerLimiter:  NewRateLimiter(10, 5),
		lookupLimiter:    NewRateLimiter(60, 20),
		iceLimiter:       NewRateLimiter(30, 10),
		mutationLimiter:  NewRateLimiter(30, 10),
		verifyLimiter:    NewRateLimiter(15, 5),
		wsUpgradeLimiter: NewRateLimiter(30, 10),
	}
}

func (s *Server) SetICEProvider(provider *ice.Provider) {
	if provider != nil {
		s.iceProvider = provider
	}
}

func (s *Server) SetFirebaseVerifier(verifier auth.IDTokenVerifier) {
	if verifier != nil {
		s.firebaseVerifier = verifier
	}
}

func (s *Server) SetTrustProxy(trust bool) {
	s.trustProxy = trust
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.Handle("POST /device/register", s.limitByIP(s.registerLimiter, http.HandlerFunc(s.handleRegisterDevice)))
	mux.Handle("GET /device/numbers", s.requireAuth(s.limitByDevice(s.mutationLimiter, http.HandlerFunc(s.handleGetDeviceNumbers))))
	mux.Handle("POST /device/update-numbers", s.requireAuth(s.limitByDevice(s.mutationLimiter, http.HandlerFunc(s.handleUpdateNumbers))))
	mux.Handle("POST /device/push-token", s.requireAuth(s.limitByDevice(s.mutationLimiter, http.HandlerFunc(s.handleSavePushToken))))
	mux.Handle("DELETE /device/number", s.requireAuth(s.limitByDevice(s.mutationLimiter, http.HandlerFunc(s.handleDeleteNumber))))
	mux.Handle("POST /verify/firebase", s.requireAuth(s.limitByDevice(s.verifyLimiter, http.HandlerFunc(s.handleVerifyFirebase))))
	mux.Handle("GET /lookup", s.requireAuth(s.limitByDevice(s.lookupLimiter, http.HandlerFunc(s.handleLookup))))
	mux.Handle("GET /ice-servers", s.requireAuth(s.limitByDevice(s.iceLimiter, http.HandlerFunc(s.handleIceServers))))
	mux.Handle("POST /call/reject", s.requireAuth(s.limitByDevice(s.mutationLimiter, http.HandlerFunc(s.handleRejectCall))))
	if s.wsHandler != nil {
		mux.Handle("GET /ws", s.limitByIP(s.wsUpgradeLimiter, s.requireAuth(s.wsHandler)))
	}

	return s.withMiddleware(mux)
}

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, x-device-id, x-secret, x-timestamp")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Normalize optional reverse-proxy prefix (e.g. /nexa/lookup -> /lookup)
		if s.basePath != "" && (r.URL.Path == s.basePath || strings.HasPrefix(r.URL.Path, s.basePath+"/")) {
			clone := r.Clone(r.Context())
			trimmed := strings.TrimPrefix(r.URL.Path, s.basePath)
			if trimmed == "" {
				trimmed = "/"
			}
			clone.URL.Path = trimmed
			r = clone
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) limitByIP(limiter *RateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := "ip:" + clientIP(r, s.trustProxy)
		if allowed, retryAfter := limiter.Allow(key, s.now()); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"success": false,
				"error":   "Too many requests",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) limitByDevice(limiter *RateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deviceID, _ := DeviceIDFromContext(r.Context())
		key := "dev:" + deviceID
		if deviceID == "" {
			key = "ip:" + clientIP(r, s.trustProxy)
		}
		if allowed, retryAfter := limiter.Allow(key, s.now()); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"success": false,
				"error":   "Too many requests",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deviceID, status, err := AuthenticateRequest(r.Context(), s.store, s.now, r)
		if err != nil {
			if status == http.StatusInternalServerError {
				s.logger.Error("auth lookup failed", "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"success": false,
					"error":   "Internal server error",
				})
				return
			}
			writeJSON(w, status, map[string]any{
				"success": false,
				"error":   err.Error(),
			})
			return
		}

		next.ServeHTTP(w, r.WithContext(WithDeviceID(r.Context(), deviceID)))
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "degraded",
			"db":     "unreachable",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"db":     "ok",
	})
}

type registerDeviceReq struct {
	DeviceID     string   `json:"device_id"`
	HashedSecret string   `json:"hashed_secret"`
	Numbers      []string `json:"numbers"`
	FCMToken     string   `json:"fcm_token,omitempty"`
}

func (s *Server) handleRegisterDevice(w http.ResponseWriter, r *http.Request) {
	var body registerDeviceReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Invalid JSON body",
		})
		return
	}

	body.DeviceID = strings.TrimSpace(body.DeviceID)
	body.HashedSecret = strings.TrimSpace(strings.ToLower(body.HashedSecret))

	if body.DeviceID == "" || body.HashedSecret == "" || body.Numbers == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Invalid body format",
		})
		return
	}

	if err := s.store.RegisterDevice(r.Context(), body.DeviceID, body.HashedSecret, body.Numbers, body.FCMToken); err != nil {
		s.logger.Error("registerDevice failed", "device_id", body.DeviceID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

type updateNumbersReq struct {
	Numbers []string `json:"numbers"`
}

func (s *Server) handleUpdateNumbers(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())

	var body updateNumbersReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || body.Numbers == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Invalid body format: expected numbers array",
		})
		return
	}

	if err := s.store.UpdateNumbers(r.Context(), deviceID, body.Numbers); err != nil {
		s.logger.Error("updateNumbers failed", "device_id", deviceID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

type savePushTokenReq struct {
	FCMToken string `json:"fcm_token"`
}

func (s *Server) handleSavePushToken(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())

	var body savePushTokenReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Invalid JSON body",
		})
		return
	}

	if err := s.store.SavePushToken(r.Context(), deviceID, body.FCMToken); err != nil {
		s.logger.Error("savePushToken failed", "device_id", deviceID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

type deleteNumberReq struct {
	Number string `json:"number"`
}

func (s *Server) handleDeleteNumber(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())

	var body deleteNumberReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Invalid JSON body",
		})
		return
	}

	body.Number = strings.TrimSpace(body.Number)
	if body.Number == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Missing number in body",
		})
		return
	}

	if err := s.store.DeleteNumber(r.Context(), deviceID, body.Number); err != nil {
		s.logger.Error("deleteNumber failed", "device_id", deviceID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleGetDeviceNumbers(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())
	slots, err := s.store.GetDeviceNumbersState(r.Context(), deviceID)
	if err != nil {
		s.logger.Error("getDeviceNumbersState failed", "device_id", deviceID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}
	if slots == nil {
		slots = []store.DeviceNumberSlot{}
	}
	activeVerified := 0
	for _, slot := range slots {
		if slot.Status == "claimed" && slot.SimStatus == "active" && slot.IsOwner {
			activeVerified++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"is_verified":          activeVerified > 0,
		"active_verified_count": activeVerified,
		"max_active_numbers":   store.MaxActiveNumbersPerDevice,
		"numbers":              slots,
	})
}

type verifyFirebaseReq struct {
	IDToken       string `json:"id_token"`
	ReplaceNumber string `json:"replace_number,omitempty"`
}

func (s *Server) handleVerifyFirebase(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())

	var body verifyFirebaseReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Invalid JSON body",
		})
		return
	}

	idToken := strings.TrimSpace(body.IDToken)
	if idToken == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Missing id_token",
		})
		return
	}

	verified, err := s.firebaseVerifier.VerifyPhoneIDToken(r.Context(), idToken, s.now().UTC())
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrVerifierDisabled):
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"success": false,
				"error":   "Firebase Phone Auth verifier is not configured",
			})
		case errors.Is(err, auth.ErrMissingPhone):
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false,
				"error":   "Firebase token does not contain a verified phone number",
			})
		case errors.Is(err, auth.ErrInvalidIDToken):
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"success": false,
				"error":   "Invalid or expired Firebase ID token",
			})
		default:
			s.logger.Error("firebase id token verification failed", "device_id", deviceID, "error", err)
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"success": false,
				"error":   "Unable to verify Firebase token right now",
			})
		}
		return
	}

	if !e164Pattern.MatchString(verified.PhoneNumber) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Verified phone number is not valid E.164",
		})
		return
	}

	if err := s.store.ClaimVerifiedNumber(
		r.Context(),
		deviceID,
		verified.PhoneNumber,
		strings.TrimSpace(body.ReplaceNumber),
		s.now().UTC(),
	); err != nil {
		if errors.Is(err, store.ErrMaxActiveNumbers) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"success": false,
				"code":    "max_active_numbers",
				"error":   "You already have 2 active verified numbers. Pick one to deactivate.",
			})
			return
		}
		s.logger.Error("claim verified number failed", "device_id", deviceID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":     true,
		"number":      verified.PhoneNumber,
		"is_verified": true,
	})
}

func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())
	verified, err := s.store.HasActiveVerifiedNumber(r.Context(), deviceID)
	if err != nil {
		s.logger.Error("verification check failed", "device_id", deviceID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}
	if !verified {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"success": false,
			"code":    "verification_required",
			"error":   "Verify a phone number before discovering or calling users",
		})
		return
	}

	raw := strings.TrimSpace(r.URL.Query().Get("numbers"))
	if raw == "" {
		writeJSON(w, http.StatusOK, map[string]any{"results": map[string]*string{}})
		return
	}

	numbers := store.NormalizeNumbers(strings.Split(raw, ","))
	if len(numbers) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"results": map[string]*string{}})
		return
	}
	if len(numbers) > maxLookupNumbers {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Too many numbers in single lookup (max 100)",
		})
		return
	}

	results, err := s.store.LookupNumbers(r.Context(), numbers)
	if err != nil {
		s.logger.Error("lookupNumbers failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"error":   "Internal server error",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (s *Server) handleIceServers(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.iceProvider.Build(deviceID, s.now()))
}

type rejectCallReq struct {
	CallID string `json:"call_id"`
	To     string `json:"to"`
}

func (s *Server) handleRejectCall(w http.ResponseWriter, r *http.Request) {
	deviceID, _ := DeviceIDFromContext(r.Context())

	var body rejectCallReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"error":   "Invalid JSON body",
		})
		return
	}

	if s.callRejector != nil {
		s.callRejector.RejectCall(deviceID, strings.TrimSpace(body.To), strings.TrimSpace(body.CallID))
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
