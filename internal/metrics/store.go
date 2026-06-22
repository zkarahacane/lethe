package metrics

import (
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/types"
)

// instrumentedStore is an additive decorator over engine.Store that records one
// lethe_mapping_store_ops_total sample per Get/GetReverse/Put with a {op,result}
// label pair. It changes NO behaviour: every call forwards verbatim and returns
// the wrapped value/error unchanged. It is wired in main.go BEFORE engine
// construction (engine.NewWithPatterns(secret, store, …)) so the engine's
// mapping reads/writes flow through it without touching internal/mapping or
// internal/engine.
//
// SECRET-SAFETY: only the op name and ok/error verdict become labels. The
// original/fake values, category, and any error text are NEVER turned into a
// label — they are forwarded opaquely to the underlying store.
type instrumentedStore struct {
	inner engine.Store
	rec   Recorder
}

// WrapStore returns store wrapped to record mapping-store op metrics into rec.
// When rec is a no-op recorder the wrapper still forwards correctly; callers
// that disable metrics may instead skip wrapping entirely (main.go does, to keep
// the disabled path allocation-free). store and rec must be non-nil.
func WrapStore(store engine.Store, rec Recorder) engine.Store {
	return &instrumentedStore{inner: store, rec: rec}
}

func resultOf(err error) string {
	if err != nil {
		return ResultError
	}
	return ResultOK
}

func (s *instrumentedStore) Get(original string) (string, bool, error) {
	fake, found, err := s.inner.Get(original)
	s.rec.IncMappingOp(OpGet, resultOf(err))
	return fake, found, err
}

func (s *instrumentedStore) GetReverse(fake string) (string, bool, error) {
	original, found, err := s.inner.GetReverse(fake)
	s.rec.IncMappingOp(OpGetReverse, resultOf(err))
	return original, found, err
}

func (s *instrumentedStore) Put(original, fake string, category types.Category) error {
	err := s.inner.Put(original, fake, category)
	s.rec.IncMappingOp(OpPut, resultOf(err))
	return err
}

func (s *instrumentedStore) List() ([]engine.Entry, error)            { return s.inner.List() }
func (s *instrumentedStore) Export() (map[string]engine.Entry, error) { return s.inner.Export() }
func (s *instrumentedStore) Close() error                             { return s.inner.Close() }
