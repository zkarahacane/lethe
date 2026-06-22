// patterns_fp_test.go exercises the patterns.fp sentinel discipline (D-07)
// added to cache.Cache.Get in Plan 03-01. The sentinel is a fingerprint of
// the merged pattern set + secret (computed by Plan 03's startup wiring);
// from the cache's point of view it is an opaque string carried on *Cache
// and persisted under MarksDir(upstream)/patterns.fp after every successful
// refresh.
//
// Behaviors covered:
//   - Empty fingerprint is rejected at construction time (fail-fast).
//   - First Get writes the sentinel with the configured fingerprint, mode 0600.
//   - Matching sentinel does not trigger invalidation (fast path proceeds).
//   - Mismatching sentinel triggers in-line invalidation under the per-upstream
//     write lock and the pipeline reruns to rebuild the bare repo.
//   - Concurrent Gets against a mismatching sentinel coalesce into ONE
//     pipeline.Runner.Run invocation (race-free, RESEARCH.md Pitfall 4).
//   - Failed pipeline.Runner.Run does NOT write the sentinel, so the next Get
//     re-attempts the refresh.
package cache_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
)

// newCacheWithFP constructs a Cache with an explicit fingerprint.
func newCacheWithFP(t *testing.T, ttl time.Duration, runner cache.Runner, fp string) (*cache.Cache, string) {
	t.Helper()
	root := t.TempDir()
	c, err := cache.New(root, ttl, runner, fp)
	require.NoError(t, err)
	return c, root
}

// -----------------------------------------------------------------------------
// Constructor surface (D-07) — empty fingerprint rejected.
// -----------------------------------------------------------------------------

// TestCacheNew_RejectsEmptyFingerprint extends the existing TestCacheNew
// table with the new fail-fast gate.
func TestCacheNew_RejectsEmptyFingerprint(t *testing.T) {
	_, err := cache.New(t.TempDir(), time.Second, &stubRunner{}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fingerprint must not be empty")
}

// -----------------------------------------------------------------------------
// First-call write — sentinel materialised after refresh.
// -----------------------------------------------------------------------------

// TestCache_PatternFPWrite verifies behaviour 3: a single Get writes
// <MarksDir>/patterns.fp with the configured fingerprint, mode 0600.
func TestCache_PatternFPWrite(t *testing.T) {
	const fp = "fp-v1-abcdef"
	c, _ := newCacheWithFP(t, 10*time.Second, &stubRunner{}, fp)

	upstream := "https://git.acme.com/x.git"
	_, err := c.Get(context.Background(), upstream)
	require.NoError(t, err)

	sentinelPath := filepath.Join(c.MarksDir(upstream), "patterns.fp")
	data, err := os.ReadFile(sentinelPath)
	require.NoError(t, err, "patterns.fp must exist after successful Get")
	assert.Equal(t, fp, string(data), "sentinel content must equal the configured fingerprint")

	info, err := os.Stat(sentinelPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), "patterns.fp must be mode 0600 (T-02-06)")
}

// -----------------------------------------------------------------------------
// Matching sentinel — fast path (no extra refresh, no overwrite confusion).
// -----------------------------------------------------------------------------

