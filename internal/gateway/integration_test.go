// integration_test.go closes Phase 3 ROADMAP Success Criteria 1-4 in a
// single black-box test file (package gateway_test). Each test spins up
// the real internal/gateway handler wrapped in httptest.NewServer and
// either exercises the handler with a real `git` client subprocess or
// inspects the captured *cgi.Handler via the SetServeCGIHandlerForTesting
// seam.
//
// Requirement coverage:
//
//	GW-01 → TestGatewayRead_Clone, TestGatewayRead_Fetch
//	GW-04 → TestGatewayRead_CacheFastPath
//	GW-05 → TestGatewayRead_ProtocolV1Forced, TestGatewayRead_CGIEnvComplete
//	D-04  → TestGatewayRead_404UnknownRepo, TestGatewayRead_ReceivePackRoutesToPush
//
// SC mapping (ROADMAP):
//
//	SC-1 → TestGatewayRead_Clone
//	SC-2 → TestGatewayRead_Fetch + TestGatewayRead_CacheFastPath
//	SC-3 → TestGatewayRead_ProtocolV1Forced
//	SC-4 → TestGatewayRead_CGIEnvComplete
//
// Every git-subprocess test injects deterministic GIT_AUTHOR_* env vars
// (mirror of internal/pipeline/testhelper_test.go) so commit SHAs are
// reproducible inside a single test run. Every test that touches the
// package-level serveCGIHandler seam restores it via t.Cleanup.
package gateway_test

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/gateway"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/pipeline"
)

// integrationTestSecret is the shared test HMAC seed for this file.
const integrationTestSecret = "phase-3-integration-test-secret!"

// fakeFQDNPattern matches the engine generator's FQDN output shape
// "<animal>.<noun>.<noun>.internal". Used to assert anonymization
// actually substituted a fake FQDN without locking the test to a
// specific gofakeit seed output (which would be brittle).
var fakeFQDNPattern = regexp.MustCompile(`[a-z0-9][a-z0-9-]*\.[a-z0-9][a-z0-9-]*\.[a-z0-9][a-z0-9-]*\.internal`)

// resolveGitHTTPBackendOrSkip mirrors cmd/lethe-gateway/main.go's Gate D.
// Tests skip cleanly when git-http-backend is unavailable so the
// integration suite is portable across hosts that may not ship the
// supporting binary (rare, but defends CI environments that only
// install minimal git packages).
func resolveGitHTTPBackendOrSkip(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skipf("git --exec-path failed: %v", err)
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		t.Skip("git --exec-path returned empty path")
	}
	path := filepath.Join(dir, "git-http-backend")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("git-http-backend not found at %s: %v", path, err)
	}
	return path
}

// gitEnv returns the deterministic env vars used for every subprocess
// invocation in this file. Mirror of internal/pipeline/testhelper_test.go.
func gitEnv() []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@test.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@test.com",
		"GIT_AUTHOR_DATE=2024-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2024-01-01T00:00:00Z",
	)
}

// buildTestRepo materialises a non-bare git repo on disk with the
// supplied files in a single commit. Replicates the
// internal/cache/cache_integration_test.go:buildSyntheticRepo helper
// (different package — cannot be imported).
//
// Returns the repo directory path; t.TempDir handles cleanup.
func buildTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = gitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	run("init", "-q")
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "Test")

	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		run("add", name)
	}
	run("commit", "-q", "-m", "initial commit")
	return dir
}

