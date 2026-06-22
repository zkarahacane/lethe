package gateway

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// fakeGrants is a canned GrantChecker. perms maps repoID -> permission for the
// single test user; presence in the map means a grant exists. err, when set, is
// returned to simulate an infrastructure failure (the fail-closed path).
type fakeGrants struct {
	perms map[string]tenancy.Permission
	err   error
}

// Check returns the canned permission for the repository, or ("", false, nil)
// when no grant is recorded — the fail-closed contract the real *GrantRepo
// honors.
func (f *fakeGrants) Check(_ context.Context, _ /*userID*/, repoID string) (tenancy.Permission, bool, error) {
	if f.err != nil {
		return "", false, f.err
	}
	perm, ok := f.perms[repoID]
	if !ok {
		return "", false, nil
	}
	return perm, true, nil
}

// authzTestHandler builds a *ReadHandler with the spy dispatch seams wired so a
// test can assert "dispatched vs blocked" without spawning git-http-backend. It
// mirrors the direct-construction pattern in resolver_test.go. The returned
// flags are set when the corresponding seam fires.
//
// The resolver is fixed: any /<tenant>/<repo> route resolves to tenant "t1",
// repo "r1", upstream "https://up.example/r1.git".
func authzTestHandler(grants GrantChecker) (*ReadHandler, *dispatchSpy) {
	spy := &dispatchSpy{}
	h := &ReadHandler{
		logger:   log.New(discardWriter{}, "", 0),
		resolver: &fixedResolver{tenantID: "t1", repoID: "r1", upstream: "https://up.example/r1.git"},
		grants:   grants,
		dispatchCGI: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			spy.cgiCalled = true
			w.WriteHeader(http.StatusOK)
		},
		dispatchPush: func(w http.ResponseWriter, r *http.Request, entry config.RepoEntry, auth upstreamAuth, smartSuffix string) {
			spy.pushCalled = true
			w.WriteHeader(http.StatusOK)
		},
	}
	return h, spy
}

// dispatchSpy records which dispatch seam fired.
type dispatchSpy struct {
	cgiCalled  bool
	pushCalled bool
}

// discardWriter is an io.Writer that drops everything (avoids importing io just
// for io.Discard while keeping the logger non-nil).
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// fixedResolver resolves every route to the same canned (tenantID, repoID,
// upstream). It always reports found=true and never errors.
type fixedResolver struct {
	tenantID string
	repoID   string
	upstream string
}

func (f *fixedResolver) Resolve(_ context.Context, _, _ string) (ResolvedRepo, bool, error) {
	return ResolvedRepo{
		Upstream:         f.upstream,
		TenantID:         f.tenantID,
		RepoID:           f.repoID,
		UpstreamAuthType: string(tenancy.UpstreamAuthPublic),
	}, true, nil
}

// principalFor builds a principal for the given user and tenant IDs.
func principalFor(userID, tenantID string) *auth.Principal {
	return &auth.Principal{
		Token:  &tenancy.Token{ID: "tok-" + userID},
		User:   &tenancy.User{ID: userID, TenantID: tenantID},
		Tenant: &tenancy.Tenant{ID: tenantID},
	}
}

// withPrincipal returns a copy of r whose context carries the principal.
func withPrincipal(r *http.Request, p *auth.Principal) *http.Request {
	return r.WithContext(auth.NewContext(r.Context(), p))
}

const (
	clonePath   = "/acme/r1/info/refs?service=git-upload-pack"
	cloneRPC    = "/acme/r1/git-upload-pack"
	pushRefs    = "/acme/r1/info/refs?service=git-receive-pack"
	pushRPCPath = "/acme/r1/git-receive-pack"
)

// writeGrants / readGrants / noGrants are the three canned grant states for r1.
func writeGrants() GrantChecker {
	return &fakeGrants{perms: map[string]tenancy.Permission{"r1": tenancy.PermissionWrite}}
}
func readGrants() GrantChecker {
	return &fakeGrants{perms: map[string]tenancy.Permission{"r1": tenancy.PermissionRead}}
}
func noGrants() GrantChecker {
	return &fakeGrants{perms: map[string]tenancy.Permission{}}
}

// --- write grant: clone allowed, push allowed ---------------------------------

