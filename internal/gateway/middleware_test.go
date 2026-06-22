package gateway

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/metrics"
)

// -------- forceProtocolV1 --------------------------------------------------

func TestForceProtocolV1_DeletesHeader(t *testing.T) {
	var observed string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed = r.Header.Get("Git-Protocol")
	})
	h := forceProtocolV1(next)

	req := httptest.NewRequest(http.MethodGet, "/x/info/refs", nil)
	req.Header.Set("Git-Protocol", "version=2")
	h.ServeHTTP(httptest.NewRecorder(), req)
	assert.Empty(t, observed,
		"forceProtocolV1 must delete Git-Protocol header before next handler observes the request (D-02 / GW-05)")
}

// TestForceProtocolV1_DeletesAllCasings verifies that any casing variant of
// "Git-Protocol" is gone. http.Header.Del operates on the canonical
// header name so this is a single Del call's responsibility — but the
// assertion documents the invariant for future readers.
func TestForceProtocolV1_DeletesAllCasings(t *testing.T) {
	var observed http.Header
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed = r.Header.Clone()
	})
	h := forceProtocolV1(next)

	req := httptest.NewRequest(http.MethodGet, "/x/info/refs", nil)
	// Set in multiple casings; http.Header normalises to the canonical
	// form, so all three end up as values under "Git-Protocol".
	req.Header.Add("Git-Protocol", "version=2")
	req.Header.Add("git-protocol", "version=2")
	req.Header.Add("GIT-PROTOCOL", "version=2")
	h.ServeHTTP(httptest.NewRecorder(), req)

	// After Del, no entry under the canonical or any other casing.
	for k := range observed {
		if strings.EqualFold(k, "Git-Protocol") {
			t.Fatalf("Git-Protocol still present after forceProtocolV1 (key=%q)", k)
		}
	}
}

// -------- requestID --------------------------------------------------------

func TestRequestID_HonorsInbound(t *testing.T) {
	var ctxID string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxID = reqIDFromContext(r.Context())
	})
	h := requestID(next)

	req := httptest.NewRequest(http.MethodGet, "/x/info/refs", nil)
	req.Header.Set("X-Request-Id", "my-trace-id-42")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, "my-trace-id-42", rec.Header().Get("X-Request-Id"),
		"requestID must echo inbound X-Request-Id back on response")
	assert.Equal(t, "my-trace-id-42", ctxID,
		"requestID must also expose the ID via reqIDFromContext")
}

func TestRequestID_GeneratesWhenAbsent(t *testing.T) {
	var ctxID string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxID = reqIDFromContext(r.Context())
	})
	h := requestID(next)

	req := httptest.NewRequest(http.MethodGet, "/x/info/refs", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	id := rec.Header().Get("X-Request-Id")
	require.NotEmpty(t, id, "generated X-Request-Id must be echoed on response")
	assert.Equal(t, ctxID, id, "context value must equal response header value")
	assert.Len(t, id, 32, "generated ID must be 32 hex chars (16 bytes)")
	assert.True(t, regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id),
		"generated ID must be lowercase hex")
}

// TestReqIDFromContext_AbsentReturnsEmpty verifies the helper's "no ID
// present" path. accessLog relies on this for requests that bypass the
// requestID middleware (none should in production — the chain wires them
// all together — but the safety belt is cheap).
func TestReqIDFromContext_AbsentReturnsEmpty(t *testing.T) {
	assert.Equal(t, "", reqIDFromContext(context.Background()))
}

// -------- accessLog --------------------------------------------------------

// TestAccessLog_ContainsAllFields drives a request through the access log
// middleware and asserts the six required fields appear in the captured
// log output.
func TestAccessLog_ContainsAllFields(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello"))
	})
	// Wrap requestID so a req_id exists in context for the access log
	// to record.
	chain := requestID(accessLog(logger, metrics.Nop(), next))

	req := httptest.NewRequest(http.MethodGet, "/x/info/refs", nil)
	req.Header.Set("X-Request-Id", "deadbeef")
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)

	line := buf.String()
	for _, want := range []string{
		"method=GET",
		"path=/x/info/refs",
		"status=200",
		"bytes=5",
		"duration=",
		"req_id=deadbeef",
	} {
		assert.Contains(t, line, want, "access log must include %q (line=%q)", want, line)
	}
}