// addCommit appends a single new file + commit to an existing repo.
// Used by TestGatewayRead_Fetch to grow the source history.
func addCommit(t *testing.T, repoDir, filename, content, message string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, filename), []byte(content), 0o600))
	for _, args := range [][]string{
		{"add", filename},
		{"commit", "-q", "-m", message},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = gitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// countingRunner wraps cache.Runner and atomically counts Run
// invocations. Mirror of the countingRunner in
// internal/cache/cache_integration_test.go (different package — cannot
// be imported).
type countingRunner struct {
	inner cache.Runner
	calls int64
}

func (c *countingRunner) Run(ctx context.Context, repoDir, upstream string) error {
	atomic.AddInt64(&c.calls, 1)
	return c.inner.Run(ctx, repoDir, upstream)
}

func (c *countingRunner) Calls() int64 { return atomic.LoadInt64(&c.calls) }

// testGatewayHarness owns the wired stack so tests can invalidate the
// cache and inspect runner-call counts. Each field is independently
// useful to the tests below.
type testGatewayHarness struct {
	handler http.Handler
	cache   *cache.Cache
	runner  *countingRunner

	// eng/store expose the wired anonymization engine + its mapping store so a
	// test can FREEZE originals before cloning. Phase 26 ("the vanne"): the clone
	// is a pure store-driven table-applier, so a value is anonymized at clone time
	// only if it is in the store. End-to-end clone/push tests must therefore seed
	// the table first (mirroring the production scan→freeze→clone workflow).
	eng   *engine.Engine
	store *mapping.BoltStore
}

// freeze mints + persists a fake for each original under the given category into
// the harness store, so the next clone substitutes them. It uses the engine's
// own deterministic minter (engine.Mint) so the frozen fakes match what the
// generators produce (e.g. an FQDN fake keeps the .internal TLD).
//
// Call freeze BEFORE the first clone (cache cold): the forward sweep reads the
// table when the anonymized bare repo is built. A test that needs to freeze
// after a warm clone must invalidate the cache itself.
func (h *testGatewayHarness) freeze(t *testing.T, cat engine.Category, originals ...string) {
	t.Helper()
	for _, o := range originals {
		_, err := h.eng.Mint(o, cat)
		require.NoError(t, err, "freeze %q", o)
	}
}

// buildTestGateway wires the full gateway stack against a file:// upstream
// pointing at srcRepoPath. ttl is the cache TTL window — pass 0 to make
// every Get hit the slow path (Runner is invoked), pass a large value
// (e.g. 30s) to exercise the cache fast path (Runner is NOT invoked on
// the second Get within the window).
//
// This helper bypasses config.LoadAndInject — the *config.Config is
// constructed literally with a file:// upstream URL. Production code
// would reject this via validateUpstreamURL (https-only); the bypass is
// safe here because the literal construction skips that validation path.
func buildTestGateway(t *testing.T, srcRepoPath, repoName string, ttl time.Duration) *testGatewayHarness {
	t.Helper()
	gitHTTPBackendPath := resolveGitHTTPBackendOrSkip(t)

	cacheRoot := t.TempDir()
	mappingPath := filepath.Join(t.TempDir(), "mapping.db")

	store, err := mapping.Open(mappingPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := engine.NewWithPatterns([]byte(integrationTestSecret), store, engine.PatternSet{})
	require.NoError(t, err)

	innerRunner := pipeline.NewRunner(eng)
	cRunner := &countingRunner{inner: innerRunner}

	c, err := cache.New(cacheRoot, ttl, cRunner, "test-fingerprint-v1")
	require.NoError(t, err)

	cfg := &config.Config{
		Repos: config.ReposConfig{
			Repos: []config.RepoEntry{
				{Path: repoName, Upstream: "file://" + srcRepoPath},
			},
		},
	}

	// Discard the access log — passing real test output would obscure
	// failure diagnostics. The logger is still wired so cgi.Handler.Stderr
	// has a valid sink.
	logger := log.New(io.Discard, "", 0)
	handler, _ := gateway.New(c, cfg, gitHTTPBackendPath, logger)

	return &testGatewayHarness{
		handler: handler,
		cache:   c,
		runner:  cRunner,
		eng:     eng,
		store:   store,
	}
}

// atomicCGIHandler is a tiny atomic-pointer wrapper around *cgi.Handler
// used by the protocol-v1 + env-shape tests to capture the value
// constructed by serveCGI without racing the request goroutine.
type atomicCGIHandler struct {
	v atomic.Pointer[cgi.Handler]
}

func (a *atomicCGIHandler) Store(h *cgi.Handler) { a.v.Store(h) }
func (a *atomicCGIHandler) Load() *cgi.Handler   { return a.v.Load() }

// ---------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------

// TestGatewayRead_Clone exercises GW-01 + SC-1 end-to-end.
//
//  1. Build a source repo containing a file with an anonymizable FQDN.
//  2. Wire the gateway against that repo via buildTestGateway with TTL=0
//     so the runner runs on every Get (the cache fast path is exercised
//     by TestGatewayRead_CacheFastPath).
//  3. Spin up an httptest.Server in front of the handler.
//  4. Run `git clone <server>/myrepo <tmp>` as a real subprocess.
//  5. Assert exit 0; config.yaml does NOT contain the original FQDN;
//     config.yaml DOES contain a fake-shaped FQDN.
func TestGatewayRead_Clone(t *testing.T) {
	src := buildTestRepo(t, map[string]string{
		"config.yaml": "endpoint: api.prod.company.internal\n",
		"README.md":   "# integration test repo\n",
	})

	h := buildTestGateway(t, src, "myrepo", 0)
	// Phase 26: freeze the FQDN into the table before cloning so the store-driven
	// clone substitutes it (the clone no longer auto-detects).
	h.freeze(t, engine.CategoryFQDN, "api.prod.company.internal")
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	cloneDest := t.TempDir()
	cmd := exec.Command("git", "clone", "-q", srv.URL+"/myrepo", cloneDest)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git clone failed: %s", out)

	content, err := os.ReadFile(filepath.Join(cloneDest, "config.yaml"))
	require.NoError(t, err, "config.yaml missing from cloned working tree")

	contentStr := string(content)
	assert.NotContains(t, contentStr, "company.internal",
		"original FQDN must be anonymized away from the cloned working tree (GW-01 / SC-1)")
	assert.True(t, fakeFQDNPattern.MatchString(contentStr),
		"cloned config.yaml must contain a fake-shaped <a>.<b>.<c>.internal FQDN; got: %q", contentStr)
}

// TestGatewayRead_Fetch exercises GW-01 incremental fetch + SC-2.
//
// Flow:
//
//  1. Build a source repo with 2 commits.
//  2. Clone via the gateway (warms cache).
//  3. Add a third commit to source.
//  4. Invalidate the gateway's cache so the next Get rebuilds.
//  5. Run `git fetch` from the existing clone.
//  6. Assert exit 0 and git rev-list --count shows 3 commits.
func TestGatewayRead_Fetch(t *testing.T) {
	src := buildTestRepo(t, map[string]string{
		"first.yaml":  "v: 1\n",
		"second.yaml": "v: 2\n",
	})
	addCommit(t, src, "third.yaml", "v: 3\n", "second commit")

	h := buildTestGateway(t, src, "myrepo", 30*time.Second)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	cloneDest := t.TempDir()
	cmd := exec.Command("git", "clone", "-q", srv.URL+"/myrepo", cloneDest)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "initial git clone failed: %s", out)

	// Append a new commit to the source.
	addCommit(t, src, "fourth.yaml", "v: 4\n", "third commit")

	// Force the gateway to rebuild on the next Get so the new commit is
	// materialised into the anonymized bare repo.
	upstream := "file://" + src
	require.NoError(t, h.cache.Invalidate(upstream),
		"cache invalidation must succeed before second fetch")

	cmd = exec.Command("git", "fetch", "-q", "origin")
	cmd.Dir = cloneDest
	cmd.Env = gitEnv()
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "git fetch failed: %s", out)

	// Verify the clone sees 3 commits via git rev-list --count.
	cmd = exec.Command("git", "rev-list", "--count", "origin/HEAD")
	cmd.Dir = cloneDest
	cmd.Env = gitEnv()
	countOut, err := cmd.CombinedOutput()
	require.NoError(t, err, "git rev-list --count failed: %s", countOut)
	count := strings.TrimSpace(string(countOut))
	assert.Equal(t, "3", count,
		"clone must see 3 commits after incremental fetch (GW-01 / SC-2); got %q", count)
}

