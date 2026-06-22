// testhelpers_push_test.go (package gateway_test) hosts the Phase 4 push
// integration-test harness (Plan 04-07). It has two responsibilities:
//
//  1. TestMain dispatch (Task 1). The pre-receive hook installed by Plan 04-02
//     execs "<binary> push-hook --socket=$LETHE_PUSH_SOCKET". In the integration
//     tests the "<binary>" is overridden (via pipeline.SetPreReceiveHookExecPath)
//     to this very test binary's absolute path. So when git-receive-pack runs the
//     hook, control re-enters this binary's TestMain, which recognises the
//     push-hook subcommand and routes it to gateway.RunPushHook — exercising the
//     full Mechanism A IPC path (hook → UDS → HandlePushEnvelope) end-to-end.
//
//  2. Push harness helpers (Task 2). buildPushHarness, hashStore, assertAuditLine,
//     buildBareTestUpstream, newInjectingProxy, runGit, and the audit-line
//     extractors consumed by integration_push_test.go.
//
// Skip discipline: the harness skips when git/git-http-backend is unavailable or
// when runtime.GOOS is not linux/darwin (UDS reliability + sun_path budget).
package gateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/gateway"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
)

// TestMain is the test-binary entry point. When the binary is invoked as
// "<binary> push-hook --socket=...", it short-circuits into gateway.RunPushHook
// (the pre-receive hook subprocess role) and exits with 0 on an accepted verdict
// or 1 otherwise — git-receive-pack reads that exit code as the atomicity gate
// (D-04). Any other invocation runs the normal test suite via m.Run().
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "push-hook" {
		if err := gateway.RunPushHook(context.Background(), os.Args[2:]); err != nil {
			// Surface the error so the hook subprocess role is debuggable in
			// test logs (git-receive-pack relays this to the client when run
			// as a real hook; here it also satisfies the dispatch sanity check).
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// pushHarnessSeed is the original infrastructure identifier seeded into the
// upstream repo's config.yaml. The engine anonymizes it on clone; the push
// direction must deanonymize it back to this exact value (SC-1 / ENG-03).
const pushHarnessOriginalFQDN = "app.prod.company.internal"

// PushHarness owns the wired push stack for one integration test. Every field
// is independently useful to the tests in integration_push_test.go.
type PushHarness struct {
	// Gateway is the in-process gateway wrapped in an httptest.Server. Tests
	// that must SKIP the identity-header injection (the D-14 401 test) point
	// git directly at this URL.
	Gateway *httptest.Server
	// Proxy injects X-Forwarded-User then forwards to Gateway. Tests that need
	// a successful push point git at this URL.
	Proxy *httptest.Server
	// Upstream is the bare upstream repo path (file:// URL elsewhere).
	Upstream string
	// CacheRoot is the gateway's cache-root tmpdir. The per-upstream MarksDir
	// (clone-direction marks) lives at <CacheRoot>/cache/repos/<sha256(upstream)>;
	// TestPush_UnknownParent_Rejects wipes those marks to drive the Pitfall-2
	// found=false reject path.
	CacheRoot string
	// Store is the live mapping store — hashStore reads it for the D-12 check.
	Store mapping.Store
	// Logger writes the audit lines into LogBuf.
	Logger *log.Logger
	// LogBuf captures every log line (access + audit) for assertions. It is
	// concurrency-safe: the audit line is written by the UDS accept-loop
	// goroutine while the test goroutine reads the buffer.
	LogBuf *syncBuffer
}

// syncBuffer is a concurrency-safe bytes.Buffer wrapper. The gateway logger
// writes from the UDS accept-loop goroutine; the test reads from the test
// goroutine. A plain bytes.Buffer is not safe for that concurrent access.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// GatewayURL returns the direct (proxy-bypassing) gateway URL.
func (h *PushHarness) GatewayURL() string { return h.Gateway.URL }

// ProxyURL returns the identity-injecting proxy URL.
func (h *PushHarness) ProxyURL() string { return h.Proxy.URL }

// runGit runs git with args in dir (cmd.Dir = dir when non-empty), with the
// deterministic gitEnv() from integration_test.go, and fails the test with the
// combined output on a non-zero exit. Returns combined stdout+stderr.
func runGit(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = pushGitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed:\n%s", args, out)
	return out
}

// pushGitEnv extends the deterministic gitEnv() with credential/prompt
// suppression so a gateway 401 (the D-14 reject test) fails FAST instead of
// blocking on an interactive credential prompt (which would hang the test for
// the full HTTP timeout). GIT_TERMINAL_PROMPT=0 makes git error immediately
// rather than reading a username/password from the tty.
func pushGitEnv() []string {
	return append(gitEnv(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"GCM_INTERACTIVE=never",
	)
}

// runGitAllowErr runs git like runGit but returns (combinedOutput, err) instead
// of failing the test — used by the concurrent / non-fast-forward tests that
// EXPECT a non-zero exit.
func runGitAllowErr(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = pushGitEnv()
	out, err := cmd.CombinedOutput()
	return out, err
}

// buildBareTestUpstream creates a fresh bare git repo in a short tmpdir and
// returns its path. A short path (os.MkdirTemp("", ...)) is used rather than
// t.TempDir() so downstream UDS socket paths under the cache dir stay inside the
// 104-byte sun_path budget on Darwin (mirrors push_test.go's shortSockPath).
func buildBareTestUpstream(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lethe-upstream")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bare := filepath.Join(dir, "upstream.git")
	runGit(t, "", "init", "--bare", "-q", bare)
	return bare
}

// newInjectingProxy wraps an httputil.ReverseProxy that injects headerName:
// headerValue on every forwarded request, then serves it via httptest.Server.
// Production deploys the same shape (oauth2-proxy / Caddy / Traefik sets
// X-Forwarded-User). t.Cleanup closes the server.
func newInjectingProxy(t *testing.T, target string, headerName, headerValue string) *httptest.Server {
	t.Helper()
	targetURL, err := url.Parse(target)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	origDirector := proxy.Director
	proxy.Director = func(r *http.Request) {
		origDirector(r)
		r.Header.Set(headerName, headerValue)
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv
}

// buildPushHarness composes the full push stack: bare upstream seeded with one
// anonymizable commit, a live bbolt mapping store, the anonymization engine, the
// pipeline runner, the cache, the in-process gateway (push enabled), the UDS
// push socket, and the identity-injecting reverse proxy. It also overrides the
// pre-receive hook exec path to this test binary (so the hook dispatches
// push-hook via TestMain) and restores it in t.Cleanup.
//
// Skips the test when git-http-backend is unresolvable or GOOS is not
// linux/darwin.
func buildPushHarness(t *testing.T) *PushHarness {
	t.Helper()

	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("push integration tests require a Unix-domain-socket-reliable OS; GOOS=%s", runtime.GOOS)
	}
	gitHTTPBackendPath := resolveGitHTTPBackendOrSkip(t)

	// Short cache root so <cacheRoot>/lethe-push.sock stays inside the 104-byte
	// sun_path budget on Darwin (push_test.go shortSockPath rationale).
	cacheRoot, err := os.MkdirTemp("", "lc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(cacheRoot) })

	// Bare upstream + one seed commit carrying the original FQDN.
	upstreamPath := buildBareTestUpstream(t)
	seedUpstreamCommit(t, upstreamPath)
	upstreamURL := "file://" + upstreamPath

	mappingPath := filepath.Join(cacheRoot, "mapping.db")
	store, err := mapping.Open(mappingPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := engine.NewWithPatterns([]byte(integrationTestSecret), store, engine.PatternSet{})
	require.NoError(t, err)

	// Phase 26 ("the vanne"): the clone is a pure store-driven table-applier, so
	// the seed FQDN must be FROZEN into the mapping before any clone for the
	// read-path to anonymize it (and for the push-side deanonymize to restore it
	// byte-identically). Production reaches this via scan→freeze; the push harness
	// seeds it directly so every push test exercises a non-trivial round-trip.
	_, err = eng.Mint(pushHarnessOriginalFQDN, engine.CategoryFQDN)
	require.NoError(t, err)

	runner := pipeline.NewRunner(eng)

	cacheDir := filepath.Join(cacheRoot, "cache")
	c, err := cache.New(cacheDir, 30*time.Second, runner, "phase4-fp")
	require.NoError(t, err)

	cfg := &config.Config{
		Repos: config.ReposConfig{
			Repos: []config.RepoEntry{
				{Path: "myrepo", Upstream: upstreamURL},
			},
		},
	}

	logBuf := &syncBuffer{}
	var logSink interface {
		Write(p []byte) (int, error)
	} = logBuf
	if os.Getenv("LETHE_TEST_DEBUG") != "" {
		logSink = newTeeWriter(logBuf, os.Stderr)
	}
	logger := log.New(logSink, "", log.LstdFlags|log.LUTC)

	// Override the pre-receive hook exec path to this test binary so the hook
	// dispatches the push-hook subcommand back into TestMain. The pipeline's
	// installPreReceiveHook consults LETHE_HOOK_EXEC_PATH at install time
	// (inside cache.Get on the first push). Production never sets this var, so
	// production hooks always exec /proc/self/exe (T-04-26). Every push test
	// sets the SAME value (this binary), so the process-global env write is
	// safe under parallel subtests.
	testBinary, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Setenv("LETHE_HOOK_EXEC_PATH", testBinary))

	pushSocketPath := filepath.Join(cacheRoot, "lethe-push.sock")

	handler, readHandler := gateway.New(
		c, cfg, gitHTTPBackendPath, logger,
		gateway.WithRemoteUserHeader("X-Forwarded-User"),
		gateway.WithPushSocketPath(pushSocketPath),
	)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	sockCleanup, err := gateway.StartPushSocket(ctx, pushSocketPath, readHandler.HandlePushEnvelope)
	require.NoError(t, err)
	t.Cleanup(sockCleanup)

	gatewaySrv := httptest.NewServer(handler)
	t.Cleanup(gatewaySrv.Close)

	proxySrv := newInjectingProxy(t, gatewaySrv.URL, "X-Forwarded-User", "alice@test")

	return &PushHarness{
		Gateway:   gatewaySrv,
		Proxy:     proxySrv,
		Upstream:  upstreamPath,
		CacheRoot: cacheRoot,
		Store:     store,
		Logger:    logger,
		LogBuf:    logBuf,
	}
}

// seedUpstreamCommit creates a MULTI-commit history (≥2 commits) on
// refs/heads/main of the bare upstream repo via a throwaway working clone.
//
// The FIRST commit keeps the original config.yaml + README.md content so the
// read path anonymizes the FQDN and the existing TestPush_EndToEnd content
// assertions still hold. A SECOND commit is layered on top so the upstream has a
// real ancestry depth of ≥2 — this is the F2 blind spot fix (D-08): the prior
// single-commit seed made a flattened root tree-indistinguishable from a correct
// child, which is exactly why the suite missed the F2 ancestry-flattening bug
// (RESEARCH §"Why the test suite missed it"). With ≥2 commits, a push that
// flattens history is now detectable via `git merge-base --is-ancestor` and
// `rev-list --count`.
func seedUpstreamCommit(t *testing.T, bareUpstream string) {
	t.Helper()
	work, err := os.MkdirTemp("", "lethe-seed")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(work) })

	runGit(t, "", "clone", "-q", bareUpstream, work)
	require.NoError(t, os.WriteFile(
		filepath.Join(work, "config.yaml"),
		[]byte("endpoint: "+pushHarnessOriginalFQDN+"\n"),
		0o600,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(work, "README.md"),
		[]byte("# push integration seed\n"),
		0o600,
	))
	runGit(t, work, "add", "config.yaml", "README.md")
	runGit(t, work, "commit", "-q", "-m", "seed commit")

	// Second seed commit — gives the upstream a real ancestry depth of ≥2 (the
	// F2 blind-spot fix). A flattened push would collapse this to a single root.
	require.NoError(t, os.WriteFile(
		filepath.Join(work, "HISTORY.md"),
		[]byte("# seed history layer 2\n"),
		0o600,
	))
	runGit(t, work, "add", "HISTORY.md")
	runGit(t, work, "commit", "-q", "-m", "seed commit 2")

	// Ensure the branch is named main, then push it to the bare upstream.
	runGit(t, work, "branch", "-M", "main")
	runGit(t, work, "push", "-q", "origin", "main")
}

// hashStore walks store.List(), sorts the entries deterministically, and returns
// the hex SHA-256 of the canonical concatenation. Two calls returning the same
// hash prove the store is byte-unchanged (D-12: the push direction never mints
// mappings).
func hashStore(t *testing.T, store mapping.Store) string {
	t.Helper()
	entries, err := store.List()
	require.NoError(t, err)
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, fmt.Sprintf("%s\x00%s\x00%s", e.Category, e.Original, e.Fake))
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte("\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// auditLineRe is the D-15 audit-line shape (the verdict is asserted separately
// so a single regex serves accepted + rejected:<category> alike).
var auditLineRe = regexp.MustCompile(`lethe: push req_id=\S+ client=\S+ upstream=[0-9a-f]{8} refs=.* verdict=(accepted|rejected:\S+) duration_ms=\d+`)

// assertAuditLine asserts line matches the D-15 shape AND carries wantVerdict.
func assertAuditLine(t *testing.T, line string, wantVerdict string) {
	t.Helper()
	require.True(t, auditLineRe.MatchString(line),
		"audit line does not match D-15 shape: %q", line)
	require.Contains(t, line, "verdict="+wantVerdict,
		"audit line verdict mismatch (want %q): %q", wantVerdict, line)
}

// extractAuditLines returns every audit line (prefix "lethe: push ") from the
// log buffer, in order of appearance.
func extractAuditLines(t *testing.T, buf *syncBuffer) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "lethe: push ") {
			out = append(out, line)
		}
	}
	return out
}

