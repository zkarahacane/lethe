package cache_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
)

// stubRunner is the in-process Runner used by every Cache test. It records
// the call count, optionally sleeps, optionally errors, and optionally runs
// a sideEffect against the repoDir argument (used by Invalidate test to
// drop a sentinel file inside the cached upstream dir).
type stubRunner struct {
	mu         sync.Mutex
	count      int32
	sleep      time.Duration
	err        error
	sideEffect func(repoDir string) error
}

func (s *stubRunner) Run(ctx context.Context, repoDir string, upstream string) error {
	atomic.AddInt32(&s.count, 1)
	if s.sleep > 0 {
		select {
		case <-time.After(s.sleep):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.sideEffect != nil {
		if err := s.sideEffect(repoDir); err != nil {
			return err
		}
	}
	return s.err
}

func (s *stubRunner) Count() int32 { return atomic.LoadInt32(&s.count) }

// newCache constructs a Cache rooted in a fresh t.TempDir with the supplied
// TTL and runner. Returned cache survives until t cleans up.
//
// Plan 03-01 (D-07) extended cache.New with a `fingerprint string` argument
// that the patterns.fp sentinel discipline consumes. Test helpers in this
// file pass the placeholder fingerprint "test-fp"; tests that need to
// observe sentinel behaviour use the dedicated newCacheWithFP helper in
// patterns_fp_test.go.
func newCache(t *testing.T, ttl time.Duration, runner cache.Runner) (*cache.Cache, string) {
	t.Helper()
	root := t.TempDir()
	c, err := cache.New(root, ttl, runner, "test-fp")
	require.NoError(t, err)
	return c, root
}

// -------- Task 1: struct, paths, locks ------------------------------------

func TestCacheNew(t *testing.T) {
	t.Run("rejects empty root", func(t *testing.T) {
		_, err := cache.New("", time.Second, &stubRunner{}, "test-fp")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "root")
	})
	t.Run("rejects nil runner", func(t *testing.T) {
		_, err := cache.New(t.TempDir(), time.Second, nil, "test-fp")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "runner")
	})
	t.Run("rejects negative ttl", func(t *testing.T) {
		_, err := cache.New(t.TempDir(), -1*time.Second, &stubRunner{}, "test-fp")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ttl")
	})
	t.Run("accepts zero ttl", func(t *testing.T) {
		_, err := cache.New(t.TempDir(), 0, &stubRunner{}, "test-fp")
		require.NoError(t, err)
	})
}

func TestCacheDirMode0700(t *testing.T) {
	// Use a non-existing subdir under TempDir so MkdirAll actually creates
	// the directory with 0700. (TempDir itself is created with the OS's
	// default mode and MkdirAll(existing, mode) is a no-op on the mode bits.)
	root := filepath.Join(t.TempDir(), "fresh")
	_, err := cache.New(root, time.Second, &stubRunner{}, "test-fp")
	require.NoError(t, err)

	info, err := os.Stat(root)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm(), "cache root must be 0700 (T-02-06)")

	info, err = os.Stat(filepath.Join(root, "repos"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm(), "repos/ must be 0700 (T-02-06)")
}

func TestUpstreamPathIsSha256(t *testing.T) {
	c, root := newCache(t, time.Second, &stubRunner{})

	dir1 := c.RepoDir("https://git.acme.com/payments/api.git")
	dir2 := c.RepoDir("https://git.acme.com/payments/api.git")
	dir3 := c.RepoDir("https://git.acme.com/shipping/worker.git")

	assert.Equal(t, dir1, dir2, "same upstream → same dir")
	assert.NotEqual(t, dir1, dir3, "different upstreams → different dirs (sha256 collision-resistance)")

	rel, err := filepath.Rel(root, dir1)
	require.NoError(t, err)
	parts := strings.Split(rel, string(filepath.Separator))
	require.Len(t, parts, 3, "expected <root>/repos/<sha256>/bare.git")
	assert.Equal(t, "repos", parts[0])
	assert.Len(t, parts[1], 64, "T-02-01: dir name is sha256 hex (64 chars), not URL substring")
	assert.Equal(t, "bare.git", parts[2])

	// MarksDir is the parent (where marks files + lockfile + sidecar live).
	assert.Equal(t, filepath.Dir(dir1), c.MarksDir("https://git.acme.com/payments/api.git"))
}

