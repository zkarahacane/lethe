// counting_engine_test.go provides the countingEngine wrapper used by
// SC-4-A (TTL dedup) and SC-4-B (incremental rewrite) integration tests
// to assert that engine.Anonymize is called only for new blobs on an
// incremental run — not for the entire history every time.
//
// Atomic counter ensures the wrapper is safe under -race when multiple
// goroutines in the pipeline call Anonymize concurrently.
package pipeline_test

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// testSecret is the fixed non-zero secret shared across the pipeline test
// suite. Matches the constant in internal/engine/engine_test.go so that an
// engine constructed here produces the same fakes as one constructed there
// when given the same inputs — ensuring cross-test determinism (MAP-02).
const testSecret = "test-secret-for-determinism"

// countingEngine wraps an *engine.Engine and counts how many times
// Anonymize is called. Used by SC-4-A and SC-4-B integration tests to
// assert that incremental pipeline runs process only new/changed blobs,
// not the full history.
type countingEngine struct {
	eng   *engine.Engine
	count int64
}

// Anonymize increments the atomic call counter then delegates to the
// wrapped engine. Safe under -race when goroutines in the pipeline call
// Anonymize concurrently via io.Pipe fan-out.
func (c *countingEngine) Anonymize(data []byte) ([]byte, error) {
	atomic.AddInt64(&c.count, 1)
	return c.eng.Anonymize(data)
}

// Calls returns the current atomic call count. Safe to call concurrently
// with Anonymize.
func (c *countingEngine) Calls() int64 {
	return atomic.LoadInt64(&c.count)
}

// Reset sets the call counter back to zero. Useful between pipeline runs
// in a single test that exercises multiple incremental refreshes.
func (c *countingEngine) Reset() {
	atomic.StoreInt64(&c.count, 0)
}

// newTestEngine creates an engine backed by a fresh temporary bbolt store.
// The store is registered for cleanup via tb.Cleanup when the test (or
// rapid iteration) ends. Mirrors the newTestEngine helper in
// internal/engine/engine_test.go so the lifecycle pattern is consistent
// across packages.
//
// Accepts helperTB so the helper can be reused inside rapid.Check closures
// (rapid.T satisfies helperTB; it does not expose TempDir, so tempDir(tb)
// uses os.MkdirTemp internally).
func newTestEngine(tb helperTB) *engine.Engine {
	store, err := mapping.Open(tempDir(tb) + "/pipeline-test.db")
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(tb, err)
	return eng
}

// newCountingEngine wraps newTestEngine in a countingEngine so callers can
// pass ce.Anonymize as a TransformFn and inspect ce.Calls() afterward.
func newCountingEngine(tb helperTB) *countingEngine {
	return &countingEngine{eng: newTestEngine(tb)}
}

// ---------------------------------------------------------------------------
// Smoke test — exercises countingEngine API at execution time.
// ---------------------------------------------------------------------------

// TestCountingEngine_Smoke verifies the Anonymize/Calls/Reset API of
// countingEngine: call counter increments on each Anonymize delegation,
// Calls() returns the current count, and Reset() zeroes it.
func TestCountingEngine_Smoke(t *testing.T) {
	ce := newCountingEngine(t)

	// Anonymize does not return an error on plain ASCII (no infra patterns).
	for i := 0; i < 3; i++ {
		_, err := ce.Anonymize([]byte("hello"))
		require.NoError(t, err)
	}
	if ce.Calls() != 3 {
		t.Errorf("expected Calls() == 3 after 3 invocations, got %d", ce.Calls())
	}

	ce.Reset()
	if ce.Calls() != 0 {
		t.Errorf("expected Calls() == 0 after Reset, got %d", ce.Calls())
	}

	_, err := ce.Anonymize([]byte("hello"))
	require.NoError(t, err)
	if ce.Calls() != 1 {
		t.Errorf("expected Calls() == 1 after one post-reset call, got %d", ce.Calls())
	}
}
