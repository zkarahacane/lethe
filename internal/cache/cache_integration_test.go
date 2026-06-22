// cache_integration_test.go closes Phase 2 SC-4 success criteria at the
// cache layer. These tests exercise real pipeline.Runner instances wired
// through cache.Cache to verify TTL dedup and crash recovery end-to-end.
//
// Test coverage map:
//
//	SC-4-A (TTL dedup):       TestCache_TTLDedup_EndToEnd
//	SC-4-D (crash recovery):  TestCache_MarksCorruptionRecovery
//
// SC-4-B and SC-4-C (incremental engine call counts + log depth) live in
// internal/pipeline/pipeline_integration_test.go where the countingStore
// instrumentation is co-located with the other pipeline integration tests.
package cache_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
)

// testSecret matches internal/pipeline/counting_engine_test.go so that a
// cache integration test and a pipeline integration test using the same input
// produce the same anonymized output for debugging convenience.
const testSecret = "test-secret-for-determinism"

// ---------------------------------------------------------------------------
// countingRunner wraps cache.Runner and atomically counts Run invocations.
// Used by TestCache_TTLDedup_EndToEnd to assert that TTL dedup suppresses the
// second pipeline.Run call when called within the TTL window.
// ---------------------------------------------------------------------------

type countingRunner struct {
	inner cache.Runner
	calls int64
}

func (c *countingRunner) Run(ctx context.Context, repoDir, upstream string) error {
	atomic.AddInt64(&c.calls, 1)
	return c.inner.Run(ctx, repoDir, upstream)
}

func (c *countingRunner) Calls() int64 {
	return atomic.LoadInt64(&c.calls)
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// newCacheTestEngine creates an engine backed by a fresh bbolt store.
func newCacheTestEngine(t *testing.T) *engine.Engine {
	t.Helper()
	store, err := mapping.Open(t.TempDir() + "/cache-int-test.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)
	return eng
}

// buildSyntheticRepo creates a non-bare git repo with the given commits.
// Returns the repo directory path.
func buildSyntheticRepo(t *testing.T, commits []struct {
	filename string
	content  string
	message  string
}) string {
	t.Helper()
	dir := t.TempDir()

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@test.com",
			"GIT_AUTHOR_DATE=2024-01-01T00:00:00Z",
			"GIT_COMMITTER_DATE=2024-01-01T00:00:00Z",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}

	run("init", "-q")
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "Test")

	for _, c := range commits {
		require.NoError(t, os.WriteFile(filepath.Join(dir, c.filename), []byte(c.content), 0600))
		run("add", c.filename)
		run("commit", "-q", "-m", c.message)
	}
	return dir
}

// gitLogLines returns the number of non-empty lines in git log --oneline for repoDir.
func gitLogLines(t *testing.T, repoDir string) int {
	t.Helper()
	cmd := exec.Command("git", "-C", repoDir, "log", "--oneline")
	out, err := cmd.Output()
	require.NoError(t, err)
	var count int
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(l) != "" {
			count++
		}
	}
	return count
}

// ---------------------------------------------------------------------------
// SC-4-A: TestCache_TTLDedup_EndToEnd
// ---------------------------------------------------------------------------

// TestCache_TTLDedup_EndToEnd verifies that calling cache.Get twice within the
// TTL window suppresses the second pipeline.Runner.Run invocation.
//
// The test uses a countingRunner that wraps a real pipeline.Runner so that
// the Run counter reflects actual pipeline invocations (not engine-level
// Anonymize calls — that's covered by TestPipeline_Incremental).
//
// Assertion: countingRunner.Calls() == 1 after two Get calls within the TTL.
func TestCache_TTLDedup_EndToEnd(t *testing.T) {
	src := buildSyntheticRepo(t, []struct {
		filename, content, message string
	}{
		{"f1.txt", "hello world", "first commit"},
		{"f2.txt", "second file", "second commit"},
	})

	cacheRoot := t.TempDir()
	eng := newCacheTestEngine(t)
	inner := pipeline.NewRunner(eng)
	cr := &countingRunner{inner: inner}

	// TTL = 30s — both Gets happen within this window.
	c, err := cache.New(cacheRoot, 30*time.Second, cr, "test-fp")
	require.NoError(t, err)

	ctx := context.Background()
	upstream := "file://" + src

	// First Get — should invoke Runner.Run (cache miss, TTL expired).
	repoDir1, err := c.Get(ctx, upstream)
	require.NoError(t, err, "first Get must succeed")
	assert.NotEmpty(t, repoDir1, "first Get must return a non-empty repo path")

	callsAfterFirst := cr.Calls()
	assert.Equal(t, int64(1), callsAfterFirst,
		"first Get must have called Runner.Run exactly once")

	// Second Get — within TTL window, should NOT invoke Runner.Run.
	repoDir2, err := c.Get(ctx, upstream)
	require.NoError(t, err, "second Get must succeed")
	assert.Equal(t, repoDir1, repoDir2,
		"second Get must return the same cached repo path")

	callsAfterSecond := cr.Calls()
	assert.Equal(t, int64(1), callsAfterSecond,
		"second Get within TTL must NOT invoke Runner.Run (TTL dedup suppresses it) — SC4-A")
}

