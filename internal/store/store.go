package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

const MaxActiveNumbersPerDevice = 2

var ErrMaxActiveNumbers = errors.New("maximum of 2 active verified numbers reached")

type DeviceNumberSlot struct {
	Number        string     `json:"number"`
	Status        string     `json:"status"`
	SimStatus     string     `json:"sim_status"`
	IsOwner       bool       `json:"is_owner"`
	VerifiedAt    *time.Time `json:"verified_at,omitempty"`
	DeactivatedAt *time.Time `json:"deactivated_at,omitempty"`
}

type DeviceStore interface {
	GetHashedSecret(ctx context.Context, deviceID string) (string, bool, error)
	RegisterDevice(ctx context.Context, deviceID, hashedSecret string, numbers []string, fcmToken string) error
	UpdateNumbers(ctx context.Context, deviceID string, numbers []string) error
	DeleteNumber(ctx context.Context, deviceID, number string) error
	LookupNumbers(ctx context.Context, numbers []string) (map[string]*string, error)
	GetNumbersByDevice(ctx context.Context, deviceID string) ([]string, error)
	HasActiveVerifiedNumber(ctx context.Context, deviceID string) (bool, error)
	GetDeviceNumbersState(ctx context.Context, deviceID string) ([]DeviceNumberSlot, error)
	ClaimVerifiedNumber(ctx context.Context, deviceID, number, replaceNumber string, now time.Time) error
	SavePushToken(ctx context.Context, deviceID, fcmToken string) error
	GetPushToken(ctx context.Context, deviceID string) (string, error)
	ClearPushToken(ctx context.Context, deviceID string) error
	Ping(ctx context.Context) error
}

func NormalizeNumbers(numbers []string) []string {
	if len(numbers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(numbers))
	out := make([]string, 0, len(numbers))
	for _, raw := range numbers {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		if _, exists := seen[n]; exists {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out
}