func TestGetOrCreateMu_Singleton(t *testing.T) {
	// We don't expose getOrCreateMu directly; instead exercise it indirectly
	// via Cache.Get's behaviour: 100 concurrent goroutines on the same
	// upstream coalesce into exactly one Runner.Run call (because they share
	// the same per-upstream RWMutex and only one wins the slow-path race).
	runner := &stubRunner{sleep: 30 * time.Millisecond}
	c, _ := newCache(t, 10*time.Second, runner)

	const N = 100
	var wg sync.WaitGroup
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			_, err := c.Get(context.Background(), "https://git.acme.com/same.git")
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(1), runner.Count(), "MAP-03: 100 concurrent Gets on same upstream → 1 Run")
}

// -------- Task 2: TTL dedup + Invalidate ----------------------------------

func TestTTLDedup_WithinWindow(t *testing.T) {
	runner := &stubRunner{}
	c, _ := newCache(t, 1*time.Second, runner)

	_, err := c.Get(context.Background(), "https://git.acme.com/x.git")
	require.NoError(t, err)
	_, err = c.Get(context.Background(), "https://git.acme.com/x.git")
	require.NoError(t, err)

	assert.Equal(t, int32(1), runner.Count(), "SC4-A: two Gets within TTL → 1 Run")
}

func TestTTLDedup_AcrossWindow(t *testing.T) {
	runner := &stubRunner{}
	c, _ := newCache(t, 50*time.Millisecond, runner)

	_, err := c.Get(context.Background(), "https://git.acme.com/x.git")
	require.NoError(t, err)
	time.Sleep(80 * time.Millisecond) // > TTL
	_, err = c.Get(context.Background(), "https://git.acme.com/x.git")
	require.NoError(t, err)

	assert.Equal(t, int32(2), runner.Count(), "Get after TTL → re-refresh")
}

func TestConcurrentGet_DifferentUpstreams_RunInParallel(t *testing.T) {
	runner := &stubRunner{sleep: 50 * time.Millisecond}
	c, _ := newCache(t, time.Second, runner)

	const N = 5
	upstreams := make([]string, N)
	for i := 0; i < N; i++ {
		upstreams[i] = fmt.Sprintf("https://git.acme.com/repo-%d.git", i)
	}

	start := time.Now()
	var wg sync.WaitGroup
	for _, u := range upstreams {
		u := u
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Get(context.Background(), u)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	// If serialized, N runners × 50ms = 250ms. Parallel should be much less.
	// Allow 200ms slack for scheduling on busy CI runners.
	assert.Less(t, elapsed, 200*time.Millisecond, "different upstreams must proceed in parallel (got %v)", elapsed)
	assert.Equal(t, int32(N), runner.Count())
}

func TestCacheGet_RefreshError_NotPoisoned(t *testing.T) {
	runner := &stubRunner{err: errors.New("upstream unreachable")}
	c, _ := newCache(t, 10*time.Second, runner)

	_, err := c.Get(context.Background(), "https://git.acme.com/x.git")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cache: refresh")

	// Next Get must re-attempt the refresh — lastFetch should NOT have been
	// updated on the failed run.
	_, err = c.Get(context.Background(), "https://git.acme.com/x.git")
	require.Error(t, err)
	assert.Equal(t, int32(2), runner.Count(), "refresh error does not poison the TTL window")
}

func TestInvalidate_RemovesUpstreamDir(t *testing.T) {
	// Runner drops a sentinel file inside repoDir so we can assert it gets
	// wiped by Invalidate.
	const sentinel = "sentinel.txt"
	runner := &stubRunner{
		sideEffect: func(repoDir string) error {
			if err := os.MkdirAll(repoDir, 0700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(repoDir, sentinel), []byte("hello"), 0600)
		},
	}
	c, _ := newCache(t, 10*time.Second, runner)

	upstream := "https://git.acme.com/x.git"
	repoDir, err := c.Get(context.Background(), upstream)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(repoDir, sentinel))
	require.NoError(t, err, "sentinel must exist before Invalidate")

	require.NoError(t, c.Invalidate(upstream))

	_, err = os.Stat(filepath.Join(repoDir, sentinel))
	assert.True(t, os.IsNotExist(err), "sentinel must be gone after Invalidate (SC4-D atomic recovery)")

	// Next Get re-runs the pipeline (full rebuild).
	_, err = c.Get(context.Background(), upstream)
	require.NoError(t, err)
	assert.Equal(t, int32(2), runner.Count(), "Invalidate clears TTL → next Get re-refreshes")
}

