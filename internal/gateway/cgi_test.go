package gateway

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
)

// -------- test helpers ----------------------------------------------------

// stubCacheRunner mirrors the cache_test.go stubRunner pattern. It is the
// minimum surface needed to drive cache.Cache.Get: the slow path calls
// Run(ctx, repoDir, upstream) and the success/error of that call
// determines whether Get returns the bare.git path or an error.
//
// On success (err == nil), Run creates the repoDir to look like a real
// build — bare.git is just a directory for unit-test purposes; no git
// objects need to exist because the CGI dispatch is replaced with a spy
// before any subprocess is spawned.
type stubCacheRunner struct {
	mu        sync.Mutex
	calls     int32
	err       error
	preRunCtx func(ctx context.Context) // optional: inspect the ctx before checking err
}

func (s *stubCacheRunner) Run(ctx context.Context, repoDir, upstream string) error {
	atomic.AddInt32(&s.calls, 1)
	if s.preRunCtx != nil {
		s.preRunCtx(ctx)
	}
	if s.err != nil {
		return s.err
	}
	// Materialise the bare.git path so callers of cache.RepoDir get a
	// stat-able directory. cache.Get itself does not stat the path on
	// the happy path, but tests asserting filepath.Dir() invariants
	// benefit from a concrete on-disk presence.
	return nilOrMkdir(repoDir)
}

func nilOrMkdir(dir string) error {
	// Inline to keep the test file self-contained; no helper package.
	return mkdirAll(dir)
}

// newCacheForTest builds a real cache.Cache rooted in a fresh t.TempDir
// with TTL=0 (every Get goes the slow path → runner is invoked).
func newCacheForTest(t *testing.T, runner cache.Runner) *cache.Cache {
	t.Helper()
	c, err := cache.New(t.TempDir(), 0, runner, "test-fp")
	require.NoError(t, err)
	return c
}

// newCGIHandler constructs a *ReadHandler ready for serveCGI calls.
// The logger is wired to a buffer the caller can inspect for log
// discipline assertions.
func newCGIHandler(t *testing.T, c *cache.Cache, logBuf *bytes.Buffer) *ReadHandler {
	t.Helper()
	return &ReadHandler{
		cache:              c,
		repoMap:            map[string]config.RepoEntry{},
		gitHTTPBackendPath: "/usr/lib/git-core/git-http-backend",
		logger:             log.New(logBuf, "", 0),
	}
}

// withSpySeam swaps the package-level serveCGIHandler for the duration
// of the test and restores it on cleanup. The spy captures the
// *cgi.Handler argument and a call counter.
type cgiSpy struct {
	mu       sync.Mutex
	calls    int32
	captured *cgi.Handler
}

func (s *cgiSpy) handler() func(*cgi.Handler, http.ResponseWriter, *http.Request) {
	return func(h *cgi.Handler, w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		atomic.AddInt32(&s.calls, 1)
		s.captured = h
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("spy-ok"))
	}
}

func (s *cgiSpy) callCount() int32 { return atomic.LoadInt32(&s.calls) }

func (s *cgiSpy) capturedHandler() *cgi.Handler {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.captured
}

func withSpySeam(t *testing.T, spy *cgiSpy) {
	t.Helper()
	prev := serveCGIHandler
	serveCGIHandler = spy.handler()
	t.Cleanup(func() { serveCGIHandler = prev })
}

// withFailIfDispatched ensures the cgi dispatch is NOT reached. Used
// for the cache-error path where serveCGIHandler must short-circuit.
func withFailIfDispatched(t *testing.T) {
	t.Helper()
	prev := serveCGIHandler
	serveCGIHandler = func(h *cgi.Handler, w http.ResponseWriter, r *http.Request) {
		t.Fatalf("serveCGIHandler must NOT be reached on the cache-error path")
	}
	t.Cleanup(func() { serveCGIHandler = prev })
}

// -------- env-var construction (behaviours 1, 2, 3) ----------------------

