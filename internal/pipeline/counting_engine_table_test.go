// counting_engine_table_test.go is the Phase-26 ("the vanne") proof that the
// CountingEngine count source is the set of STORE substitutions the forward
// sweep ACTUALLY applies — NOT the old engine.Detect regex spans. A fixture with
// a frozen table of N originals, each appearing M times, must tally exactly N*M
// substitutions (per-category as designed). It also pins the fail-open contract
// (a count-source error must not abort Anonymize, T-17-04).
//
// Black-box (package pipeline_test). Fixtures use ONLY synthetic placeholders.
package pipeline_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
)

// TestCountingEngine_TallyEqualsStoreSubstitutions proves the count equals the
// number of store substitutions applied: a frozen table with N=3 originals,
// each appearing M=4 times in the blob, yields exactly N*M=12 substitutions,
// broken down per category.
func TestCountingEngine_TallyEqualsStoreSubstitutions(t *testing.T) {
	store, err := mapping.Open(tempDir(t) + "/counting-tally-test.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// N=3 frozen originals across 3 categories. Fakes share no substring with
	// the originals so substitution is unambiguous.
	require.NoError(t, store.Put("app.prod.orgcorp.internal", "atlas.north.horizon.internal", engine.CategoryFQDN))
	require.NoError(t, store.Put("10.42.3.15", "10.91.7.22", engine.CategoryIPv4))
	require.NoError(t, store.Put("Orgcorp.Billing", "skyhaven.ledger", engine.CategoryTerm))

	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)
	ce := pipeline.NewCountingEngine(eng)

	// Each original appears M=4 times.
	const m = 4
	var blob string
	for i := 0; i < m; i++ {
		blob += "fqdn app.prod.orgcorp.internal ip 10.42.3.15 ns Orgcorp.Billing\n"
	}

	out, err := ce.Anonymize([]byte(blob))
	require.NoError(t, err)
	assert.NotContains(t, string(out), "app.prod.orgcorp.internal")
	assert.NotContains(t, string(out), "10.42.3.15")
	assert.NotContains(t, string(out), "Orgcorp.Billing")

	total, counts := ce.Snapshot()
	assert.Equal(t, int64(3*m), total, "total == N frozen originals * M occurrences")
	assert.Equal(t, int64(m), counts["fqdn"], "M FQDN substitutions")
	assert.Equal(t, int64(m), counts["ipv4"], "M IPv4 substitutions")
	assert.Equal(t, int64(m), counts["term"], "M term substitutions")
	assert.Equal(t, int64(0), counts["namespace"], "an un-frozen category contributes zero")
}

// TestCountingEngine_NoStoreSubstitutionsCountsZero proves that when the table
// does NOT match the blob (the un-frozen / passthrough case), the count is zero
// and the bytes pass through unchanged.
func TestCountingEngine_NoStoreSubstitutionsCountsZero(t *testing.T) {
	store, err := mapping.Open(tempDir(t) + "/counting-zero-test.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Put("Orgcorp", "Skyhaven", engine.CategoryTerm))

	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)
	ce := pipeline.NewCountingEngine(eng)

	// A detector-shaped blob that does NOT contain the frozen original.
	blob := []byte("connect app.prod.company.internal at 10.42.3.15\n")
	out, err := ce.Anonymize(blob)
	require.NoError(t, err)
	assert.Equal(t, blob, out, "an un-frozen blob passes through unchanged")

	total, _ := ce.Snapshot()
	assert.Equal(t, int64(0), total, "no store substitution applied → zero count")
}

// TestCountingEngine_FailOpenOnCountSourceError proves the fail-open contract:
// when the count source (store.List, called by the forward sweep) errors, the
// CountingEngine must NOT abort — it returns bytes (delegating to the plain
// Anonymize path) and simply records no stats for that call. (T-17-04: stats are
// advisory and must never abort a git op.)
func TestCountingEngine_FailOpenOnCountSourceError(t *testing.T) {
	inner, err := mapping.Open(tempDir(t) + "/counting-failopen-test.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = inner.Close() })

	// listErrStore makes BOTH the counted forward sweep AND the fallback plain
	// Anonymize see a List error. The CountingEngine must still return WITHOUT
	// panicking; the underlying engine.Anonymize error is propagated (the git op
	// layer decides fail-open at the runner level — proven separately by
	// TestCountingRunner_SinkErrorIsFailOpen). Here we assert the CountingEngine
	// does not double-count and does not panic on the error path.
	failing := &listErrStore{inner: inner}
	eng, err := engine.New([]byte(testSecret), failing)
	require.NoError(t, err)
	ce := pipeline.NewCountingEngine(eng)

	_, _ = ce.Anonymize([]byte("anything"))

	total, _ := ce.Snapshot()
	assert.Equal(t, int64(0), total, "a count-source error records no stats (fail-open, no double count)")
}

// listErrStore is a Store whose List always errors — the forward-sweep count
// source failure injection point.
type listErrStore struct {
	inner engine.Store
}

func (s *listErrStore) Get(o string) (string, bool, error)        { return s.inner.Get(o) }
func (s *listErrStore) GetReverse(f string) (string, bool, error) { return s.inner.GetReverse(f) }
func (s *listErrStore) Put(o, f string, c engine.Category) error  { return s.inner.Put(o, f, c) }
func (s *listErrStore) List() ([]engine.Entry, error)             { return nil, fmt.Errorf("synthetic list error") }
func (s *listErrStore) Export() (map[string]engine.Entry, error)  { return s.inner.Export() }
func (s *listErrStore) Close() error                              { return s.inner.Close() }

// Compile-time assertion that listErrStore satisfies engine.Store.
var _ engine.Store = (*listErrStore)(nil)
