// runner_test.go — focused unit tests for the pipeline Runner (Plan 02-05).
//
// Test seam strategy (per plan constraint: production runner.go is PRISTINE):
//
//	The production Runner struct holds only an *engine.Engine field and contains
//	no test-only methods or fields. To inject a failing transform we wrap the
//	engine.Store at the storage layer via erroringStore, which causes
//	engine.Anonymize to return a synthetic error once the store List call count
//	exceeds failAfter (Phase 26: the store-driven sweep calls List once per blob;
//	the clone no longer mints, so Put is off the Anonymize path). This makes the
//	transformer goroutine propagate the error through pw2.CloseWithError,
//	triggering the runner's atomic cleanup path — exactly the failure mode the
//	crash-recovery test must exercise.
//
//	Lives entirely in runner_test.go; production runner.go is unaffected.
package pipeline_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	pipeline "github.com/zkarahacane/lethe/internal/pipeline"
)

// ---------------------------------------------------------------------------
// Compile-time assertion: *Runner satisfies cache.Runner.
// ---------------------------------------------------------------------------

// var _ verifies at compile time that *pipeline.Runner satisfies the
// consumer-defined cache.Runner interface (defined in internal/cache/cache.go).
// This locks in the contract that the cache layer can hold a *Runner directly
// without an import cycle.
var _ cache.Runner = (*pipeline.Runner)(nil)

// ---------------------------------------------------------------------------
// Test-seam: erroringStore + newErroringEngine
// ---------------------------------------------------------------------------

// erroringStore wraps engine.Store and returns a synthetic List error after
// failAfter successful List calls. It lives here in runner_test.go so that
// production runner.go contains no test-only code paths (plan constraint).
//
// Mechanism (Phase 26 — "the vanne"): the store-driven engine.Anonymize calls
// Store.List() once per blob to drive the forward sweep; once List fails,
// Anonymize returns the wrapped error. The pipeline's transformer goroutine
// propagates it via pw2.CloseWithError, triggering the runner's atomic cleanup
// path. (Pre-Phase-26 this seam injected via Put — the clone no longer mints, so
// Put is never on the Anonymize path; List is the symmetric per-blob hook.)
type erroringStore struct {
	inner     engine.Store
	failAfter int32
	lists     int32
}

func (s *erroringStore) Get(o string) (string, bool, error) {
	return s.inner.Get(o)
}

func (s *erroringStore) GetReverse(f string) (string, bool, error) {
	return s.inner.GetReverse(f)
}

func (s *erroringStore) Put(o, f string, c engine.Category) error {
	return s.inner.Put(o, f, c)
}

func (s *erroringStore) List() ([]engine.Entry, error) {
	n := atomic.AddInt32(&s.lists, 1)
	if n > s.failAfter {
		return nil, fmt.Errorf("synthetic list failure at call %d", n)
	}
	return s.inner.List()
}

func (s *erroringStore) Export() (map[string]engine.Entry, error) {
	return s.inner.Export()
}

func (s *erroringStore) Close() error {
	return s.inner.Close()
}

// newErroringEngine creates an *engine.Engine whose Store returns a synthetic
// List error after failAfter successful List calls. The inner bbolt store is
// backed by a fresh temporary database registered for cleanup via tb.Cleanup.
//
// When failAfter == 0, every List call fails (first call triggers the error).
// When failAfter >= 1, the first failAfter calls succeed; call (failAfter+1)
// and all subsequent calls fail. Since the store-driven Anonymize calls List
// once per blob, failAfter=N makes the (N+1)-th blob's Anonymize error.
func newErroringEngine(tb helperTB, failAfter int32) *engine.Engine {
	dbPath := tempDir(tb) + "/erroring-pipeline-test.db"
	inner, err := mapping.Open(dbPath)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = inner.Close() })
	wrapped := &erroringStore{inner: inner, failAfter: failAfter}
	eng, err := engine.New([]byte(testSecret), wrapped)
	require.NoError(tb, err)
	return eng
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestRunner_NilEngineConstructorPanics encodes the "non-nil engine required"
// precondition on NewRunner. A nil engine is a programmer error; panic is the
// appropriate signal (mirrors the pattern from engine.New: explicit guard at
// constructor boundary).
func TestRunner_NilEngineConstructorPanics(t *testing.T) {
	assert.Panics(t, func() { pipeline.NewRunner(nil) })
}