func TestServeCGI_EnvVars_Complete(t *testing.T) {
	c := newCacheForTest(t, &stubCacheRunner{})
	logBuf := &bytes.Buffer{}
	h := newCGIHandler(t, c, logBuf)

	spy := &cgiSpy{}
	withSpySeam(t, spy)

	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.serveCGI(rec, req, entry, upstreamAuth{}, "/info/refs")

	require.Equal(t, int32(1), spy.callCount(), "cgi dispatch must be invoked once")
	captured := spy.capturedHandler()
	require.NotNil(t, captured)

	// The env slice must contain exactly the three Lethe-set entries.
	// We assert presence-by-prefix (PATH_INFO has a dynamic suffix and
	// GIT_PROJECT_ROOT has a TempDir-derived value) and absence of any
	// fourth Lethe-set var.
	assert.Len(t, captured.Env, 3, "exactly 3 Lethe-set env entries (D-01)")

	wantPrefixes := []string{
		"GIT_PROJECT_ROOT=",
		"GIT_HTTP_EXPORT_ALL=1",
		"PATH_INFO=/bare.git/info/refs",
	}
	for _, wp := range wantPrefixes {
		found := false
		for _, e := range captured.Env {
			if strings.HasPrefix(e, wp) || e == wp {
				found = true
				break
			}
		}
		assert.True(t, found, "env must contain entry starting with %q (got %v)", wp, captured.Env)
	}
}

func TestServeCGI_EnvVars_NoGitProtocol(t *testing.T) {
	c := newCacheForTest(t, &stubCacheRunner{})
	logBuf := &bytes.Buffer{}
	h := newCGIHandler(t, c, logBuf)
	spy := &cgiSpy{}
	withSpySeam(t, spy)

	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil)
	rec := httptest.NewRecorder()
	h.serveCGI(rec, req, entry, upstreamAuth{}, "/info/refs")

	captured := spy.capturedHandler()
	require.NotNil(t, captured)

	// D-02 invariant: no GIT_PROTOCOL or HTTP_GIT_PROTOCOL anywhere in
	// the Lethe-set Env slice.
	for _, e := range captured.Env {
		assert.NotContains(t, e, "GIT_PROTOCOL",
			"D-02: cgi.go must not set GIT_PROTOCOL / HTTP_GIT_PROTOCOL (env=%q)", e)
	}
}

func TestServeCGI_PathInfo_DotGit(t *testing.T) {
	// PATH_INFO must concatenate /bare.git with the smart suffix —
	// for /info/refs → /bare.git/info/refs; for /git-upload-pack →
	// /bare.git/git-upload-pack.
	cases := []struct {
		smartSuffix string
		want        string
	}{
		{"/info/refs", "PATH_INFO=/bare.git/info/refs"},
		{"/git-upload-pack", "PATH_INFO=/bare.git/git-upload-pack"},
	}
	for _, tc := range cases {
		t.Run(tc.smartSuffix, func(t *testing.T) {
			c := newCacheForTest(t, &stubCacheRunner{})
			h := newCGIHandler(t, c, &bytes.Buffer{})
			spy := &cgiSpy{}
			withSpySeam(t, spy)

			entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
			req := httptest.NewRequest(http.MethodGet, "/myrepo"+tc.smartSuffix, nil)
			h.serveCGI(httptest.NewRecorder(), req, entry, upstreamAuth{}, tc.smartSuffix)

			captured := spy.capturedHandler()
			require.NotNil(t, captured)
			found := false
			for _, e := range captured.Env {
				if e == tc.want {
					found = true
					break
				}
			}
			assert.True(t, found, "PATH_INFO must equal %q (got Env=%v)", tc.want, captured.Env)
		})
	}
}

func TestServeCGI_GitProjectRoot_IsParent(t *testing.T) {
	// GIT_PROJECT_ROOT must be the PARENT of the bare.git path returned
	// by cache.Get (D-01). Validate by asserting:
	//   GIT_PROJECT_ROOT == filepath.Dir(cache.RepoDir(upstream))
	//                    == cache.MarksDir(upstream)
	c := newCacheForTest(t, &stubCacheRunner{})
	h := newCGIHandler(t, c, &bytes.Buffer{})
	spy := &cgiSpy{}
	withSpySeam(t, spy)

	upstream := "https://example.com/myrepo.git"
	entry := config.RepoEntry{Path: "myrepo", Upstream: upstream}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil)
	h.serveCGI(httptest.NewRecorder(), req, entry, upstreamAuth{}, "/info/refs")

	captured := spy.capturedHandler()
	require.NotNil(t, captured)

	wantRoot := c.MarksDir(upstream)
	wantPair := "GIT_PROJECT_ROOT=" + wantRoot
	found := false
	for _, e := range captured.Env {
		if e == wantPair {
			found = true
			break
		}
	}
	assert.True(t, found, "GIT_PROJECT_ROOT must equal cache.MarksDir(upstream)=%q (Env=%v)", wantRoot, captured.Env)

	// Cross-check Dir field is set to the same parent.
	assert.Equal(t, wantRoot, captured.Dir, "cgi.Handler.Dir must be the bare.git parent")

	// And it must equal filepath.Dir of the actual bare.git path.
	assert.Equal(t, filepath.Dir(c.RepoDir(upstream)), wantRoot)
}

