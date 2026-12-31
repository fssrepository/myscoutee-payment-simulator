package simulator

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
)

// The production encoder and migration code still run. Only durable I/O is replaced.
type memoryStateStore struct {
	mu       sync.Mutex
	payload  []byte
	closed   bool
	readOnly bool
}

func (m *memoryStateStore) load() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("state store closed")
	}
	if m.payload == nil {
		return nil, sql.ErrNoRows
	}
	return m.payload, nil
}

func (m *memoryStateStore) save(payload []byte, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.readOnly {
		return errors.New("state store unavailable")
	}
	m.payload = payload
	return nil
}

func (m *memoryStateStore) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func newMemoryServer(config Config) (*Server, error) {
	return newServer(config, func(string) (stateStore, error) { return &memoryStateStore{}, nil })
}

func (m *memoryStateStore) setReadOnly(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readOnly = v
}

func fromSavedState(t *testing.T, current *Server) *Server {
	t.Helper()
	payload, err := current.store.load()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := newServer(current.config, func(string) (stateStore, error) {
		return &memoryStateStore{payload: payload}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restored.Close() })
	return restored
}