// TestRunner_IdentityRoundTrip exercises the happy path:
//   - Single-commit synthetic repo, text content, identity engine (no patterns).
//   - Run succeeds; bare.git/HEAD exists; git fsck passes; both marks files
//     are persisted for the next incremental run.
//
// This is a focused unit test; full SC-1 and SC-2 integration coverage lives
// in plan 02-07.
func TestRunner_IdentityRoundTrip(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{
			Files:   map[string][]byte{"readme.txt": []byte("hello world")},
			Message: "initial commit",
		},
	})

	cacheDir := t.TempDir()
	repoDir := filepath.Join(cacheDir, "bare.git")
	exportMarks := filepath.Join(cacheDir, "export-marks.txt")
	importMarks := filepath.Join(cacheDir, "import-marks.txt")

	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)

	err := r.Run(context.Background(), repoDir, "file://"+src)
	require.NoError(t, err, "Run should succeed on a simple single-commit repo")

	// (a) bare.git/HEAD must exist (valid bare repo on disk).
	_, statErr := os.Stat(filepath.Join(repoDir, "HEAD"))
	assert.NoError(t, statErr, "bare.git/HEAD must exist after successful run")

	// (b) git fsck --no-progress must exit 0 with no error: lines (SC-1 spot-check).
	out, fsckErr := runTestGitCmd(t, repoDir, "fsck", "--no-progress")
	require.NoError(t, fsckErr, "git fsck should pass after pipeline run")
	for _, line := range splitLines(out) {
		assert.False(t, bytes.HasPrefix([]byte(line), []byte("error:")),
			"git fsck output must contain no error: lines; got: %s", line)
	}

	// (c) git rev-parse HEAD must return a 40-char SHA-1.
	headOut, headErr := runTestGitCmd(t, repoDir, "rev-parse", "HEAD")
	require.NoError(t, headErr, "git rev-parse HEAD must succeed")
	sha := trimNL(string(headOut))
	assert.Len(t, sha, 40, "rev-parse HEAD must return a 40-char SHA-1")

	// (d) Both marks files must exist (RESEARCH.md two-marks-file pattern, D-06 deviation).
	_, expStatErr := os.Stat(exportMarks)
	assert.NoError(t, expStatErr, "export-marks.txt must exist after successful run")

	_, impStatErr := os.Stat(importMarks)
	assert.NoError(t, impStatErr, "import-marks.txt must exist after successful run")
}

// TestRunner_CrashRecoveryRemovesArtifacts verifies T-02-04: on any pipeline
// error, the ENTIRE per-upstream parent directory (bare.git + export-marks.txt
// + import-marks.txt + any sidecars) is removed atomically in a SINGLE
// os.RemoveAll syscall. This test checks the parent directory itself is gone —
// not just its children — confirming the single-syscall invariant.
//
// Injection mechanism (Phase 26): newErroringEngine with failAfter=1 lets the
// first blob's Anonymize succeed (its store List works, fast-export makes
// progress), then errors on the second blob's List — causing the transformer
// goroutine to propagate the error through the errgroup.
func TestRunner_CrashRecoveryRemovesArtifacts(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"a.txt": []byte("payment-service-prod")}},
		{Files: map[string][]byte{"b.txt": []byte("worker-node-03.dc2")}},
	})

	cacheDir := t.TempDir()
	repoDir := filepath.Join(cacheDir, "bare.git")
	parent := filepath.Dir(repoDir) // == cacheDir

	// Engine fails on the second blob's store List: at least one Anonymize
	// succeeds (so fast-export makes progress), then a later one errors —
	// triggering the runner's cleanup path.
	eng := newErroringEngine(t, 1)
	r := pipeline.NewRunner(eng)

	err := r.Run(context.Background(), repoDir, "file://"+src)
	require.Error(t, err, "Run must return an error when the engine fails")
	assert.Contains(t, err.Error(), "pipeline:",
		"error must carry the pipeline: prefix")

	// Single-syscall atomic cleanup invariant: parent dir itself is gone.
	_, statErr := os.Stat(parent)
	assert.True(t, os.IsNotExist(statErr),
		"parent dir must be gone after error (T-02-04 atomic single-syscall): %v", statErr)

	// Child entries (bare repo + marks files) are gone because the parent is gone.
	_, statErr = os.Stat(repoDir)
	assert.True(t, os.IsNotExist(statErr), "bare.git must not exist after cleanup")

	_, statErr = os.Stat(filepath.Join(parent, "export-marks.txt"))
	assert.True(t, os.IsNotExist(statErr), "export-marks.txt must not exist after cleanup")

	_, statErr = os.Stat(filepath.Join(parent, "import-marks.txt"))
	assert.True(t, os.IsNotExist(statErr), "import-marks.txt must not exist after cleanup")
}