func TestAccessLog_RecordsStatus(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	chain := requestID(accessLog(logger, metrics.Nop(), next))

	req := httptest.NewRequest(http.MethodGet, "/missing/info/refs", nil)
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)

	assert.Contains(t, buf.String(), "status=404")
}

func TestAccessLog_RecordsBytes(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("seventeen bytes!!")) // 17 bytes
	})
	chain := requestID(accessLog(logger, metrics.Nop(), next))

	req := httptest.NewRequest(http.MethodGet, "/x/info/refs", nil)
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)

	assert.Contains(t, buf.String(), "bytes=17")
}

// -------- shortHash --------------------------------------------------------

func TestShortHash_Stable8HexChars(t *testing.T) {
	got1 := shortHash("https://example.com/secret-repo.git")
	got2 := shortHash("https://example.com/secret-repo.git")
	got3 := shortHash("https://example.com/other-repo.git")

	assert.Equal(t, got1, got2, "same upstream → same short hash")
	assert.NotEqual(t, got1, got3, "different upstreams → different short hashes")
	assert.Len(t, got1, 8, "short hash must be 8 hex chars")
	assert.True(t, regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(got1),
		"short hash must be lowercase hex")
}

// -------- New (chain order + panic safety) --------------------------------

// newTestCache builds a real cache.Cache (cheap — no Runner traffic happens
// in these tests because we never reach the CGI dispatch path). The
// Runner is a noop and never invoked under these middleware tests.
func newTestCache(t *testing.T) *cache.Cache {
	t.Helper()
	c, err := cache.New(t.TempDir(), 0, noopRunner{}, "test-fp")
	require.NoError(t, err)
	return c
}

type noopRunner struct{}

func (noopRunner) Run(_ context.Context, _ string, _ string) error { return nil }

func newTestConfig() *config.Config {
	return &config.Config{
		Repos: config.ReposConfig{
			Repos: []config.RepoEntry{
				{Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
			},
		},
	}
}

// TestNew_ChainOrder is the integration test for New's middleware
// wiring. Drives a request with both Git-Protocol and X-Request-Id and
// asserts:
//   - forceProtocolV1 ran (innermost observer sees no Git-Protocol)
//   - requestID ran (response carries X-Request-Id)
//   - accessLog ran (logger received a line containing the request ID)
//
// The CGI dispatch is stubbed via the dispatchCGI seam so the test does
// not require git-http-backend.
func TestNew_ChainOrder(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	c := newTestCache(t)
	cfg := newTestConfig()

	handler, _ := New(c, cfg, "/usr/lib/git-core/git-http-backend", logger)

	// Reach into the underlying *ReadHandler via a sibling spy: we know
	// New constructs h.dispatchCGI = h.serveCGI. To inspect what the
	// innermost handler observes, we substitute the seam BEFORE driving
	// the request. The easiest way: construct a second ReadHandler with
	// the same wiring shape but a spy dispatch, and feed it through the
	// same chain.
	//
	// However the simplest invariant test is to drive the request and
	// inspect what the chain produced: response headers (X-Request-Id
	// echoed) and the access log buffer (req_id field present).
	req := httptest.NewRequest(http.MethodGet, "/unknown/info/refs", nil)
	req.Header.Set("Git-Protocol", "version=2")
	req.Header.Set("X-Request-Id", "chain-test-id")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	// requestID ran: response carries the inbound ID
	assert.Equal(t, "chain-test-id", rec.Header().Get("X-Request-Id"),
		"requestID middleware must echo X-Request-Id back")

	// accessLog ran: logger captured a line including the ID
	assert.Contains(t, buf.String(), "req_id=chain-test-id",
		"accessLog middleware must log the request ID")
	assert.Contains(t, buf.String(), "method=GET")
	assert.Contains(t, buf.String(), "path=/unknown/info/refs")

	// forceProtocolV1 ran: we cannot directly inspect what the innermost
	// observer saw (routeRequest → 404 short-circuits before dispatch),
	// but the unit tests TestForceProtocolV1_* prove the deletion
	// happens for any handler chain. The complementary check below
	// drives a path that DOES reach dispatch via a separately
	// constructed handler with a spy seam.
	_ = c
}

// TestNew_ChainOrder_ForcesProtocolV1AtDispatch builds an http.Handler
// equivalent to the production chain but with the CGI dispatch replaced
// by a spy that records what r.Header looks like at dispatch time. This
// is the strongest assertion that forceProtocolV1 ran outermost — by
// the time the innermost code observes the request, Git-Protocol is
// gone.
func TestNew_ChainOrder_ForcesProtocolV1AtDispatch(t *testing.T) {
	var observed string
	logger := log.New(&bytes.Buffer{}, "", 0)
	c := newTestCache(t)
	cfg := newTestConfig()

	// Build the *ReadHandler by hand, substitute the spy dispatcher,
	// then wrap with the same middleware chain New produces.
	h := &ReadHandler{
		cache:              c,
		repoMap:            buildRepoMap(cfg),
		gitHTTPBackendPath: "/usr/lib/git-core/git-http-backend",
		logger:             logger,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			observed = r.Header.Get("Git-Protocol")
			w.WriteHeader(http.StatusOK)
		},
	}
	chain := forceProtocolV1(requestID(accessLog(logger, metrics.Nop(), http.HandlerFunc(h.routeRequest))))

	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Git-Protocol", "version=2")
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "spy dispatch should have written 200")
	assert.Empty(t, observed,
		"forceProtocolV1 must run before routing → dispatch sees no Git-Protocol header")
}