// -------- cgi.Handler.Path (behaviour 4) ----------------------------------

func TestServeCGI_HandlerPath(t *testing.T) {
	c := newCacheForTest(t, &stubCacheRunner{})
	h := newCGIHandler(t, c, &bytes.Buffer{})
	h.gitHTTPBackendPath = "/custom/path/git-http-backend"
	spy := &cgiSpy{}
	withSpySeam(t, spy)

	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil)
	h.serveCGI(httptest.NewRecorder(), req, entry, upstreamAuth{}, "/info/refs")

	captured := spy.capturedHandler()
	require.NotNil(t, captured)
	assert.Equal(t, "/custom/path/git-http-backend", captured.Path,
		"cgi.Handler.Path must equal h.gitHTTPBackendPath")
}

// -------- cgi.Handler.Stderr (behaviour 5) --------------------------------

func TestServeCGI_HandlerStderr_NotNil(t *testing.T) {
	c := newCacheForTest(t, &stubCacheRunner{})
	logBuf := &bytes.Buffer{}
	h := newCGIHandler(t, c, logBuf)
	spy := &cgiSpy{}
	withSpySeam(t, spy)

	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil)
	h.serveCGI(httptest.NewRecorder(), req, entry, upstreamAuth{}, "/info/refs")

	captured := spy.capturedHandler()
	require.NotNil(t, captured)
	assert.NotNil(t, captured.Stderr, "cgi.Handler.Stderr must be a non-nil io.Writer (captures git-http-backend stderr)")

	// Sanity: writing to Stderr eventually surfaces in the access log
	// buffer (it is logger.Writer(), which forwards to the underlying
	// io.Writer with the logger's prefix/flags). This proves the
	// stderr pipe is in fact wired into the access log.
	_, _ = captured.Stderr.Write([]byte("test stderr line\n"))
	assert.Contains(t, logBuf.String(), "test stderr line",
		"git-http-backend stderr writes must flow into the access log")
}

// -------- cache.Get error → 502 (behaviour 6) -----------------------------

func TestServeCGI_CacheError_Returns502(t *testing.T) {
	c := newCacheForTest(t, &stubCacheRunner{err: errors.New("synthetic refresh failure")})
	logBuf := &bytes.Buffer{}
	h := newCGIHandler(t, c, logBuf)
	withFailIfDispatched(t)

	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil)
	rec := httptest.NewRecorder()
	h.serveCGI(rec, req, entry, upstreamAuth{}, "/info/refs")

	assert.Equal(t, http.StatusBadGateway, rec.Code, "cache error must produce HTTP 502")
	assert.Contains(t, rec.Body.String(), "upstream refresh failed")
}

// -------- cache.Get success → CGI dispatched once (behaviour 7) ----------

func TestServeCGI_CacheSuccess_InvokesCGI(t *testing.T) {
	c := newCacheForTest(t, &stubCacheRunner{})
	h := newCGIHandler(t, c, &bytes.Buffer{})
	spy := &cgiSpy{}
	withSpySeam(t, spy)

	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil)
	h.serveCGI(httptest.NewRecorder(), req, entry, upstreamAuth{}, "/info/refs")

	assert.Equal(t, int32(1), spy.callCount(), "cgi dispatch must be invoked exactly once")
}

// -------- shortHash log discipline (behaviour 8) -------------------------

func TestServeCGI_LogUsesShortHash(t *testing.T) {
	upstream := "https://example.com/secret-repo.git"
	c := newCacheForTest(t, &stubCacheRunner{err: errors.New("boom")})
	logBuf := &bytes.Buffer{}
	h := newCGIHandler(t, c, logBuf)
	withFailIfDispatched(t)

	entry := config.RepoEntry{Path: "secret", Upstream: upstream}
	req := httptest.NewRequest(http.MethodGet, "/secret/info/refs", nil)
	rec := httptest.NewRecorder()
	h.serveCGI(rec, req, entry, upstreamAuth{}, "/info/refs")

	require.Equal(t, http.StatusBadGateway, rec.Code)

	logLine := logBuf.String()
	assert.NotContains(t, logLine, upstream,
		"raw upstream URL MUST NOT appear in log output (shortHash discipline)")
	assert.NotContains(t, logLine, "secret-repo",
		"raw upstream path component MUST NOT appear in log output")

	// The shortHash MUST appear instead.
	wantHash := shortHash(upstream)
	assert.Contains(t, logLine, "upstream="+wantHash,
		"log line must include upstream=<shortHash> (got %q)", logLine)
}

