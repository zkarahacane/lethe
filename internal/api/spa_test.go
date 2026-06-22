package api

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// indexHTML is the synthetic SPA shell the tests serve through a fake dist FS,
// so the SPA-serving behaviour is exercised without a real Vite build.
const indexHTML = "<!doctype html><html><head><title>Lethe</title></head><body><div id=app></div></body></html>"

// appJS is a synthetic hashed Vite asset under assets/.
const appJS = "export const x = 1;\n"

// fakeDistFS is an in-memory dist/ tree: index.html at the root plus one hashed
// JS asset under assets/. It is the test seam standing in for the embedded
// console.ConsoleFS sub-FS (which is empty on a clean checkout).
func fakeDistFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":           {Data: []byte(indexHTML)},
		"assets/app-abc123.js": {Data: []byte(appJS)},
		"favicon-present.ico":  {Data: []byte("icon")},
	}
}

// newSPATestEnv wires a server whose SPA shell is served from a synthetic dist
// FS while the /api/v1 routes keep the real auth-wrapped behaviour. It mirrors
// newTestEnv but injects the SPA file system through the unexported newServer
// seam so no real frontend build is required.
func newSPATestEnv(t *testing.T) *testEnv {
	t.Helper()
	env := &testEnv{
		tenants: newFakeTenants(),
		users:   newFakeUsers(),
		tokens:  newFakeTokens(),
		repos:   newFakeRepos(),
		grants:  newFakeGrants(),
		logBuf:  &bytes.Buffer{},
	}

	ctx := context.Background()
	ta, err := env.tenants.Create(ctx, tenancy.Tenant{Slug: "acme", Name: "Acme"})
	require.NoError(t, err)
	env.tenantA = ta
	adminA, err := env.users.Create(ctx, tenancy.User{TenantID: ta.ID, Email: "admin@acme", Role: "admin"})
	require.NoError(t, err)
	env.adminA = adminA
	env.adminTok = env.mintAuthToken(t, adminA.ID)

	resolver := &fakeResolver{tokens: env.tokens, users: env.users, tenants: env.tenants}
	deps := Deps{
		Tenants:  env.tenants,
		Users:    env.users,
		Tokens:   env.tokens,
		Repos:    env.repos,
		Grants:   env.grants,
		Resolver: resolver,
		Logger:   log.New(env.logBuf, "", 0),
	}
	env.handler = newServer(deps, fakeDistFS())
	return env
}

// getRaw issues an unauthenticated GET (no Authorization header) and returns the
// recorder, for exercising the un-wrapped SPA shell.
func getRaw(t *testing.T, h http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSPAShellServesIndex(t *testing.T) {
	env := newSPATestEnv(t)

	rec := getRaw(t, env.handler, http.MethodGet, "/")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, indexHTML, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/html")
	assert.Contains(t, rec.Header().Get("Cache-Control"), "no-cache")
}

func TestSPADeepLinkFallback(t *testing.T) {
	env := newSPATestEnv(t)

	t.Run("deep link to a client route serves index 200", func(t *testing.T) {
		rec := getRaw(t, env.handler, http.MethodGet, "/repos/123")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, indexHTML, rec.Body.String())
		assert.Contains(t, rec.Header().Get("Cache-Control"), "no-cache")
	})

	t.Run("refresh on /sign-in serves index 200", func(t *testing.T) {
		rec := getRaw(t, env.handler, http.MethodGet, "/sign-in")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, indexHTML, rec.Body.String())
	})
}

// TestSPADeepLinkDottedSegments is the WR-01 regression: a client route whose
// last segment contains a dot (emails, org/repo slugs, version-like ids) must
// still fall back to index.html with HTTP 200. The previous extension heuristic
// (path.Ext(name) != "") mis-classified these as missing static assets and 404'd
// them, breaking the WEB-02 / SC-1 deep-link + refresh contract that Phases 15-18
// route on.
func TestSPADeepLinkDottedSegments(t *testing.T) {
	env := newSPATestEnv(t)

	routes := []string{
		"/orgs/acme.payments",
		"/repos/v1.2.3",
		"/users/john.doe@acme",
	}
	for _, route := range routes {
		t.Run(route, func(t *testing.T) {
			rec := getRaw(t, env.handler, http.MethodGet, route)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, indexHTML, rec.Body.String())
			assert.Contains(t, rec.Header().Get("Content-Type"), "text/html")
			assert.Contains(t, rec.Header().Get("Cache-Control"), "no-cache")
		})
	}
}

