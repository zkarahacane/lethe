// counting_engine_prod_test.go exercises the PRODUCTION CountingEngine (Phase 17,
// D-06): Anonymize delegation + per-category accumulation (under -race), the
// once-per-op sink semantics via NewCountingRunner's contract, and Reset.
//
// These are the production-wrapper analogue of the test-only countingEngine in
// counting_engine_test.go; the seam is now a real package type.
package pipeline_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
)

// fqdnInput contains an internal FQDN (CategoryFQDN) and a private IP
// (CategoryIPv4) — two distinct categories so the per-category breakdown is
// non-trivial. Repeated occurrences accumulate.
//
// Phase 26 ("the vanne"): the CountingEngine count source is the STORE
// substitutions the forward sweep applies, NOT the old engine.Detect spans. So
// these tests freeze the FQDN and IP into the store and assert the counter
// tallies the applied substitutions.
const fqdnInput = "connect app.prod.company.internal at 10.42.3.15\n"

// frozenFQDNFake / frozenIPv4Fake are the table rows backing fqdnInput.
const (
	frozenFQDN     = "app.prod.company.internal"
	frozenFQDNFake = "atlas.north.horizon.internal"
	frozenIPv4     = "10.42.3.15"
	frozenIPv4Fake = "10.91.7.22"
)

// newFrozenFQDNEngine builds an engine whose store maps the fqdnInput originals
// (FQDN + IPv4) to fakes under their structured categories.
func newFrozenFQDNEngine(tb helperTB) *engine.Engine {
	store, err := mapping.Open(tempDir(tb) + "/counting-table-test.db")
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })
	require.NoError(tb, store.Put(frozenFQDN, frozenFQDNFake, engine.CategoryFQDN))
	require.NoError(tb, store.Put(frozenIPv4, frozenIPv4Fake, engine.CategoryIPv4))
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(tb, err)
	return eng
}

// TestCountingEngine_DelegatesAndAccumulates proves Anonymize substitutes (same
// output as the bare engine over the same table) AND the per-category counters
// advance, with a stable total across the categories.
func TestCountingEngine_DelegatesAndAccumulates(t *testing.T) {
	eng := newFrozenFQDNEngine(t)
	ce := pipeline.NewCountingEngine(eng)

	out, err := ce.Anonymize([]byte(fqdnInput))
	require.NoError(t, err)
	assert.NotContains(t, string(out), frozenFQDN, "frozen FQDN must be substituted")
	assert.NotContains(t, string(out), frozenIPv4, "frozen IPv4 must be substituted")

	// The wrapper output must equal the bare engine's output over the same table
	// (pure delegation).
	bare := newFrozenFQDNEngine(t)
	wantOut, err := bare.Anonymize([]byte(fqdnInput))
	require.NoError(t, err)
	assert.Equal(t, wantOut, out, "CountingEngine.Anonymize must delegate byte-for-byte to engine.Anonymize")

	total, counts := ce.Snapshot()
	require.Greater(t, total, int64(0), "at least one substitution counted")
	assert.Equal(t, total, sumCounts(counts), "total must equal the sum of the per-category counts")
	assert.Equal(t, int64(1), counts["fqdn"], "one FQDN substitution counted")
	assert.Equal(t, int64(1), counts["ipv4"], "one IPv4 substitution counted")
	// Absent categories are present in the map with a zero count (stable shape).
	_, hasNS := counts["namespace"]
	assert.True(t, hasNS, "snapshot carries every counted category key (stable shape)")
	assert.Equal(t, int64(0), counts["namespace"], "an un-frozen category contributes zero")
}

// TestCountingEngine_Reset proves Reset zeroes the accumulators so the next op
// starts from zero.
func TestCountingEngine_Reset(t *testing.T) {
	ce := pipeline.NewCountingEngine(newFrozenFQDNEngine(t))

	_, err := ce.Anonymize([]byte(fqdnInput))
	require.NoError(t, err)
	total, _ := ce.Snapshot()
	require.Greater(t, total, int64(0))

	ce.Reset()
	total, counts := ce.Snapshot()
	assert.Equal(t, int64(0), total, "Reset zeroes the total")
	assert.Equal(t, int64(0), sumCounts(counts), "Reset zeroes every per-category counter")
}