// -------- context propagation (behaviour 9) ------------------------------

// TestServeCGI_ContextPropagation drives the cache slow path through a
// stubRunner that records the ctx it received. The recorded ctx must
// be the request's context (so client disconnect cancels the upstream
// refresh).
func TestServeCGI_ContextPropagation(t *testing.T) {
	type key int
	const sentinel key = 0

	var observed context.Context
	runner := &stubCacheRunner{
		preRunCtx: func(ctx context.Context) { observed = ctx },
	}
	c := newCacheForTest(t, runner)
	h := newCGIHandler(t, c, &bytes.Buffer{})
	spy := &cgiSpy{}
	withSpySeam(t, spy)

	// Mark the request context with a sentinel value so we can prove
	// observed === r.Context() (not context.Background()).
	baseCtx := context.WithValue(context.Background(), sentinel, "marker")
	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil).WithContext(baseCtx)
	h.serveCGI(httptest.NewRecorder(), req, entry, upstreamAuth{}, "/info/refs")

	require.NotNil(t, observed, "stubRunner must have observed the ctx")
	assert.Equal(t, "marker", observed.Value(sentinel),
		"cache.Get must receive r.Context() (with sentinel), NOT context.Background()")
}

// TestServeCGI_ContextCancellation_PropagatesToCache verifies that a
// cancelled request context bubbles into the cache layer. The
// stubRunner blocks until the ctx is done, asserts the ctx error
// matches the cancellation, and returns it.
func TestServeCGI_ContextCancellation_PropagatesToCache(t *testing.T) {
	runner := &stubCacheRunner{
		preRunCtx: func(ctx context.Context) {
			// Block until cancellation; the test cancels after the
			// goroutine starts serveCGI.
			select {
			case <-ctx.Done():
				// ok
			case <-time.After(2 * time.Second):
				t.Errorf("ctx was never cancelled within 2s")
			}
		},
		err: context.Canceled,
	}
	c := newCacheForTest(t, runner)
	h := newCGIHandler(t, c, &bytes.Buffer{})
	withFailIfDispatched(t)

	ctx, cancel := context.WithCancel(context.Background())
	entry := config.RepoEntry{Path: "myrepo", Upstream: "https://example.com/myrepo.git"}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs", nil).WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		h.serveCGI(rec, req, entry, upstreamAuth{}, "/info/refs")
		close(done)
	}()
	time.Sleep(50 * time.Millisecond) // give serveCGI time to call cache.Get
	cancel()
	select {
	case <-done:
		// serveCGI returned — should have produced a 502
		assert.Equal(t, http.StatusBadGateway, rec.Code,
			"cancellation through cache must surface as 502")
	case <-time.After(2 * time.Second):
		t.Fatalf("serveCGI did not return within 2s after cancel()")
	}
}

// -------- grep gates (D-02, D-10) ---------------------------------------

// The grep-gate assertions in PLAN.md are tested at build time via
// SUMMARY-generation grep; this test executes them at unit-test time so
// regressions are caught in CI rather than during phase verification.
func TestCGISourceFile_NoGitProtocolHandling(t *testing.T) {
	src := readSource(t, "cgi.go")
	// Allow GIT_PROTOCOL to appear in COMMENTS (we document D-02 there)
	// but never in code. Strip comment-only lines for the assertion.
	codeOnly := stripCommentLines(src)
	assert.NotContains(t, codeOnly, "GIT_PROTOCOL",
		"D-02: GIT_PROTOCOL must not appear in cgi.go code (only comments)")
	assert.NotContains(t, codeOnly, "HTTP_GIT_PROTOCOL",
		"D-02: HTTP_GIT_PROTOCOL must not appear in cgi.go code (only comments)")
}

func TestCGISourceFile_NoCredentialHandling(t *testing.T) {
	for _, fname := range []string{"cgi.go", "gateway.go", "routing.go", "middleware.go"} {
		t.Run(fname, func(t *testing.T) {
			src := readSource(t, fname)
			for _, banned := range []string{
				"NETRC", "GIT_ASKPASS", ".netrc", "git-credentials", "credential.helper",
			} {
				assert.NotContains(t, src, banned,
					"D-10: gateway must contain zero credential code (%q found in %s)", banned, fname)
			}
		})
	}
}
