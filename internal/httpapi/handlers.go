package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/genesix/nexa-server/internal/store"
)

type CallRejector interface {
	RejectCall(calleeDeviceID, callerDeviceID, callID string)
}

type Server struct {
	store        store.DeviceStore
	callRejector CallRejector
	logger       *slog.Logger
	now          func() time.Time
	basePath     string
	wsHandler    http.Handler
}

func NewServer(
	st store.DeviceStore,
	wsHandler http.Handler,
	callRejector CallRejector,
	logger *slog.Logger,
	basePath string,
) *Server {
	return &Server{
		store:        st,
		callRejector: callRejector,
		logger:       logger,
		now:          time.Now,
		basePath:     strings.TrimSuffix(basePath, "/"),
		wsHandler:    wsHandler,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /device/register", s.handleRegisterDevice)
	mux.Handle("POST /device/update-numbers", s.requireAuth(http.HandlerFunc(s.handleUpdateNumbers)))
	mux.Handle("POST /device/push-token", s.requireAuth(http.HandlerFunc(s.handleSavePushToken)))
	mux.Handle("DELETE /device/number", s.requireAuth(http.HandlerFunc(s.handleDeleteNumber)))
	mux.Handle("GET /lookup", s.requireAuth(http.HandlerFunc(s.handleLookup)))
	mux.Handle("POST /call/reject", s.requireAuth(http.HandlerFunc(s.handleRejectCall)))
	if s.wsHandler != nil {
		mux.Handle("GET /ws", s.requireAuth(s.wsHandler))
	}

	return s.withMiddleware(mux)
}

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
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