// TestGatewayRead_404UnknownRepo exercises D-04's fail-closed routing
// end-to-end. An HTTP request to an unconfigured repo path returns 404
// with the operator-greppable "repository not found" body literal.
func TestGatewayRead_404UnknownRepo(t *testing.T) {
	src := buildTestRepo(t, map[string]string{"hello.txt": "world\n"})
	h := buildTestGateway(t, src, "myrepo", 0)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/unknown-repo/info/refs?service=git-upload-pack")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode,
		"unknown repo must return 404; got body: %s", body)
	assert.Contains(t, string(body), "repository not found",
		"404 body must contain operator-greppable 'repository not found'")
}

// TestGatewayRead_ReceivePackRoutesToPush exercises D-04 + Pitfall 7 end-to-end.
// The Phase 3 403 "push not yet supported" reject is replaced by Plan 04-05
// push dispatch: a receive-pack-via-info/refs GET now routes to servePush.
// With the default gateway (push socket unset, X-Forwarded-User required) the
// request is rejected by the D-14 inline identity-header gate (401), proving the
// push branch is taken — NOT the old 403 and NOT a 404.
func TestGatewayRead_ReceivePackRoutesToPush(t *testing.T) {
	src := buildTestRepo(t, map[string]string{"hello.txt": "world\n"})
	h := buildTestGateway(t, src, "myrepo", 0)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/myrepo/info/refs?service=git-receive-pack")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"receive-pack now routes to servePush; default gateway rejects via D-14 401; got body: %s", body)
	assert.Contains(t, string(body), "missing client identity header",
		"401 body must be the D-14 identity-header reject (push branch reached)")
	assert.NotContains(t, string(body), "push not yet supported",
		"the Phase 3 403 literal must be gone")
}