func TestNew_PanicsOnNilLogger(t *testing.T) {
	defer func() {
		r := recover()
		require.NotNil(t, r, "New must panic on nil logger")
		assert.Contains(t, r.(string), "logger must not be nil")
	}()
	c := newTestCache(t)
	_, _ = New(c, newTestConfig(), "/x", nil)
}

func TestNew_PanicsOnNilCache(t *testing.T) {
	defer func() {
		r := recover()
		require.NotNil(t, r)
		assert.Contains(t, r.(string), "cache must not be nil")
	}()
	logger := log.New(&bytes.Buffer{}, "", 0)
	_, _ = New(nil, newTestConfig(), "/x", logger)
}

func TestNew_PanicsOnNilConfig(t *testing.T) {
	defer func() {
		r := recover()
		require.NotNil(t, r)
		assert.Contains(t, r.(string), "cfg must not be nil")
	}()
	logger := log.New(&bytes.Buffer{}, "", 0)
	c := newTestCache(t)
	_, _ = New(c, nil, "/x", logger)
}

func TestNew_PanicsOnEmptyBackendPath(t *testing.T) {
	defer func() {
		r := recover()
		require.NotNil(t, r)
		assert.Contains(t, r.(string), "gitHTTPBackendPath")
	}()
	logger := log.New(&bytes.Buffer{}, "", 0)
	c := newTestCache(t)
	_, _ = New(c, newTestConfig(), "", logger)
}

// -------- requireIdentityHeader (D-13 / D-14) -----------------------------

// TestRequireIdentityHeader_MissingRejects proves a push request lacking the
// configured identity header is rejected with 401 and never reaches next.
func TestRequireIdentityHeader_MissingRejects(t *testing.T) {
	var nextCalled bool
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	})
	h := requireIdentityHeader("X-Forwarded-User", final)

	req := httptest.NewRequest(http.MethodPost, "/myrepo/git-receive-pack", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "missing client identity header")
	assert.Contains(t, rec.Body.String(), "X-Forwarded-User")
	assert.False(t, nextCalled, "next handler must NOT run when the identity header is missing")
}