// TestSPADottedAssetStillReturns404 guards the other side of the WR-01 fix: an
// absent file UNDER assets/ (a stale, content-addressed bundle reference) must
// still surface a real 404 rather than being masked by the index.html fallback.
func TestSPADottedAssetStillReturns404(t *testing.T) {
	env := newSPATestEnv(t)

	rec := getRaw(t, env.handler, http.MethodGet, "/assets/does-not-exist.js")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.NotEqual(t, indexHTML, rec.Body.String())
}

func TestSPAAssetServedWithMIMEAndCache(t *testing.T) {
	env := newSPATestEnv(t)

	rec := getRaw(t, env.handler, http.MethodGet, "/assets/app-abc123.js")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, appJS, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "javascript")
	assert.NotContains(t, rec.Header().Get("Content-Type"), "text/html")
	assert.Contains(t, rec.Header().Get("Cache-Control"), "max-age=31536000")
	assert.Contains(t, rec.Header().Get("Cache-Control"), "immutable")
}

func TestSPAMissingAssetReturns404(t *testing.T) {
	env := newSPATestEnv(t)

	// A genuinely-absent file under a hashed asset path must NOT be masked by the
	// index.html fallback — a real 404 is preserved so a stale bundle reference
	// surfaces as an error, not a silent HTML page.
	rec := getRaw(t, env.handler, http.MethodGet, "/assets/missing-deadbeef.js")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.NotEqual(t, indexHTML, rec.Body.String())
}

func TestSPAFaviconAbsentFallsBackToIndex(t *testing.T) {
	env := newSPATestEnv(t)

	// /favicon.ico is genuinely absent from the fake dist (only favicon-present
	// exists). Per the WR-01 contract, a real 404 is reserved for absent paths
	// UNDER assets/ (content-addressed bundle references); every other absent
	// root-level path — including /favicon.ico — is treated as a client route and
	// falls back to the SPA shell with 200. A missing favicon is a benign 200 HTML
	// page, not a hard error; only stale assets/ references must surface as 404.
	rec := getRaw(t, env.handler, http.MethodGet, "/favicon.ico")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, indexHTML, rec.Body.String())
}

func TestSPADoesNotShadowAPI(t *testing.T) {
	env := newSPATestEnv(t)

	t.Run("unauthenticated /api/v1/me is 401, not index.html", func(t *testing.T) {
		rec := getRaw(t, env.handler, http.MethodGet, "/api/v1/me")
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.NotEqual(t, indexHTML, rec.Body.String())
	})

	t.Run("unauthenticated /api/v1/users is 401, not index.html", func(t *testing.T) {
		rec := getRaw(t, env.handler, http.MethodGet, "/api/v1/users")
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.NotEqual(t, indexHTML, rec.Body.String())
	})

	t.Run("authenticated /api/v1/users still works through the outer mux", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		req.Header.Set("Authorization", "Bearer "+env.adminTok)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

func TestSPAOnlyGetHeadFallBack(t *testing.T) {
	env := newSPATestEnv(t)

	// A POST to a non-/api path must not be treated as an index.html fallback.
	rec := getRaw(t, env.handler, http.MethodPost, "/repos/123")
	assert.NotEqual(t, http.StatusOK, rec.Code)
	assert.NotEqual(t, indexHTML, rec.Body.String())
}

func TestSPAHeadFallback(t *testing.T) {
	env := newSPATestEnv(t)

	rec := getRaw(t, env.handler, http.MethodHead, "/repos/123")
	assert.Equal(t, http.StatusOK, rec.Code)
}