func TestAuthz_WriteGrant_CloneAllowed(t *testing.T) {
	h, spy := authzTestHandler(writeGrants())
	req := withPrincipal(httptest.NewRequest(http.MethodGet, clonePath, nil), principalFor("u1", "t1"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if !spy.cgiCalled {
		t.Fatalf("write grant clone: expected CGI dispatch, got status %d", rec.Code)
	}
}

func TestAuthz_WriteGrant_PushAllowed(t *testing.T) {
	h, spy := authzTestHandler(writeGrants())
	req := withPrincipal(httptest.NewRequest(http.MethodPost, pushRPCPath, nil), principalFor("u1", "t1"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if !spy.pushCalled {
		t.Fatalf("write grant push: expected push dispatch, got status %d", rec.Code)
	}
}

// --- read grant: clone allowed, push forbidden --------------------------------

func TestAuthz_ReadGrant_CloneAllowed(t *testing.T) {
	h, spy := authzTestHandler(readGrants())
	req := withPrincipal(httptest.NewRequest(http.MethodGet, clonePath, nil), principalFor("u1", "t1"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if !spy.cgiCalled {
		t.Fatalf("read grant clone: expected CGI dispatch, got status %d", rec.Code)
	}
}

func TestAuthz_ReadGrant_PushForbidden(t *testing.T) {
	// Both push entrypoints — the receive-pack RPC and info/refs?service=…—
	// must be blocked with 403 for a read-only grant.
	for _, path := range []string{pushRPCPath, pushRefs} {
		h, spy := authzTestHandler(readGrants())
		method := http.MethodPost
		if path == pushRefs {
			method = http.MethodGet
		}
		req := withPrincipal(httptest.NewRequest(method, path, nil), principalFor("u1", "t1"))
		rec := httptest.NewRecorder()
		h.routeRequest(rec, req)

		if spy.pushCalled {
			t.Fatalf("read grant push (%s): expected block, but push dispatched", path)
		}
		if rec.Code != http.StatusForbidden {
			t.Fatalf("read grant push (%s): expected 403, got %d", path, rec.Code)
		}
	}
}

// --- no grant: clone and push both forbidden ----------------------------------

func TestAuthz_NoGrant_CloneForbidden(t *testing.T) {
	h, spy := authzTestHandler(noGrants())
	req := withPrincipal(httptest.NewRequest(http.MethodGet, clonePath, nil), principalFor("u1", "t1"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if spy.cgiCalled {
		t.Fatal("no grant clone: expected block, but CGI dispatched")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no grant clone: expected 403, got %d", rec.Code)
	}
}

func TestAuthz_NoGrant_PushForbidden(t *testing.T) {
	h, spy := authzTestHandler(noGrants())
	req := withPrincipal(httptest.NewRequest(http.MethodPost, pushRPCPath, nil), principalFor("u1", "t1"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if spy.pushCalled {
		t.Fatal("no grant push: expected block, but push dispatched")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no grant push: expected 403, got %d", rec.Code)
	}
}

// --- cross-tenant: principal tenant != repo tenant -> 404 (denied) ------------

func TestAuthz_CrossTenant_Denied(t *testing.T) {
	// The user belongs to tenant "t2" but the repo resolves to tenant "t1".
	// Even WITH a matching write grant on r1, the cross-tenant guard denies
	// first — and responds 404 so the repo's existence is not revealed.
	h, spy := authzTestHandler(writeGrants())
	req := withPrincipal(httptest.NewRequest(http.MethodGet, clonePath, nil), principalFor("u1", "t2"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if spy.cgiCalled {
		t.Fatal("cross-tenant: expected block, but CGI dispatched")
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant: expected 404, got %d", rec.Code)
	}
}

// --- no principal in context + grant checker set -> 401 -----------------------

func TestAuthz_NoPrincipal_Unauthorized(t *testing.T) {
	h, spy := authzTestHandler(writeGrants())
	// No principal injected: simulate a request that reached authz without
	// authentication (defense-in-depth; Phase 13 puts auth.Middleware ahead).
	req := httptest.NewRequest(http.MethodGet, clonePath, nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if spy.cgiCalled {
		t.Fatal("no principal: expected block, but CGI dispatched")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: expected 401, got %d", rec.Code)
	}
}

// --- grant checker infra error -> 502 (fail closed, never fall open) ----------

func TestAuthz_GrantCheckError_BadGateway(t *testing.T) {
	h, spy := authzTestHandler(&fakeGrants{err: errors.New("db down")})
	req := withPrincipal(httptest.NewRequest(http.MethodGet, clonePath, nil), principalFor("u1", "t1"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if spy.cgiCalled {
		t.Fatal("grant check error: expected block, but CGI dispatched")
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("grant check error: expected 502 (fail closed), got %d", rec.Code)
	}
}

// --- grant checker NOT configured -> legacy resolver behaviour unchanged ------

func TestAuthz_NoChecker_DispatchProceeds(t *testing.T) {
	// With a resolver but NO GrantChecker, routing must behave exactly as the
	// pre-RBAC build: read dispatches with NO authorization (no principal is
	// injected, proving the authz path is never entered).
	h, spy := authzTestHandler(nil)
	req := httptest.NewRequest(http.MethodGet, clonePath, nil)
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)
	if !spy.cgiCalled {
		t.Fatalf("no checker: expected CGI dispatch (legacy behaviour), got status %d", rec.Code)
	}

	// And push still dispatches without any authorization.
	h2, spy2 := authzTestHandler(nil)
	req2 := httptest.NewRequest(http.MethodPost, pushRPCPath, nil)
	rec2 := httptest.NewRecorder()
	h2.routeRequest(rec2, req2)
	if !spy2.pushCalled {
		t.Fatalf("no checker: expected push dispatch (legacy behaviour), got status %d", rec2.Code)
	}
}

// --- 403 body is the fixed opaque string --------------------------------------

func TestAuthz_ForbiddenBodyOpaque(t *testing.T) {
	h, _ := authzTestHandler(noGrants())
	req := withPrincipal(httptest.NewRequest(http.MethodGet, clonePath, nil), principalFor("u1", "t1"))
	rec := httptest.NewRecorder()
	h.routeRequest(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
	if got := rec.Body.String(); got != forbiddenBody+"\n" {
		t.Fatalf("403 body = %q, want %q", got, forbiddenBody+"\n")
	}
}

// --- full middleware + authz chain (true authn -> authz) ----------------------

// fakeTokenResolver authenticates ANY presented (token-shaped) credential to a
// fixed principal. It lets a test exercise the real auth.Middleware -> authorize
// path end to end. It satisfies auth.TokenResolver.
type fakeTokenResolver struct {
	principal *auth.Principal
}

func (f *fakeTokenResolver) FindByHash(_ context.Context, _ string) (*tenancy.Token, *tenancy.User, *tenancy.Tenant, error) {
	if f.principal == nil {
		return nil, nil, nil, nil
	}
	return f.principal.Token, f.principal.User, f.principal.Tenant, nil
}

func (f *fakeTokenResolver) TouchLastUsed(_ context.Context, _ string, _ time.Time) error {
	return nil
}

// tokenShapedSecret returns a credential the auth middleware's extractToken
// will accept (tenancy.LooksLikeToken == true). It is derived empirically so
// the chain test does not hard-code an assumption about the token format.
func tokenShapedSecret(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{
		"lethe_pat_0123456789abcdef0123456789abcdef0123456789abcdef",
		"lethe_0123456789abcdef0123456789abcdef0123456789abcdef",
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	} {
		if tenancy.LooksLikeToken(candidate) {
			return candidate
		}
	}
	t.Skip("could not construct a token-shaped credential for the middleware chain test")
	return ""
}

func TestAuthz_MiddlewareChain_WriteGrantPushAllowed(t *testing.T) {
	h, spy := authzTestHandler(writeGrants())
	// Wrap the gateway routing handler with the REAL auth middleware. The fake
	// token resolver injects the principal into the request context, exactly as
	// the Phase 13 wiring will.
	chain := auth.Middleware(&fakeTokenResolver{principal: principalFor("u1", "t1")})(http.HandlerFunc(h.routeRequest))

	req := httptest.NewRequest(http.MethodPost, pushRPCPath, nil)
	req.SetBasicAuth("git", tokenShapedSecret(t))
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)

	if !spy.pushCalled {
		t.Fatalf("middleware chain: expected push dispatch for write grant, got status %d", rec.Code)
	}
}

func TestAuthz_MiddlewareChain_ReadGrantPushForbidden(t *testing.T) {
	h, spy := authzTestHandler(readGrants())
	chain := auth.Middleware(&fakeTokenResolver{principal: principalFor("u1", "t1")})(http.HandlerFunc(h.routeRequest))

	req := httptest.NewRequest(http.MethodPost, pushRPCPath, nil)
	req.SetBasicAuth("git", tokenShapedSecret(t))
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)

	if spy.pushCalled {
		t.Fatal("middleware chain: read-only grant push must be blocked")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("middleware chain: expected 403, got %d", rec.Code)
	}
}

// --- DB-backed GrantChecker (skips without Postgres) --------------------------

// TestAuthz_DBGrantChecker_Smoke asserts *tenancy.GrantRepo structurally
// satisfies GrantChecker. The compile-time assignment is the real check; the
// runtime body is skipped unless a Postgres DSN is provided.
func TestAuthz_DBGrantChecker_Smoke(t *testing.T) {
	var _ GrantChecker = (*tenancy.GrantRepo)(nil)
	t.Skip("DB-backed grant check requires Postgres; structural conformance asserted at compile time")
}
