package metrics

import (
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/types"
)

// stubStore is a minimal engine.Store for the WrapStore decorator test. It
// returns fixed values and never errors, so the decorator's forwarding +
// result-labeling can be asserted in isolation.
type stubStore struct {
	getFake  string
	getFound bool
}

func (s *stubStore) Get(string) (string, bool, error) { return s.getFake, s.getFound, nil }
func (s *stubStore) GetReverse(string) (string, bool, error) {
	return "orig-from-reverse", true, nil
}
func (s *stubStore) Put(string, string, types.Category) error { return nil }
func (s *stubStore) List() ([]engine.Entry, error)            { return nil, nil }
func (s *stubStore) Export() (map[string]engine.Entry, error) { return nil, nil }
func (s *stubStore) Close() error                             { return nil }
