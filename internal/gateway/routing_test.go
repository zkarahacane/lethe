package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/config"
)

// -------- parseGitPath ----------------------------------------------------
//
// Behaviours 1–9 from PLAN.md Task 1. The table covers the D-04 edge cases
// the routing layer is contractually responsible for. Receive-pack parsing
// succeeds here; the 403 dispatch is the routing layer's concern (covered
// by TestRouteRequest_*).
func TestParseGitPath(t *testing.T) {
	cases := []struct {
		name     string
		urlPath  string
		wantCand string
		wantSuf  string
		wantOK   bool
	}{
		{"info/refs no dot-git", "/myrepo/info/refs", "myrepo", "/info/refs", true},
		{"info/refs with dot-git", "/myrepo.git/info/refs", "myrepo", "/info/refs", true},
		{"upload-pack", "/myrepo/git-upload-pack", "myrepo", "/git-upload-pack", true},
		{"receive-pack (parses ok; 403 dispatch is routing concern)", "/myrepo/git-receive-pack", "myrepo", "/git-receive-pack", true},
		{"multi-level path", "/org/team/repo/info/refs", "org/team/repo", "/info/refs", true},
		{"unknown smart-http suffix", "/myrepo/unknown", "", "", false},
		{"empty path", "/", "", "", false},
		{"double-slash before suffix rejected", "/myrepo//info/refs", "", "", false}, // leaves "myrepo/" which is rejected
		{"trailing slash on bare path", "/myrepo/", "", "", false},
		{"case-preserving (case-sensitive check is downstream)", "/MyRepo/info/refs", "MyRepo", "/info/refs", true},
		{"bare suffix only", "/info/refs", "", "", false},
		{"bare suffix with .git eaten", "/.git/info/refs", "", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cand, suf, ok := parseGitPath(tc.urlPath)
			assert.Equal(t, tc.wantOK, ok, "ok mismatch for %q", tc.urlPath)
			assert.Equal(t, tc.wantCand, cand, "candidate mismatch for %q", tc.urlPath)
			assert.Equal(t, tc.wantSuf, suf, "suffix mismatch for %q", tc.urlPath)
		})
	}
}

// TestParseGitPath_DotGitTolerance double-checks the .git stripping rule
// is the inverse of itself: with-suffix and without-suffix yield the same
// candidate string, which is the contract D-04 promises for the map lookup.
func TestParseGitPath_DotGitTolerance(t *testing.T) {
	bare, _, ok1 := parseGitPath("/payments/api/info/refs")
	require.True(t, ok1)
	dotgit, _, ok2 := parseGitPath("/payments/api.git/info/refs")
	require.True(t, ok2)
	assert.Equal(t, bare, dotgit, "with/without .git must resolve to the same candidate")
}

// -------- buildRepoMap ----------------------------------------------------

func TestBuildRepoMap(t *testing.T) {
	cfg := &config.Config{
		Repos: config.ReposConfig{
			Repos: []config.RepoEntry{
				{Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
				{Path: "org/team/repo", Upstream: "https://example.com/org/team/repo.git"},
			},
		},
	}
	m := buildRepoMap(cfg)
	require.Len(t, m, 2)
	assert.Equal(t, "https://example.com/myrepo.git", m["myrepo"].Upstream)
	assert.Equal(t, "https://example.com/org/team/repo.git", m["org/team/repo"].Upstream)
	_, found := m["nope"]
	assert.False(t, found, "lookup must be exact match")
}

// -------- routeRequest dispatch -------------------------------------------
//
// These tests pin the four dispatch outcomes: 404 (no suffix), 404 (suffix
// matched but repo unknown), 403 (receive-pack — both URL shapes), and 200
// (dispatch reaches the CGI seam exactly once).
//
// Each constructs a minimal *ReadHandler — only repoMap is populated. The
// dispatchCGI field is a spy or a nil (defaulting to the package's stub
// serveCGI, which writes 501 and would fail any test expecting it NOT to
// be reached).

// newRoutingHandler returns a *ReadHandler whose dispatchCGI is a spy.
// The returned counter records how many times the CGI dispatch was
// invoked. The spy writes 200 OK so the test can also assert that
// routeRequest does not error after dispatch.
func newRoutingHandler(t *testing.T, repos map[string]config.RepoEntry) (*ReadHandler, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	h := &ReadHandler{
		repoMap: repos,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		},
	}
	return h, &calls
}

// newRoutingHandler_FailIfDispatched is the variant that fails the test if
// dispatchCGI is reached at all. Used for the 404/403 cases where the
// dispatch MUST be short-circuited.
func newRoutingHandler_FailIfDispatched(t *testing.T, repos map[string]config.RepoEntry) *ReadHandler {
	t.Helper()
	return &ReadHandler{
		repoMap: repos,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatalf("dispatchCGI must NOT be reached for this request (path=%s)", r.URL.Path)
		},
	}
}