// waitForAuditLines polls the log buffer until it contains at least want audit
// lines or the timeout elapses, then returns whatever it found. The gateway
// writes the audit line from the UDS accept-loop goroutine; in the smart-HTTP
// push flow that write races (very slightly) with the git client observing the
// HTTP response completing, so the test must wait for the line to land rather
// than reading the buffer the instant `git push` returns.
func waitForAuditLines(t *testing.T, h *PushHarness, want int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := extractAuditLines(t, h.LogBuf)
		if len(lines) >= want {
			return lines
		}
		if time.Now().After(deadline) {
			return lines
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// teeWriter fans writes out to two sinks. Used (LETHE_TEST_DEBUG) to mirror the
// gateway log to stderr while still capturing it for assertions.
type teeWriter struct {
	a, b interface{ Write([]byte) (int, error) }
}

func newTeeWriter(a, b interface{ Write([]byte) (int, error) }) *teeWriter {
	return &teeWriter{a: a, b: b}
}

func (t *teeWriter) Write(p []byte) (int, error) {
	t.a.Write(p)
	return t.b.Write(p)
}

// extractAuditLine returns the single audit line in buf, failing if there is not
// exactly one.
func extractAuditLine(t *testing.T, buf *syncBuffer) string {
	t.Helper()
	lines := extractAuditLines(t, buf)
	require.Len(t, lines, 1, "expected exactly one audit line, got %d:\n%s", len(lines), buf.String())
	return lines[0]
}
