// Package mapping manages the persistent bidirectional fake↔real lookup table.
// BoltStore is the bbolt-backed implementation of engine.Store.
// Per CLAUDE.md: the Store interface is defined in internal/engine (the consumer),
// not here. This package only defines the concrete BoltStore type and its constructor.
package mapping

import (
	"fmt"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// BoltStore is the bbolt-backed implementation of engine.Store.
// It satisfies the interface defined in internal/engine without importing that package,
// avoiding an import cycle.
//
// closeMu + closed guard against double-Close: bbolt.DB.Close on an already
// closed handle returns "database not open" wrapped with our "mapping: close
// db:" prefix, which looks like a real failure to tests that defer
// _ = store.Close() and also call Close() explicitly.
type BoltStore struct {
	db      *bolt.DB
	closeMu sync.Mutex
	closed  bool
}

// Open creates or opens the bbolt database at the given path.
// File mode 0600 restricts access to the owner only — the mapping file contains
// all original↔fake pairs and must not be world-readable (T-01-02).
// Uses a 1-second timeout to avoid indefinite hang if another process holds the lock (T-01-04).
func Open(path string) (*BoltStore, error) {
	db, err := bolt.Open(path, 0600, &bolt.Options{
		Timeout: 1 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("mapping: open db: %w", err)
	}
	return &BoltStore{db: db}, nil
}

// Close closes the underlying bbolt database.
//
// Idempotent: calling Close on an already-closed store is a no-op that
// returns nil. The closed flag is guarded by closeMu so concurrent Close
// callers cannot race past the gate. Callers may safely use the
// `defer _ = store.Close()` pattern alongside explicit Close.
func (s *BoltStore) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("mapping: close db: %w", err)
	}
	return nil
}