// TestRunner_CancellationPropagates verifies that context cancellation
// propagates through the errgroup to both git subprocesses and that Run
// returns within 5 seconds (no zombie subprocess). exec.CommandContext sends
// SIGKILL on context done; CloseWithError unblocks downstream goroutines.
func TestRunner_CancellationPropagates(t *testing.T) {
	// Build a multi-commit fixture large enough that the pipeline takes
	// measurable time, giving the goroutine time to cancel before completion.
	commits := make([]CommitSpec, 20)
	for i := range commits {
		commits[i] = CommitSpec{
			Files:   map[string][]byte{fmt.Sprintf("file%02d.txt", i): []byte(fmt.Sprintf("content line %d", i))},
			Message: fmt.Sprintf("commit %d", i),
		}
	}
	src := buildTestRepo(t, commits)

	cacheDir := t.TempDir()
	repoDir := filepath.Join(cacheDir, "bare.git")

	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- r.Run(ctx, repoDir, "file://"+src)
	}()

	select {
	case err := <-done:
		// Either the run finished very fast (on a fast machine with a small repo)
		// or it was cancelled. Either way it returned — no zombie.
		t.Logf("Run returned (expected on cancellation): %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return within 5 seconds after context cancellation (zombie subprocess guard)")
	}
}

// ---------------------------------------------------------------------------
// Phase 4 push-direction tests (Plan 04-02)
// ---------------------------------------------------------------------------

// TestRunner_Run_InstallsPreReceiveHook verifies Landmine 6: at the end of the
// Run success path, the pre-receive hook is installed (mode 0755, execs the
// resolved Lethe binary's push-hook subcommand) and http.receivepack is enabled,
// so any bare.git the read path creates is immediately push-ready.
func TestRunner_Run_InstallsPreReceiveHook(t *testing.T) {
	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"readme.txt": []byte("hello world")}, Message: "initial commit"},
	})

	cacheDir := t.TempDir()
	repoDir := filepath.Join(cacheDir, "bare.git")

	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)
	require.NoError(t, r.Run(context.Background(), repoDir, "file://"+src))

	// (a) hooks/pre-receive exists with mode 0755.
	hookPath := filepath.Join(repoDir, "hooks", "pre-receive")
	info, statErr := os.Stat(hookPath)
	require.NoError(t, statErr, "hooks/pre-receive must exist after successful Run")
	assert.Equal(t, os.FileMode(0755), info.Mode().Perm(), "pre-receive hook must be mode 0755")

	// (b) hook content execs the RESOLVED Lethe binary push-hook subcommand —
	// NOT the literal /proc/self/exe, which resolves to the shell (busybox on
	// alpine) when git runs the "#!/bin/sh"-shebanged hook. See
	// preReceiveHookExecPath.
	content, readErr := os.ReadFile(hookPath)
	require.NoError(t, readErr)
	selfExe, exeErr := os.Executable()
	require.NoError(t, exeErr)
	assert.Contains(t, string(content), selfExe+" push-hook",
		"hook must exec the resolved Lethe binary's push-hook subcommand")
	assert.NotContains(t, string(content), "/proc/self/exe",
		"hook must not exec the literal /proc/self/exe (resolves to the shell under a #!/bin/sh hook)")

	// (c) http.receivepack is enabled on the bare repo.
	rpOut, rpErr := runTestGitCmd(t, repoDir, "config", "--get", "http.receivepack")
	require.NoError(t, rpErr, "git config --get http.receivepack must succeed")
	assert.Equal(t, "true", trimNL(string(rpOut)), "http.receivepack must be true after Run")
}

// TestInstallPreReceiveHook_Idempotent verifies that installPreReceiveHook can be
// called repeatedly without error and produces identical content each time.
func TestInstallPreReceiveHook_Idempotent(t *testing.T) {
	tmp := t.TempDir()

	require.NoError(t, pipeline.ExportedInstallPreReceiveHook(tmp), "first install must succeed")
	hookPath := filepath.Join(tmp, "hooks", "pre-receive")
	first, err := os.ReadFile(hookPath)
	require.NoError(t, err)

	require.NoError(t, pipeline.ExportedInstallPreReceiveHook(tmp), "second install must succeed")
	second, err := os.ReadFile(hookPath)
	require.NoError(t, err)

	assert.Equal(t, first, second, "hook content must be unchanged on re-install (idempotent)")
}

