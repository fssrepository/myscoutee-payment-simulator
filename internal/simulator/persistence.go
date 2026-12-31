package simulator

import (
	"database/sql"
	"encoding/gob"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

func openSimulatorDatabase(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create simulator database directory: %w", err)
	}
	return sql.Open("sqlite", path)
}

type stateStore interface {
	load() ([]byte, error)
	save(payload []byte, updatedAt int64) error
	Close() error
}

type sqliteStateStore struct{ *sql.DB }

func openStateStore(path string) (stateStore, error) {
	db, err := openSimulatorDatabase(path)
	if err != nil {
		return nil, fmt.Errorf("open simulator database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS simulator_state (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			payload BLOB NOT NULL,
			updated_at INTEGER NOT NULL
		)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize simulator database: %w", err)
	}

	return sqliteStateStore{db}, nil
}

func (store sqliteStateStore) load() ([]byte, error) {
	var payload []byte
	err := store.QueryRow(`SELECT payload FROM simulator_state WHERE id = 1`).Scan(&payload)
	return payload, err
}

func (store sqliteStateStore) save(payload []byte, updatedAt int64) error {
	_, err := store.Exec(`
		INSERT INTO simulator_state (id, payload, updated_at)
		VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET payload = excluded.payload, updated_at = excluded.updated_at`,
		payload, updatedAt)
	return err
}

func (s *Server) loadState() error {
	payload, err := s.store.load()
	if errors.Is(err, sql.ErrNoRows) {
		// Fresh demo deployments can exercise card flows immediately. A saved
		// cash-only selection is restored below and must not be overwritten.
		s.configuration.Provider = "stripe"
		s.ensureProviderConnectionLocked("stripe")
		return s.persistLocked()
	}
	if err != nil {
		return fmt.Errorf("load simulator state: %w", err)
	}
	var state persistedState
	if err := gob.NewDecoder(strings.NewReader(string(payload))).Decode(&state); err != nil {
		return fmt.Errorf("decode simulator state: %w", err)
	}
	if state.Sessions != nil {
		s.sessions = state.Sessions
	}
	if state.Intents != nil {
		s.intents = state.Intents
	}
	if state.Refunds != nil {
		s.refunds = state.Refunds
	}
	if state.Idempotency != nil {
		s.idempotency = state.Idempotency
	}
	if state.Events != nil {
		s.events = state.Events
	}
	if state.BarionPayments != nil {
		s.barionPayments = state.BarionPayments
	}
	if state.BarionRequestIndex != nil {
		s.barionRequestIndex = state.BarionRequestIndex
	}
	if state.Registrations != nil {
		s.registrations = state.Registrations
	}
	if state.GeneratedCardSequences != nil {
		s.generatedCardSequences = state.GeneratedCardSequences
	}
	configurationMigrated := false
	if state.Configuration.Provider == "none" || state.Configuration.Provider == "stripe" || state.Configuration.Provider == "barion" {
		s.configuration = state.Configuration
		if s.configuration.Provider == "none" {
			s.configuration.Requires3DS = false
			s.configuration.RequiresHold = false
		} else {
			configurationMigrated = s.ensureProviderConnectionLocked(s.configuration.Provider)
		}
	}
	s.eventOrder = append([]string(nil), state.EventOrder...)
	if configurationMigrated {
		return s.persistLocked()
	}
	return nil
}

func (s *Server) persistLocked() error {
	var payload strings.Builder
	state := persistedState{
		Sessions:               s.sessions,
		Intents:                s.intents,
		Refunds:                s.refunds,
		Idempotency:            s.idempotency,
		Events:                 s.events,
		EventOrder:             s.eventOrder,
		BarionPayments:         s.barionPayments,
		BarionRequestIndex:     s.barionRequestIndex,
		Registrations:          s.registrations,
		Configuration:          s.configuration,
		GeneratedCardSequences: s.generatedCardSequences,
	}
	if err := gob.NewEncoder(&payload).Encode(state); err != nil {
		return err
	}
	return s.store.save([]byte(payload.String()), s.now().UTC().Unix())
}

func (s *Server) deliverySnapshot(eventID string) DeliveryAudit {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if event := s.events[eventID]; event != nil {
		return event.Delivery
	}
	return DeliveryAudit{}
}