// -------- Task 3: lockfile + sidecar + Reap -------------------------------

func TestRefreshCreatesUpstreamURLSidecar(t *testing.T) {
	runner := &stubRunner{}
	c, _ := newCache(t, time.Second, runner)

	upstream := "https://git.acme.com/x.git"
	_, err := c.Get(context.Background(), upstream)
	require.NoError(t, err)

	sidecar := filepath.Join(c.MarksDir(upstream), "upstream.url")
	data, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	assert.Equal(t, upstream+"\n", string(data))

	info, err := os.Stat(sidecar)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), "sidecar must be 0600 (T-02-06)")
}

func TestRefreshCreatesLockfileWhileRunning(t *testing.T) {
	var lockfileExisted atomic.Bool
	c, _ := newCache(t, time.Second, &stubRunner{
		sideEffect: func(repoDir string) error {
			lockPath := filepath.Join(filepath.Dir(repoDir), "pipeline.lock")
			if _, err := os.Stat(lockPath); err == nil {
				lockfileExisted.Store(true)
			}
			return nil
		},
	})

	_, err := c.Get(context.Background(), "https://git.acme.com/x.git")
	require.NoError(t, err)
	assert.True(t, lockfileExisted.Load(), "pipeline.lock must exist while Runner.Run is executing")
}

func TestRefreshRemovesLockfileOnSuccess(t *testing.T) {
	runner := &stubRunner{}
	c, _ := newCache(t, time.Second, runner)

	upstream := "https://git.acme.com/x.git"
	_, err := c.Get(context.Background(), upstream)
	require.NoError(t, err)

	_, err = os.Stat(filepath.Join(c.MarksDir(upstream), "pipeline.lock"))
	assert.True(t, os.IsNotExist(err), "pipeline.lock must be removed after successful Get")
}

func TestRefreshRemovesLockfileOnError(t *testing.T) {
	runner := &stubRunner{err: errors.New("boom")}
	c, _ := newCache(t, time.Second, runner)

	upstream := "https://git.acme.com/x.git"
	_, err := c.Get(context.Background(), upstream)
	require.Error(t, err)

	_, statErr := os.Stat(filepath.Join(c.MarksDir(upstream), "pipeline.lock"))
	assert.True(t, os.IsNotExist(statErr), "pipeline.lock must be removed even when refresh errors")
}

func TestReapStaleLockfiles(t *testing.T) {
	c, root := newCache(t, time.Second, &stubRunner{})

	// Manually create a stale upstream dir mimicking a previous-process crash:
	// a pipeline.lock from 10 minutes ago + a bare repo dir.
	staleUpstream := "https://git.acme.com/crashed.git"
	staleDir := c.MarksDir(staleUpstream)
	require.NoError(t, os.MkdirAll(filepath.Join(staleDir, "bare.git"), 0700))
	lockPath := filepath.Join(staleDir, "pipeline.lock")
	require.NoError(t, os.WriteFile(lockPath, []byte("pid=99999\n"), 0600))
	tenMinutesAgo := time.Now().Add(-10 * time.Minute)
	require.NoError(t, os.Chtimes(lockPath, tenMinutesAgo, tenMinutesAgo))

	// Sanity: a fresh lockfile in a different upstream must survive.
	freshUpstream := "https://git.acme.com/healthy.git"
	freshDir := c.MarksDir(freshUpstream)
	require.NoError(t, os.MkdirAll(freshDir, 0700))
	freshLock := filepath.Join(freshDir, "pipeline.lock")
	require.NoError(t, os.WriteFile(freshLock, []byte("pid=1\n"), 0600))

	require.NoError(t, c.ReapStaleLockfiles(5*time.Minute))

	_, err := os.Stat(staleDir)
	assert.True(t, os.IsNotExist(err), "stale upstream dir must be removed entirely (lock + bare repo)")

	_, err = os.Stat(freshLock)
	assert.NoError(t, err, "fresh lockfile must survive Reap")

	// Sanity: <root>/repos/ itself is intact.
	_, err = os.Stat(filepath.Join(root, "repos"))
	assert.NoError(t, err)
}