// TestCache_PatternFPMatch_FastPath verifies behaviour 4: with a matching
// sentinel on disk, subsequent Gets within the TTL do not trigger an extra
// pipeline.Run beyond the first one.
func TestCache_PatternFPMatch_FastPath(t *testing.T) {
	const fp = "fp-v1-match"
	runner := &stubRunner{}
	c, _ := newCacheWithFP(t, 10*time.Second, runner, fp)

	upstream := "https://git.acme.com/x.git"

	// First Get: runs the pipeline, writes the sentinel.
	_, err := c.Get(context.Background(), upstream)
	require.NoError(t, err)
	require.Equal(t, int32(1), runner.Count())

	// Second Get within the TTL with a matching sentinel: NO extra Run.
	_, err = c.Get(context.Background(), upstream)
	require.NoError(t, err)
	assert.Equal(t, int32(1), runner.Count(),
		"matching sentinel within TTL must not trigger an extra pipeline.Run")

	// Sentinel still present and unchanged.
	data, err := os.ReadFile(filepath.Join(c.MarksDir(upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, fp, string(data))
}

// -----------------------------------------------------------------------------
// Mismatching sentinel — in-line invalidation triggers rebuild.
// -----------------------------------------------------------------------------

// TestCache_PatternFPMismatch_Invalidates verifies behaviour 5: a
// pre-existing sentinel with stale fingerprint triggers per-upstream
// invalidation (os.RemoveAll on the per-upstream dir) before the slow
// path proceeds, and the sentinel is rewritten with the current
// fingerprint after the refresh.
func TestCache_PatternFPMismatch_Invalidates(t *testing.T) {
	const oldFP = "fp-v0-stale"
	const newFP = "fp-v1-current"

	// Marker file that should disappear when the per-upstream directory is
	// removed during invalidation. Dropped by the runner on every Run.
	const marker = "from-runner.txt"
	var calls atomic.Int32
	runner := &stubRunner{
		sideEffect: func(repoDir string) error {
			calls.Add(1)
			if err := os.MkdirAll(repoDir, 0700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoDir, marker), []byte("hi"), 0600)
		},
	}
	// TTL = 0 so the second Get is forced to take the slow path even
	// without time passing — the sentinel check, not the TTL, must
	// trigger the invalidation here.
	c, _ := newCacheWithFP(t, 0, runner, newFP)

	upstream := "https://git.acme.com/x.git"

	// Phase A: prime the cache with the OLD fingerprint. Manually write
	// the sentinel to simulate a previous gateway boot that ran with a
	// different pattern set.
	require.NoError(t, os.MkdirAll(c.MarksDir(upstream), 0700))
	require.NoError(t, os.WriteFile(
		filepath.Join(c.MarksDir(upstream), "patterns.fp"),
		[]byte(oldFP), 0600,
	))
	// Also drop a sentinel inside the per-upstream dir to prove invalidation
	// wiped the whole subtree (and not just the patterns.fp file).
	preExistingMarker := filepath.Join(c.MarksDir(upstream), "prior-run.txt")
	require.NoError(t, os.WriteFile(preExistingMarker, []byte("prior"), 0600))

	// Phase B: Get with mismatching sentinel — invalidation kicks in.
	_, err := c.Get(context.Background(), upstream)
	require.NoError(t, err)

	// The runner was invoked at least once (rebuild after invalidation).
	assert.GreaterOrEqual(t, calls.Load(), int32(1),
		"mismatching sentinel must trigger a fresh pipeline.Run")

	// The prior marker is gone — proves the per-upstream dir was wiped.
	_, statErr := os.Stat(preExistingMarker)
	assert.True(t, os.IsNotExist(statErr),
		"prior-run.txt must be removed by invalidation (os.RemoveAll)")

	// The fresh runner marker exists (proves rebuild completed).
	_, err = os.Stat(filepath.Join(c.RepoDir(upstream), marker))
	require.NoError(t, err, "fresh runner marker must exist after rebuild")

	// The new sentinel content matches the current fingerprint.
	data, err := os.ReadFile(filepath.Join(c.MarksDir(upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, newFP, string(data), "patterns.fp must be rewritten with the current fingerprint after rebuild")
}

// -----------------------------------------------------------------------------
// Race safety: concurrent Gets against a stale sentinel run the pipeline once.
// -----------------------------------------------------------------------------

// TestCache_PatternFP_ConcurrentMismatchRace verifies behaviour 6
// (RESEARCH.md Pitfall 4): when 50 goroutines call Get for the same
// upstream against a pre-existing mismatching sentinel, the runner is
// invoked EXACTLY once thanks to the per-upstream mu.Lock() scope.
//
// Must be run with -race to catch data races on lastFetch / sentinel.
func TestCache_PatternFP_ConcurrentMismatchRace(t *testing.T) {
	const oldFP = "fp-stale"
	const newFP = "fp-fresh"

	runner := &stubRunner{sleep: 20 * time.Millisecond}
	c, _ := newCacheWithFP(t, 10*time.Second, runner, newFP)

	upstream := "https://git.acme.com/race.git"
	require.NoError(t, os.MkdirAll(c.MarksDir(upstream), 0700))
	require.NoError(t, os.WriteFile(
		filepath.Join(c.MarksDir(upstream), "patterns.fp"),
		[]byte(oldFP), 0600,
	))

	const N = 50
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			_, err := c.Get(context.Background(), upstream)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(1), runner.Count(),
		"50 concurrent Gets against a stale sentinel must coalesce into ONE pipeline.Run")
}

// -----------------------------------------------------------------------------
// Failure path: pipeline error does not write the sentinel.
// -----------------------------------------------------------------------------

// TestCache_PatternFP_NotWrittenOnRunnerError verifies behaviour 7: a
// failing pipeline does NOT leave a sentinel on disk, so the next Get
// re-attempts the refresh (treats it as missing — first-call semantics).
func TestCache_PatternFP_NotWrittenOnRunnerError(t *testing.T) {
	runner := &stubRunner{err: errors.New("boom")}
	c, _ := newCacheWithFP(t, 10*time.Second, runner, "fp-doesnt-matter")

	upstream := "https://git.acme.com/x.git"
	_, err := c.Get(context.Background(), upstream)
	require.Error(t, err)

	_, statErr := os.Stat(filepath.Join(c.MarksDir(upstream), "patterns.fp"))
	assert.True(t, os.IsNotExist(statErr),
		"patterns.fp must not be written when pipeline.Run errors")
}