// TestCountingEngine_AccumulatesOverManyCalls proves the counters accumulate
// across multiple Anonymize calls in one op (the multi-blob clone case) and are
// race-free under concurrent calls (run with -race).
func TestCountingEngine_AccumulatesOverManyCalls(t *testing.T) {
	ce := pipeline.NewCountingEngine(newFrozenFQDNEngine(t))

	const n = 50
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			_, _ = ce.Anonymize([]byte(fqdnInput))
		}()
	}
	wg.Wait()

	total, counts := ce.Snapshot()
	// Each call substitutes one frozen FQDN + one frozen IPv4 → 2 per call.
	assert.Equal(t, int64(2*n), total, "counts accumulate across all calls")
	assert.Equal(t, int64(n), counts["fqdn"], "one FQDN per call")
	assert.Equal(t, int64(n), counts["ipv4"], "one IPv4 per call")
}

// TestCountingEngine_BinarySkippedContributesZero proves a binary blob (NUL gate)
// is passed through unchanged and counts nothing — the Detect/Anonymize gates
// agree.
func TestCountingEngine_BinarySkippedContributesZero(t *testing.T) {
	ce := pipeline.NewCountingEngine(newTestEngine(t))

	bin := []byte("app.prod.company.internal\x00binary")
	out, err := ce.Anonymize(bin)
	require.NoError(t, err)
	assert.Equal(t, bin, out, "binary content passes through unchanged (NUL gate)")

	total, _ := ce.Snapshot()
	assert.Equal(t, int64(0), total, "a skipped binary blob counts nothing")
}

// TestCountingRunner_SinkCalledOncePerOp is the integration proof of D-06: a real
// clone-direction git op through NewCountingRunner invokes the StatsSink EXACTLY
// ONCE with the accumulated positive delta, and the counter is Reset afterwards
// (a second op on a fresh runner would start from zero — asserted by the single
// invocation carrying only the first op's count).
func TestCountingRunner_SinkCalledOncePerOp(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{
			Files: map[string][]byte{
				"config.yaml": []byte("endpoint: app.prod.company.internal\nip: 10.42.3.15\n"),
			},
			Message: "initial commit",
		},
	})

	cacheDir := t.TempDir()
	repoDir := filepath.Join(cacheDir, "bare.git")

	var sinkCalls int64
	var gotTotal int64
	var gotCounts map[string]int64
	sink := func(total int64, counts map[string]int64) error {
		atomic.AddInt64(&sinkCalls, 1)
		gotTotal = total
		gotCounts = counts
		return nil
	}

	// Phase 26: substitution is store-driven, so the runner's engine carries a
	// frozen table matching the repo content (the FQDN + IP in config.yaml).
	r := pipeline.NewCountingRunner(newFrozenFQDNEngine(t), sink)
	require.NoError(t, r.Run(context.Background(), repoDir, "file://"+src),
		"counting runner clone must succeed")

	assert.Equal(t, int64(1), atomic.LoadInt64(&sinkCalls), "sink fires EXACTLY once per git op")
	assert.Greater(t, gotTotal, int64(0), "the op reported a positive substitution delta")
	require.NotNil(t, gotCounts)
	assert.Greater(t, gotCounts["fqdn"], int64(0), "FQDN substitution reported")
	assert.Greater(t, gotCounts["ipv4"], int64(0), "IPv4 substitution reported")
}

// TestCountingRunner_SinkErrorIsFailOpen proves a sink that ERRORS does NOT abort
// the completed git op — the bare repo is still produced (fail-open, T-17-04).
func TestCountingRunner_SinkErrorIsFailOpen(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{
			Files:   map[string][]byte{"config.yaml": []byte("endpoint: app.prod.company.internal\n")},
			Message: "initial commit",
		},
	})

	cacheDir := t.TempDir()
	repoDir := filepath.Join(cacheDir, "bare.git")

	sink := func(total int64, counts map[string]int64) error {
		return assert.AnError
	}
	r := pipeline.NewCountingRunner(newTestEngine(t), sink)
	require.NoError(t, r.Run(context.Background(), repoDir, "file://"+src),
		"a stats-sink error must NOT abort the git op (fail-open)")

	// The bare repo exists despite the sink error.
	_, statErr := os.Stat(filepath.Join(repoDir, "HEAD"))
	assert.NoError(t, statErr, "bare.git/HEAD must exist even when the sink errored")
}

func sumCounts(counts map[string]int64) int64 {
	var s int64
	for _, v := range counts {
		s += v
	}
	return s
}