// ---------------------------------------------------------------------------
// SC-4-D: TestCache_MarksCorruptionRecovery
// ---------------------------------------------------------------------------

// TestCache_MarksCorruptionRecovery verifies that when the export-marks.txt
// file is removed (simulating a crash mid-write), the next Get after the TTL
// expires succeeds via a full rebuild and produces a fresh, non-empty
// export-marks.txt.
//
// Recovery path:
//  1. First Get: pipeline.Runner.Run succeeds; marks files are written.
//  2. Remove export-marks.txt (deterministic missing-marks path per
//     RESEARCH.md Pitfall 3 and Open Question 6).
//  3. Sleep past the TTL so the next Get triggers a refresh.
//  4. Second Get: Runner.Run executes without --import-marks (because
//     os.Stat(exportMarksPath) fails). Full rebuild from scratch.
//  5. Assert: second Get succeeds and export-marks.txt is recreated with
//     non-zero size.
//
// os.Remove is preferred over os.Truncate(_, 0) because the missing-file
// path unambiguously exercises the "no --import-marks flag → full export"
// branch (RESEARCH.md Pattern 3). An empty file might be silently loaded
// by some git versions, producing ambiguous test behaviour.
func TestCache_MarksCorruptionRecovery(t *testing.T) {
	src := buildSyntheticRepo(t, []struct {
		filename, content, message string
	}{
		{"svc.txt", "service config", "initial"},
		{"net.txt", "10.1.2.3", "network"},
	})

	cacheRoot := t.TempDir()
	eng := newCacheTestEngine(t)
	runner := pipeline.NewRunner(eng)

	// Use a very short TTL so we can expire it with a brief sleep.
	const ttl = 100 * time.Millisecond
	c, err := cache.New(cacheRoot, ttl, runner, "test-fp")
	require.NoError(t, err)

	ctx := context.Background()
	upstream := "file://" + src

	// Step 1: First Get — materialises the bare repo and both marks files.
	repoDir, err := c.Get(ctx, upstream)
	require.NoError(t, err, "first Get must succeed")

	// The export-marks.txt lives in MarksDir(upstream), which is the parent of bare.git.
	marksDir := c.MarksDir(upstream)
	marksPath := filepath.Join(marksDir, "export-marks.txt")

	_, err = os.Stat(marksPath)
	require.NoError(t, err, "export-marks.txt must exist after first Get")

	// Step 2: Remove export-marks.txt to simulate a crash mid-write.
	require.NoError(t, os.Remove(marksPath),
		"removing export-marks.txt must succeed (simulating marks corruption)")

	// Step 3: Sleep past the TTL so the next Get triggers a refresh.
	time.Sleep(150 * time.Millisecond)

	// Step 4: Second Get — must succeed even though marks are missing.
	// The pipeline will perform a full export (no --import-marks) and recreate
	// the marks file.
	repoDir2, err := c.Get(ctx, upstream)
	require.NoError(t, err, "second Get after marks removal must succeed (full rebuild path)")
	assert.Equal(t, repoDir, repoDir2, "Get must return the same repo path after recovery")

	// Step 5: export-marks.txt must be recreated with non-zero size.
	info, err := os.Stat(marksPath)
	require.NoError(t, err, "export-marks.txt must be recreated after recovery")
	assert.Greater(t, info.Size(), int64(0),
		"export-marks.txt must have non-zero size after full rebuild (SC4-D)")

	// Bonus: the bare repo must contain the correct history.
	lines := gitLogLines(t, repoDir2)
	assert.Equal(t, 2, lines,
		"recovered bare repo must contain all 2 commits")
}