// -------- Plan 04-01: push-direction primitives ---------------------------

// TestReapStalePushLockfiles mirrors TestReapStaleLockfiles (cache_test.go:317)
// with push.lock instead of pipeline.lock; additionally asserts the sibling
// shadow.git/ and push-direction marks files are removed by the single atomic
// os.RemoveAll (D-06/D-07, T-02-04 discipline).
func TestReapStalePushLockfiles(t *testing.T) {
	c, root := newCache(t, time.Second, &stubRunner{})

	// Manually create a stale upstream dir mimicking a previous-process crash
	// mid-push: a push.lock from 10 minutes ago plus the full per-upstream
	// subtree (bare repo, shadow repo, push-direction marks).
	staleUpstream := "https://git.acme.com/crashed.git"
	staleDir := c.MarksDir(staleUpstream)
	require.NoError(t, os.MkdirAll(filepath.Join(staleDir, "bare.git"), 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(staleDir, "shadow.git"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(staleDir, "push-export-marks.txt"), []byte(":1 abc\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(staleDir, "push-import-marks.txt"), []byte(":1 def\n"), 0600))
	lockPath := filepath.Join(staleDir, "push.lock")
	require.NoError(t, os.WriteFile(lockPath, []byte("pid=99999\n"), 0600))
	tenMinutesAgo := time.Now().Add(-10 * time.Minute)
	require.NoError(t, os.Chtimes(lockPath, tenMinutesAgo, tenMinutesAgo))

	// Sanity: a fresh push.lock in a different upstream must survive.
	freshUpstream := "https://git.acme.com/healthy.git"
	freshDir := c.MarksDir(freshUpstream)
	require.NoError(t, os.MkdirAll(freshDir, 0700))
	freshLock := filepath.Join(freshDir, "push.lock")
	require.NoError(t, os.WriteFile(freshLock, []byte("pid=1\n"), 0600))

	require.NoError(t, c.ReapStalePushLockfiles(5*time.Minute))

	// The entire stale subtree must be gone — lock, bare repo, shadow repo,
	// and both push-direction marks files removed together by one os.RemoveAll.
	_, err := os.Stat(staleDir)
	assert.True(t, os.IsNotExist(err), "stale upstream dir must be removed entirely (lock + bare + shadow + marks)")
	for _, sibling := range []string{"shadow.git", "push-export-marks.txt", "push-import-marks.txt"} {
		_, sErr := os.Stat(filepath.Join(staleDir, sibling))
		assert.True(t, os.IsNotExist(sErr), "sibling %s must vanish with the atomic RemoveAll", sibling)
	}

	_, err = os.Stat(freshLock)
	assert.NoError(t, err, "fresh push.lock must survive Reap")

	// Sanity: <root>/repos/ itself is intact.
	_, err = os.Stat(filepath.Join(root, "repos"))
	assert.NoError(t, err)
}

// TestAcquirePushLock_BlocksConcurrentWriters proves that a second concurrent
// AcquirePushLock for the same upstream blocks until the first releases (D-05).
// Inspired by TestConcurrentGet_DifferentUpstreams_RunInParallel
// (cache_test.go:180) but asserts serialization, not parallelism: g2's
// acquisition timestamp must land at least ~50ms after g1's start.
func TestAcquirePushLock_BlocksConcurrentWriters(t *testing.T) {
	c, _ := newCache(t, time.Second, &stubRunner{})

	const upstream = "https://git.acme.com/same.git"
	const hold = 50 * time.Millisecond

	var g1Start, g2Acquired time.Time
	started := make(chan struct{}) // closed once g1 holds the lock
	var wg sync.WaitGroup
	wg.Add(2)

	// Goroutine 1: take the write lock, signal, hold for `hold`, release.
	go func() {
		defer wg.Done()
		release := c.AcquirePushLock(upstream)
		g1Start = time.Now()
		close(started)
		time.Sleep(hold)
		release()
	}()

	// Goroutine 2: wait until g1 holds the lock, then attempt to acquire the
	// SAME upstream lock. It must block until g1 releases.
	go func() {
		defer wg.Done()
		<-started
		release := c.AcquirePushLock(upstream)
		g2Acquired = time.Now()
		release()
	}()

	wg.Wait()

	// 45ms slack for scheduler jitter while still proving serialization.
	require.True(t, g2Acquired.Sub(g1Start) >= 45*time.Millisecond,
		"second writer must block on the same per-upstream lock (got %v, want >= 45ms)", g2Acquired.Sub(g1Start))
}

// TestMarkFresh_AdvancesTTL proves that MarkFresh's lastFetch update is visible
// to the Get fast path (D-11): a Get within the TTL window after MarkFresh must
// NOT re-run the pipeline. Inspired by TestTTLDedup_WithinWindow
// (cache_test.go:155). stubRunner.Count() serves as the counting runner.
func TestMarkFresh_AdvancesTTL(t *testing.T) {
	runner := &stubRunner{}
	c, _ := newCache(t, 10*time.Second, runner)

	const upstream = "https://git.acme.com/x.git"

	// First Get triggers the pipeline once (lastFetch absent).
	_, err := c.Get(context.Background(), upstream)
	require.NoError(t, err)
	require.Equal(t, int32(1), runner.Count(), "first Get must run the pipeline once")

	// MarkFresh advances the TTL clock directly (no Get involved).
	c.MarkFresh(upstream)

	// Second Get within the TTL window must take the fast path — no new Run.
	_, err = c.Get(context.Background(), upstream)
	require.NoError(t, err)
	require.Equal(t, int32(1), runner.Count(), "Get after MarkFresh within TTL must NOT re-run the pipeline (D-11)")
}

// -------- Plan 04-05: Cache.RunReverse passthrough ------------------------

// reverseStubRunner satisfies BOTH Run and RunReverse so it qualifies as the
// reverseRunner the Cache type-asserts. It records the RunReverse arguments so
// the passthrough test can prove they are forwarded unchanged.
type reverseStubRunner struct {
	calls         int32
	gotSrc        string
	gotDst        string
	gotPos        []string
	gotNeg        []string
	gotEnv        []string
	gotRealParent string
	reverseErr    error
}

func (r *reverseStubRunner) Run(ctx context.Context, repoDir string, upstream string) error {
	return nil
}

func (r *reverseStubRunner) RunReverse(ctx context.Context, srcBareDir, dstBareDir string, posRevs, negRevs []string, exportEnv []string, realParent string) error {
	atomic.AddInt32(&r.calls, 1)
	r.gotSrc = srcBareDir
	r.gotDst = dstBareDir
	r.gotPos = posRevs
	r.gotNeg = negRevs
	r.gotEnv = exportEnv
	r.gotRealParent = realParent
	return r.reverseErr
}

// TestCache_RunReverse_Passthrough proves Cache.RunReverse forwards every
// argument verbatim to a runner that satisfies reverseRunner, and surfaces the
// runner's error unchanged.
func TestCache_RunReverse_Passthrough(t *testing.T) {
	runner := &reverseStubRunner{reverseErr: errors.New("boom-from-runner")}
	c, _ := newCache(t, time.Second, runner)

	err := c.RunReverse(context.Background(), "/src/bare.git", "/dst/shadow.git",
		[]string{"posA", "posB"}, []string{"negA"}, []string{"GIT_OBJECT_DIRECTORY=/q"}, "realParentSHA")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom-from-runner", "runner error must surface unchanged")
	assert.Equal(t, int32(1), atomic.LoadInt32(&runner.calls), "RunReverse must be forwarded exactly once")
	assert.Equal(t, "/src/bare.git", runner.gotSrc)
	assert.Equal(t, "/dst/shadow.git", runner.gotDst)
	assert.Equal(t, []string{"posA", "posB"}, runner.gotPos)
	assert.Equal(t, []string{"negA"}, runner.gotNeg)
	assert.Equal(t, []string{"GIT_OBJECT_DIRECTORY=/q"}, runner.gotEnv,
		"the export env (push-quarantine object dirs) must be forwarded unchanged")
	assert.Equal(t, "realParentSHA", runner.gotRealParent,
		"the F2 real-parent graft SHA must be forwarded unchanged")
}

// TestCache_RunReverse_Unsupported proves a runner that implements only Run
// (the standard stubRunner) yields a clear error rather than a panic.
func TestCache_RunReverse_Unsupported(t *testing.T) {
	c, _ := newCache(t, time.Second, &stubRunner{})

	err := c.RunReverse(context.Background(), "/src", "/dst", []string{"x"}, nil, nil, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support RunReverse")
}
