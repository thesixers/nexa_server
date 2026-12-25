package testutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/genesix/nexa-server/internal/store"
)

type stagingRow struct {
	number          string
	uploadDeviceID  string
	claimedDeviceID string
	simStatus       string
	status          string
	verifiedAt      *time.Time
	deactivatedAt   *time.Time
}

type MemoryStore struct {
	mu      sync.RWMutex
	devices map[string]string
	tokens  map[string]string
	staging map[string]*stagingRow
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		devices: make(map[string]string),
		tokens:  make(map[string]string),
		staging: make(map[string]*stagingRow),
	}
}

func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func (m *MemoryStore) Ping(context.Context) error { return nil }

func (m *MemoryStore) GetHashedSecret(_ context.Context, deviceID string) (string, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h, ok := m.devices[deviceID]
	return h, ok, nil
}

func (m *MemoryStore) RegisterDevice(
	_ context.Context,
	deviceID, hashedSecret string,
	numbers []string,
	fcmToken string,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devices[deviceID] = hashedSecret
	if t := strings.TrimSpace(fcmToken); t != "" {
		m.tokens[deviceID] = t
	}
	m.stageNumbersLocked(deviceID, store.NormalizeNumbers(numbers))
	return nil
}

func (m *MemoryStore) SavePushToken(_ context.Context, deviceID, fcmToken string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := strings.TrimSpace(fcmToken)
	if t == "" {
		delete(m.tokens, deviceID)
	} else {
		m.tokens[deviceID] = t
	}
	return nil
}

func (m *MemoryStore) GetPushToken(_ context.Context, deviceID string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.tokens[deviceID], nil
}

func (m *MemoryStore) ClearPushToken(_ context.Context, deviceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tokens, deviceID)
	return nil
}

func (m *MemoryStore) UpdateNumbers(_ context.Context, deviceID string, numbers []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	clean := store.NormalizeNumbers(numbers)
	m.stageNumbersLocked(deviceID, clean)

	if len(clean) == 0 {
		return nil
	}
	keep := make(map[string]struct{}, len(clean))
	for _, n := range clean {
		keep[n] = struct{}{}
	}
	now := time.Now()
	for _, row := range m.staging {
		if _, ok := keep[row.number]; ok {
			continue
		}
		if row.status == "claimed" && row.claimedDeviceID == deviceID && row.simStatus == "active" {
			row.simStatus = "inactive"
			t := now
			row.deactivatedAt = &t
		} else if row.status == "unclaimed" && row.uploadDeviceID == deviceID && row.simStatus == "active" {
			row.simStatus = "inactive"
			t := now
			row.deactivatedAt = &t
		}
	}
	return nil
}

func (m *MemoryStore) DeleteNumber(_ context.Context, deviceID, number string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.staging[number]
	if row == nil {
		return nil
	}
	if (row.status == "claimed" && row.claimedDeviceID == deviceID) ||
		(row.status == "unclaimed" && row.uploadDeviceID == deviceID) {
		row.simStatus = "inactive"
		t := time.Now()
		row.deactivatedAt = &t
	}
	return nil
}

func (m *MemoryStore) LookupNumbers(_ context.Context, numbers []string) (map[string]*string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	clean := store.NormalizeNumbers(numbers)
	out := make(map[string]*string, len(clean))
	for _, n := range clean {
		if row := m.staging[n]; row != nil && row.status == "claimed" && row.simStatus == "active" && row.claimedDeviceID != "" {
			copyID := row.claimedDeviceID
			out[n] = &copyID
		} else {
			out[n] = nil
		}
	}
	return out, nil
}

func (m *MemoryStore) GetNumbersByDevice(_ context.Context, deviceID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for _, row := range m.staging {
		if row.status == "claimed" && row.simStatus == "active" && row.claimedDeviceID == deviceID {
			out = append(out, row.number)
		}
	}
	return out, nil
}

func (m *MemoryStore) HasActiveVerifiedNumber(_ context.Context, deviceID string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, row := range m.staging {
		if row.status == "claimed" && row.simStatus == "active" && row.claimedDeviceID == deviceID {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryStore) GetDeviceNumbersState(_ context.Context, deviceID string) ([]store.DeviceNumberSlot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []store.DeviceNumberSlot
	for _, row := range m.staging {
		isOwner := row.status == "claimed" && row.claimedDeviceID == deviceID
		isUploader := row.status == "unclaimed" && row.uploadDeviceID == deviceID
		if isOwner || isUploader {
			out = append(out, store.DeviceNumberSlot{
				Number:        row.number,
				Status:        row.status,
				SimStatus:     row.simStatus,
				IsOwner:       isOwner,
				VerifiedAt:    row.verifiedAt,
				DeactivatedAt: row.deactivatedAt,
			})
		}
	}
	return out, nil
}

func (m *MemoryStore) ClaimVerifiedNumber(
	_ context.Context,
	deviceID, number, replaceNumber string,
	now time.Time,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.staging[number]
	if row == nil {
		row = &stagingRow{
			number:         number,
			uploadDeviceID: deviceID,
			simStatus:      "active",
			status:         "unclaimed",
		}
		m.staging[number] = row
	}

	replace := strings.TrimSpace(replaceNumber)
	if replace != "" && replace != number {
		if r := m.staging[replace]; r != nil && r.status == "claimed" && r.claimedDeviceID == deviceID && r.simStatus == "active" {
			r.simStatus = "inactive"
			t := now
			r.deactivatedAt = &t
		}
	}

	activeCount := 0
	for _, r := range m.staging {
		if r.number != number && r.status == "claimed" && r.simStatus == "active" && r.claimedDeviceID == deviceID {
			activeCount++
		}
	}
	if activeCount >= store.MaxActiveNumbersPerDevice {
		return store.ErrMaxActiveNumbers
	}

	t := now
	row.uploadDeviceID = deviceID
	row.claimedDeviceID = deviceID
	row.status = "claimed"
	row.simStatus = "active"
	row.verifiedAt = &t
	row.deactivatedAt = nil
	return nil
}

// MarkVerifiedForTest promotes a number directly to claimed+active in unit tests.
func (m *MemoryStore) MarkVerifiedForTest(deviceID, number string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := time.Now()
	m.staging[number] = &stagingRow{
		number:          number,
		uploadDeviceID:  deviceID,
		claimedDeviceID: deviceID,
		status:          "claimed",
		simStatus:       "active",
		verifiedAt:      &t,
	}
}

func (m *MemoryStore) stageNumbersLocked(deviceID string, numbers []string) {
	activeCount := 0
	for _, r := range m.staging {
		if r.status == "claimed" && r.simStatus == "active" && r.claimedDeviceID == deviceID {
			activeCount++
		}
	}
	for _, n := range numbers {
		if row, exists := m.staging[n]; exists {
			if row.status == "claimed" && row.claimedDeviceID == deviceID && row.simStatus == "inactive" && activeCount < store.MaxActiveNumbersPerDevice {
				row.simStatus = "active"
				row.deactivatedAt = nil
				activeCount++
			}
			continue
		}
		m.staging[n] = &stagingRow{
			number:         n,
			uploadDeviceID: deviceID,
			simStatus:      "active",
			status:         "unclaimed",
		}
	}
}
