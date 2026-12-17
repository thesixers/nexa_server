package testutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"

	"github.com/genesix/nexa-server/internal/store"
)

type MemoryStore struct {
	mu      sync.RWMutex
	devices map[string]string
	tokens  map[string]string
	numbers map[string]string
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		devices: make(map[string]string),
		tokens:  make(map[string]string),
		numbers: make(map[string]string),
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
	for _, n := range store.NormalizeNumbers(numbers) {
		m.numbers[n] = deviceID
	}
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
	keep := make(map[string]struct{}, len(clean))
	for _, n := range clean {
		m.numbers[n] = deviceID
		keep[n] = struct{}{}
	}
	for n, owner := range m.numbers {
		if owner == deviceID {
			if _, ok := keep[n]; !ok {
				delete(m.numbers, n)
			}
		}
	}
	return nil
}

func (m *MemoryStore) DeleteNumber(_ context.Context, deviceID, number string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner, ok := m.numbers[number]; ok && owner == deviceID {
		delete(m.numbers, number)
	}
	return nil
}

func (m *MemoryStore) LookupNumbers(_ context.Context, numbers []string) (map[string]*string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	clean := store.NormalizeNumbers(numbers)
	out := make(map[string]*string, len(clean))
	for _, n := range clean {
		if owner, ok := m.numbers[n]; ok {
			copyID := owner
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
	for n, owner := range m.numbers {
		if owner == deviceID {
			out = append(out, n)
		}
	}
	return out, nil
}