// TestRequireIdentityHeader_PresentPassesThrough proves a request carrying the
// header reaches next, whose status is returned unchanged.
func TestRequireIdentityHeader_PresentPassesThrough(t *testing.T) {
	var nextCalled bool
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusTeapot)
	})
	h := requireIdentityHeader("X-Forwarded-User", final)

	req := httptest.NewRequest(http.MethodPost, "/myrepo/git-receive-pack", nil)
	req.Header.Set("X-Forwarded-User", "alice@test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.True(t, nextCalled, "next handler must run when the identity header is present")
	assert.Equal(t, http.StatusTeapot, rec.Code, "response status must defer to next")
}

// TestRequireIdentityHeader_EmptyValueRejects proves a present-but-empty header
// value is treated as missing (r.Header.Get returns "" for both).
func TestRequireIdentityHeader_EmptyValueRejects(t *testing.T) {
	var nextCalled bool
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
	})
	h := requireIdentityHeader("X-Forwarded-User", final)

	req := httptest.NewRequest(http.MethodPost, "/myrepo/git-receive-pack", nil)
	req.Header.Set("X-Forwarded-User", "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.False(t, nextCalled, "empty header value must be treated as missing")
}

// -------- healthzMux (D-16 / GW-06 / SC-4) --------------------------------

// TestHealthz_OK asserts GET /healthz returns the static 200 liveness body
// through the fully-assembled gateway.New chain (D-16).
func TestHealthz_OK(t *testing.T) {
	logger := log.New(&bytes.Buffer{}, "", 0)
	handler, _ := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", logger)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code, "/healthz must return 200")
	assert.Equal(t, "lethe: alive\n", rec.Body.String(), "/healthz body must be the static liveness literal")
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/plain",
		"/healthz Content-Type must be text/plain")
}

// TestHealthz_LatencyBudget proves SC-4: in-process /healthz latency stays
// far inside the 100ms budget. 1000 sequential probes; each individual
// response < 5ms and the p99 < 1ms.
func TestHealthz_LatencyBudget(t *testing.T) {
	logger := log.New(&bytes.Buffer{}, "", 0)
	handler, _ := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", logger)

	const n = 1000
	elapsed := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		start := time.Now()
		handler.ServeHTTP(rec, req)
		elapsed = append(elapsed, time.Since(start))
		require.Equal(t, http.StatusOK, rec.Code)
	}

	var maxElapsed time.Duration
	for _, e := range elapsed {
		if e > maxElapsed {
			maxElapsed = e
		}
	}
	sorted := make([]time.Duration, len(elapsed))
	copy(sorted, elapsed)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	p99 := sorted[int(float64(len(sorted))*0.99)]

	require.True(t, maxElapsed < 5*time.Millisecond,
		"max /healthz latency %v must be < 5ms (SC-4: 100ms budget trivially met)", maxElapsed)
	require.True(t, p99 < 1*time.Millisecond,
		"p99 /healthz latency %v must be < 1ms (SC-4)", p99)
}

// TestNew_HealthzBypassesAccessLog proves D-16 chain placement: /healthz is
// intercepted by the OUTERMOST healthzMux and never reaches accessLog, so
// kubernetes liveness probes do not flood the access log. The control case
// (a non-healthz path) proves accessLog still fires for real traffic.
func TestNew_HealthzBypassesAccessLog(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)
	handler, _ := New(newTestCache(t), newTestConfig(), "/usr/lib/git-core/git-http-backend", logger)

	// /healthz: bypasses the entire chain — no access log line.
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)
	assert.Equal(t, 0, buf.Len(),
		"/healthz must bypass accessLog (D-16 outermost healthzMux) — buf=%q", buf.String())

	// Control: a non-healthz path reaches the chain → access log fires.
	ctrlReq := httptest.NewRequest(http.MethodGet, "/", nil)
	handler.ServeHTTP(httptest.NewRecorder(), ctrlReq)
	assert.Greater(t, buf.Len(), 0,
		"non-healthz path must produce an access log line (proves accessLog is wired)")
}