// TestGatewayRead_ProtocolV1Forced exercises GW-05 + SC-3 end-to-end.
// A request carrying Git-Protocol: version=2 must reach the cgi.Handler
// with NO GIT_PROTOCOL or HTTP_GIT_PROTOCOL entry in Env —
// forceProtocolV1 (middleware.go) is the sole enforcement point and is
// invoked outermost in the chain assembled by gateway.New.
func TestGatewayRead_ProtocolV1Forced(t *testing.T) {
	src := buildTestRepo(t, map[string]string{"hello.txt": "world\n"})
	h := buildTestGateway(t, src, "myrepo", 0)

	// Install the spy via the test-only export bridge in
	// seam_export_test.go (package gateway). Forward to the real
	// handler so subprocess wiring still proceeds — we want both
	// observation AND a successful CGI dispatch.
	orig := gateway.ServeCGIHandlerForTesting()
	t.Cleanup(func() { gateway.SetServeCGIHandlerForTesting(orig) })

	var captured atomicCGIHandler
	gateway.SetServeCGIHandlerForTesting(func(hh *cgi.Handler, w http.ResponseWriter, r *http.Request) {
		captured.Store(hh)
		orig(hh, w, r)
	})

	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodGet,
		srv.URL+"/myrepo/info/refs?service=git-upload-pack", nil)
	require.NoError(t, err)
	req.Header.Set("Git-Protocol", "version=2")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	got := captured.Load()
	require.NotNil(t, got, "cgi.Handler must have been captured by the spy")

	for _, kv := range got.Env {
		assert.False(t,
			strings.HasPrefix(kv, "GIT_PROTOCOL=") ||
				strings.HasPrefix(kv, "HTTP_GIT_PROTOCOL="),
			"cgi env must not carry GIT_PROTOCOL or HTTP_GIT_PROTOCOL even when Git-Protocol: version=2 was sent (GW-05 / SC-3); offending entry: %s", kv)
	}
}