func TestRouteRequest_404UnknownRepo(t *testing.T) {
	h := newRoutingHandler_FailIfDispatched(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	req := httptest.NewRequest(http.MethodGet, "/unknown/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "repository not found")
}

func TestRouteRequest_404UnknownSuffix(t *testing.T) {
	h := newRoutingHandler_FailIfDispatched(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	req := httptest.NewRequest(http.MethodGet, "/foo/bar", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "repository not found")
}

// -------- Plan 04-05: push dispatch ---------------------------------------
//
// The Phase 3 403 receive-pack reject is replaced by push dispatch. These
// tests pin the new behaviour via the dispatchPush per-instance seam (same
// pattern as dispatchCGI): known repo → servePush; unknown repo → 404; both
// URL shapes route to push; the read path is unaffected.

// newPushRoutingHandler returns a *ReadHandler whose dispatchPush is a spy
// (recording the captured entry + smartSuffix) and whose dispatchCGI fails the
// test if reached — proving the request took the push branch, not the read one.
func newPushRoutingHandler(t *testing.T, repos map[string]config.RepoEntry) (*ReadHandler, *atomic.Int32, *string, *string) {
	t.Helper()
	var calls atomic.Int32
	var gotPath, gotSuffix string
	h := &ReadHandler{
		repoMap: repos,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatalf("dispatchCGI must NOT be reached for a push request (path=%s)", r.URL.Path)
		},
		dispatchPush: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			calls.Add(1)
			gotPath = entry.Path
			gotSuffix = smartSuffix
			w.WriteHeader(http.StatusOK)
		},
	}
	return h, &calls, &gotPath, &gotSuffix
}

func TestRouting_PushDispatch_KnownRepoCallsServePush(t *testing.T) {
	h, calls, gotPath, gotSuffix := newPushRoutingHandler(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	req := httptest.NewRequest(http.MethodPost, "/myrepo/git-receive-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int32(1), calls.Load(), "dispatchPush must be invoked exactly once")
	assert.Equal(t, "myrepo", *gotPath)
	assert.Equal(t, "/git-receive-pack", *gotSuffix)
}

func TestRouting_PushDispatch_UnknownRepoReturns404(t *testing.T) {
	h, _, _, _ := newPushRoutingHandler(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	// Override dispatchPush to fail if reached — unknown repo must 404 first.
	h.dispatchPush = func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
		t.Fatalf("dispatchPush must NOT be reached for an unknown repo")
	}
	req := httptest.NewRequest(http.MethodPost, "/unknown-repo/git-receive-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "repository not found\n", rec.Body.String())
}

func TestRouting_PushDispatch_InfoRefsService(t *testing.T) {
	h, calls, _, gotSuffix := newPushRoutingHandler(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs?service=git-receive-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int32(1), calls.Load(), "info/refs?service=git-receive-pack must route to push")
	assert.Equal(t, "/info/refs", *gotSuffix)
}

// TestRouting_ReadPath_StillWorks_AfterPushAdded proves the read path is
// unaffected: an upload-pack info/refs request reaches dispatchCGI, NOT
// dispatchPush.
func TestRouting_ReadPath_StillWorks_AfterPushAdded(t *testing.T) {
	var cgiCalls atomic.Int32
	h := &ReadHandler{
		repoMap: map[string]config.RepoEntry{
			"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
		},
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			cgiCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		},
		dispatchPush: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			t.Fatalf("dispatchPush must NOT be reached for an upload-pack read request")
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int32(1), cgiCalls.Load(), "read path must still reach dispatchCGI (no Phase 3 regression)")
}

func TestRouteRequest_RoutesToCGI(t *testing.T) {
	h, calls := newRoutingHandler(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	req := httptest.NewRequest(http.MethodGet, "/myrepo/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int32(1), calls.Load(), "dispatchCGI must be invoked exactly once")
}

func TestRouteRequest_RoutesToCGI_DotGitURL(t *testing.T) {
	h, calls := newRoutingHandler(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	// Client uses /<repo>.git/info/refs; .git tolerance routes to the
	// same RepoEntry as /<repo>/info/refs.
	req := httptest.NewRequest(http.MethodGet, "/myrepo.git/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int32(1), calls.Load())
}

func TestRouteRequest_CaseSensitiveLookup(t *testing.T) {
	h := newRoutingHandler_FailIfDispatched(t, map[string]config.RepoEntry{
		"myrepo": {Path: "myrepo", Upstream: "https://example.com/myrepo.git"},
	})
	// /MyRepo/... must NOT match /myrepo because lookup is case-sensitive.
	req := httptest.NewRequest(http.MethodGet, "/MyRepo/info/refs?service=git-upload-pack", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// Sanity: the 404 body literal lives in routing.go itself (not in some
// derived constant), so a grep for it across the package source matches
// the production file. Acceptance criterion from PLAN.md.
func TestRouteRequest_404BodyLiteral(t *testing.T) {
	h := newRoutingHandler_FailIfDispatched(t, map[string]config.RepoEntry{})
	req := httptest.NewRequest(http.MethodGet, "/anything/info/refs", nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.True(t, strings.Contains(rec.Body.String(), "repository not found"),
		"404 body must contain the operator-greppable string 'repository not found'")
}