// TestRunner_RunReverse_EndToEnd exercises the full push-direction reverse
// pipeline: anonymize a source repo into srcBareDir via Run, then RunReverse it
// into a freshly-initialised dstBareDir and assert the deanonymized content is the
// original infra token (the bijection survives the git subprocess layer).
func TestRunner_RunReverse_EndToEnd(t *testing.T) {
	ctx := context.Background()

	// Original content carries an infra pattern that the engine will anonymize.
	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"svc.yaml": []byte("host: app.prod.acme.internal")}, Message: "add service"},
	})

	// Shared engine: same HMAC secret means Anonymize/Deanonymize form a bijection.
	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)

	// Step 1: anonymize into srcBareDir (the read-side bare.git).
	srcCacheDir := t.TempDir()
	srcBareDir := filepath.Join(srcCacheDir, "bare.git")
	require.NoError(t, r.Run(ctx, srcBareDir, "file://"+src), "anonymize pipeline must succeed")

	// Discover the ref that Run produced (default branch name varies by git config).
	headRef := trimNL(string(mustGitOut(t, srcBareDir, "symbolic-ref", "HEAD")))
	require.NotEmpty(t, headRef, "anonymized bare repo must have a symbolic HEAD")

	// Step 2: init a fresh dst bare repo (the shadow.git).
	dstCacheDir := t.TempDir()
	dstBareDir := filepath.Join(dstCacheDir, "shadow.git")
	_, initErr := pipeline.ExportedRunGitCommand(ctx, "", "init", "--bare", dstBareDir)
	require.NoError(t, initErr, "git init --bare dst must succeed")

	// Step 3: reverse pipeline — deanonymize srcBareDir's ref into dstBareDir.
	// Empty realParent: no F2 graft on this single-commit-from-root export.
	require.NoError(t, r.RunReverse(ctx, srcBareDir, dstBareDir, []string{headRef}, nil, nil, ""),
		"RunReverse must succeed")

	// Step 4: the deanonymized file content in dst must equal the original token.
	deanonContent := trimNL(string(mustGitOut(t, dstBareDir, "show", headRef+":svc.yaml")))
	assert.Equal(t, "host: app.prod.acme.internal", deanonContent,
		"RunReverse must deanonymize back to the original infra token (bijection)")
}

// TestRunner_RunReverse_AllDeletes_NoOp verifies Landmine 5: when positiveRevs is
// empty, RunReverse returns nil immediately without invoking fast-export — the dst
// bare repo is left untouched (no refs created).
func TestRunner_RunReverse_AllDeletes_NoOp(t *testing.T) {
	ctx := context.Background()

	src := buildTestRepo(t, []CommitSpec{
		{Files: map[string][]byte{"a.txt": []byte("payment-service-prod")}, Message: "c1"},
	})
	eng := newTestEngine(t)
	r := pipeline.NewRunner(eng)

	srcCacheDir := t.TempDir()
	srcBareDir := filepath.Join(srcCacheDir, "bare.git")
	require.NoError(t, r.Run(ctx, srcBareDir, "file://"+src))

	dstCacheDir := t.TempDir()
	dstBareDir := filepath.Join(dstCacheDir, "shadow.git")
	_, initErr := pipeline.ExportedRunGitCommand(ctx, "", "init", "--bare", dstBareDir)
	require.NoError(t, initErr)

	// No positive revs → no-op early return (Landmine 5).
	require.NoError(t, r.RunReverse(ctx, srcBareDir, dstBareDir, nil, nil, nil, ""),
		"RunReverse with empty positiveRevs must be a no-op returning nil")

	// dst must have NO refs — fast-export/fast-import never ran.
	refsOut, _ := runTestGitCmd(t, dstBareDir, "show-ref")
	assert.Empty(t, trimNL(string(refsOut)), "dst bare repo must have no refs after no-op RunReverse")
}

// mustGitOut runs git in dir and returns stdout bytes, failing the test on error.
func mustGitOut(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	out, err := runTestGitCmd(t, dir, args...)
	require.NoError(t, err, "git %v", args)
	return out
}

// ---------------------------------------------------------------------------
// Internal test helpers (runner_test.go scope only)
// ---------------------------------------------------------------------------

// runTestGitCmd runs git with the given args in dir and returns the combined
// stdout bytes. Used by TestRunner_IdentityRoundTrip for fsck and rev-parse
// assertions without depending on the exec.go export bridge.
func runTestGitCmd(t *testing.T, dir string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %v: %w\nstderr: %s", args, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// splitLines splits b on '\n' and returns non-empty lines as strings.
func splitLines(b []byte) []string {
	var parts []string
	start := 0
	for i, ch := range b {
		if ch == '\n' {
			if i > start {
				parts = append(parts, string(b[start:i]))
			}
			start = i + 1
		}
	}
	if start < len(b) {
		parts = append(parts, string(b[start:]))
	}
	return parts
}

// trimNL strips trailing newline characters from s.
func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