// TestGatewayRead_CGIEnvComplete exercises SC-4 end-to-end. The Env
// passed to the cgi.Handler must contain EXACTLY:
//   - one entry starting with GIT_PROJECT_ROOT=
//   - one entry equal to GIT_HTTP_EXPORT_ALL=1
//   - one entry starting with PATH_INFO=/bare.git/
//
// and ZERO entries starting with GIT_PROTOCOL= or HTTP_GIT_PROTOCOL=.
func TestGatewayRead_CGIEnvComplete(t *testing.T) {
	src := buildTestRepo(t, map[string]string{"hello.txt": "world\n"})
	h := buildTestGateway(t, src, "myrepo", 0)

	orig := gateway.ServeCGIHandlerForTesting()
	t.Cleanup(func() { gateway.SetServeCGIHandlerForTesting(orig) })

	var captured atomicCGIHandler
	gateway.SetServeCGIHandlerForTesting(func(hh *cgi.Handler, w http.ResponseWriter, r *http.Request) {
		captured.Store(hh)
		orig(hh, w, r)
	})

	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/myrepo/info/refs?service=git-upload-pack")
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	got := captured.Load()
	require.NotNil(t, got, "cgi.Handler must have been captured")

	var (
		projectRootCount  int
		exportAllCount    int
		pathInfoCount     int
		gitProtocolCount  int
		httpGitProtoCount int
	)
	for _, kv := range got.Env {
		switch {
		case strings.HasPrefix(kv, "GIT_PROJECT_ROOT="):
			projectRootCount++
		case kv == "GIT_HTTP_EXPORT_ALL=1":
			exportAllCount++
		case strings.HasPrefix(kv, "PATH_INFO=/bare.git/"):
			pathInfoCount++
		case strings.HasPrefix(kv, "GIT_PROTOCOL="):
			gitProtocolCount++
		case strings.HasPrefix(kv, "HTTP_GIT_PROTOCOL="):
			httpGitProtoCount++
		}
	}

	assert.Equal(t, 1, projectRootCount,
		"exactly one GIT_PROJECT_ROOT=* entry (SC-4); env: %v", got.Env)
	assert.Equal(t, 1, exportAllCount,
		"exactly one GIT_HTTP_EXPORT_ALL=1 entry (SC-4); env: %v", got.Env)
	assert.Equal(t, 1, pathInfoCount,
		"exactly one PATH_INFO=/bare.git/* entry (SC-4); env: %v", got.Env)
	assert.Equal(t, 0, gitProtocolCount,
		"zero GIT_PROTOCOL= entries (D-02 / GW-05); env: %v", got.Env)
	assert.Equal(t, 0, httpGitProtoCount,
		"zero HTTP_GIT_PROTOCOL= entries (D-02 / GW-05); env: %v", got.Env)
}

// TestGatewayRead_CacheFastPath exercises GW-04 + D-07 end-to-end. With
// a non-zero TTL, two clones in quick succession must trigger EXACTLY
// ONE pipeline.Runner.Run invocation — the second clone hits the cache
// fast path (matching fingerprint + within TTL).
func TestGatewayRead_CacheFastPath(t *testing.T) {
	src := buildTestRepo(t, map[string]string{
		"config.yaml": "endpoint: alpha.beta.gamma.internal\n",
	})

	h := buildTestGateway(t, src, "myrepo", 30*time.Second)
	srv := httptest.NewServer(h.handler)
	t.Cleanup(srv.Close)

	clone1 := t.TempDir()
	cmd := exec.Command("git", "clone", "-q", srv.URL+"/myrepo", clone1)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "first clone failed: %s", out)

	callsAfterFirst := h.runner.Calls()
	require.Equal(t, int64(1), callsAfterFirst,
		"first clone must invoke pipeline.Runner.Run exactly once; got %d", callsAfterFirst)

	clone2 := t.TempDir()
	cmd = exec.Command("git", "clone", "-q", srv.URL+"/myrepo", clone2)
	cmd.Env = gitEnv()
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "second clone failed: %s", out)

	callsAfterSecond := h.runner.Calls()
	assert.Equal(t, int64(1), callsAfterSecond,
		"second clone within TTL must NOT invoke Runner.Run (cache fast path, GW-04); got %d", callsAfterSecond)
}
