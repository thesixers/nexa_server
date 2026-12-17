package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/genesix/nexa-server/internal/store"
)

type contextKey int

const deviceIDContextKey contextKey = 1

const maxClockSkewMs int64 = 30_000

var (
	errMissingAuth   = errors.New("Missing authentication headers")
	errExpiredAuth   = errors.New("Request expired")
	errUnknownDevice = errors.New("Device not found")
	errInvalidSecret = errors.New("Invalid secret")
)

func DeviceIDFromContext(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(deviceIDContextKey).(string)
	return id, ok && id != ""
}

func WithDeviceID(ctx context.Context, deviceID string) context.Context {
	return context.WithValue(ctx, deviceIDContextKey, deviceID)
}

func AuthenticateRequest(
	ctx context.Context,
	st store.DeviceStore,
	now func() time.Time,
	r *http.Request,
) (string, int, error) {
	deviceID := strings.TrimSpace(r.Header.Get("x-device-id"))
	secret := r.Header.Get("x-secret")
	tsHeader := strings.TrimSpace(r.Header.Get("x-timestamp"))

	if deviceID == "" || secret == "" || tsHeader == "" {
		return "", http.StatusUnauthorized, errMissingAuth
	}

	tsMs, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return "", http.StatusUnauthorized, errMissingAuth
	}

	nowMs := now().UnixMilli()
	diff := nowMs - tsMs
	if diff < 0 {
		diff = -diff
	}
	if diff > maxClockSkewMs {
		return "", http.StatusUnauthorized, errExpiredAuth
	}

	storedHash, found, err := st.GetHashedSecret(ctx, deviceID)
	if err != nil {
		return "", http.StatusInternalServerError, err
	}
	if !found {
		return "", http.StatusUnauthorized, errUnknownDevice
	}

	sum := sha256.Sum256([]byte(secret))
	computedHex := hex.EncodeToString(sum[:])
	if len(computedHex) != len(storedHash) ||
		subtle.ConstantTimeCompare([]byte(computedHex), []byte(strings.ToLower(storedHash))) != 1 {
		return "", http.StatusUnauthorized, errInvalidSecret
	}

	return deviceID, http.StatusOK, nil
}
