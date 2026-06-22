package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// fakePrincipals satisfies PrincipalResolver: it resolves a (user id, active
// tenant id) to (user, active tenant, per-membership role) for the session branch
// of DualMiddleware (AUTH-17). It models per-tenant roles and orphaned-membership
// fallback so the role-divergence and fail-closed cases are exercisable.
type fakePrincipals struct {
	users   map[string]*tenancy.User
	tenants map[string]*tenancy.Tenant
	// roles maps userID+"\x00"+tenantID -> membership role; absence means the user
	// is NOT a member of that tenant (orphaned active tenant).
	roles map[string]string
	err   error
}

func roleKey(userID, tenantID string) string { return userID + "\x00" + tenantID }

// GetRole makes fakePrincipals double as a MembershipRoleResolver (WithMembershipRoles)
// over the SAME roles map: a (user, tenant) pair with a roles entry is a member with
// that role; absence is a non-membership. err lets a test exercise the backend-error
// path (the PAT role stamp must fail closed, keeping the legacy role).
func (f *fakePrincipals) GetRole(_ context.Context, userID, tenantID string) (string, bool, error) {
	if f.err != nil {
		return "", false, f.err
	}
	role, member := f.roles[roleKey(userID, tenantID)]
	if !member {
		return "", false, nil
	}
	return role, true, nil
}

func (f *fakePrincipals) ResolveActiveTenant(_ context.Context, userID, activeTenantID string) (*tenancy.User, *tenancy.Tenant, string, bool, error) {
	if f.err != nil {
		return nil, nil, "", false, f.err
	}
	u, ok := f.users[userID]
	if !ok {
		return nil, nil, "", false, nil
	}

	// Try the requested active tenant first; if the membership is gone (orphaned),
	// fall back to the user's default tenant when the user is still a member there.
	resolve := func(tid string) (*tenancy.Tenant, string, bool) {
		role, member := f.roles[roleKey(userID, tid)]
		if !member {
			return nil, "", false
		}
		t, ok := f.tenants[tid]
		if !ok {
			return nil, "", false
		}
		return t, role, true
	}

	if t, role, ok := resolve(activeTenantID); ok {
		return u, t, role, true, nil
	}
	if u.DefaultTenantID != "" {
		if t, role, ok := resolve(u.DefaultTenantID); ok {
			return u, t, role, true, nil
		}
	}
	// Fail closed: neither the active tenant nor the default is a live membership.
	return nil, nil, "", false, nil
}

// dualFixture wires a valid PAT (via the middleware fakeResolver) AND a valid
// session (via the SessionService over a fakeSessionStore + fakePrincipals),
// returning everything the dual-middleware tests need plus a fixed clock.
type dualFixture struct {
	now       time.Time
	res       *fakeResolver
	sessions  *SessionService
	store     *fakeSessionStore
	princ     *fakePrincipals
	patRaw    string // valid PAT bearer/basic value
	sessionID string // valid session id (cookie value)
	csrfTok   string // the session's csrf token (X-CSRF-Token header value)
	userID    string
	tenantID  string
}

func newDualFixture(t *testing.T) *dualFixture {
	t.Helper()
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	patRaw, _, res := fixture(t, now) // user-1 / tenant-1 PAT, expires now+1h

	store := newFakeSessionStore(clock)
	sessions := NewSessionService(store, WithSessionClock(clock))

	princ := &fakePrincipals{
		users: map[string]*tenancy.User{
			"user-1": {ID: "user-1", TenantID: "tenant-1", Email: "dev@acme.test", Role: "member", DefaultTenantID: "tenant-1"},
		},
		tenants: map[string]*tenancy.Tenant{
			"tenant-1": {ID: "tenant-1", Slug: "acme", Name: "Acme Inc"},
		},
		roles: map[string]string{
			roleKey("user-1", "tenant-1"): "member",
		},
	}

	issued, err := sessions.Issue(context.Background(), Identity{UserID: "user-1", Email: "dev@acme.test"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	return &dualFixture{
		now:       now,
		res:       res,
		sessions:  sessions,
		store:     store,
		princ:     princ,
		patRaw:    patRaw,
		sessionID: issued.ID,
		csrfTok:   issued.CSRFToken,
		userID:    "user-1",
		tenantID:  "tenant-1",
	}
}

func (f *dualFixture) middleware() func(http.Handler) http.Handler {
	return DualMiddleware(f.res, f.sessions, f.princ, WithClock(func() time.Time { return f.now }))
}

// middlewareWithRoles builds the DualMiddleware WITH the membership-role resolver
// wired (the management-plane wiring), so the PAT Principal's role is the
// membership role for the token tenant (AUTH-20). f.princ doubles as the
// MembershipRoleResolver via its GetRole method.
func (f *dualFixture) middlewareWithRoles() func(http.Handler) http.Handler {
	return DualMiddleware(f.res, f.sessions, f.princ,
		WithClock(func() time.Time { return f.now }),
		WithMembershipRoles(f.princ))
}

func (f *dualFixture) sessionCookie() *http.Cookie {
	return &http.Cookie{Name: sessionCookieName, Value: f.sessionID}
}

// TestDualMiddleware_ValidPATBearer — a PAT bearer authenticates with a non-nil
// Principal.Token (the PAT path is unregressed and delegated to the shared core).
func TestDualMiddleware_ValidPATBearer(t *testing.T) {
	f := newDualFixture(t)
	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+f.patRaw)
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.hadP, "principal must be in context")
	require.NotNil(t, next.principal.Token, "PAT principal must carry a non-nil Token")
	assert.Equal(t, "tok-1", next.principal.Token.ID)
	assert.Equal(t, "user-1", next.principal.User.ID)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID)
}

// TestDualMiddleware_ValidSessionGET — a valid session cookie on a safe method
// authenticates with Principal.Token == nil (session origin) and the SAME
// user/tenant shape.
func TestDualMiddleware_ValidSessionGET(t *testing.T) {
	f := newDualFixture(t)
	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(f.sessionCookie())
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.hadP)
	assert.Nil(t, next.principal.Token, "session principal must carry a nil Token")
	assert.Equal(t, "user-1", next.principal.User.ID)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID)
	assert.True(t, next.principal.SessionAuth, "session principal must be marked SessionAuth")
}

// TestDualMiddleware_SessionUnsafeWithoutCSRF — a session-authenticated unsafe
// method (POST) WITHOUT a matching X-CSRF-Token is 403, and next never runs.
func TestDualMiddleware_SessionUnsafeWithoutCSRF(t *testing.T) {
	f := newDualFixture(t)
	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users", nil)
	req.AddCookie(f.sessionCookie())
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusForbidden, rr.Code)
	assert.False(t, next.called, "next must not run when CSRF fails")
}

// TestDualMiddleware_SessionUnsafeWithCSRF — the SAME POST WITH the matching
// X-CSRF-Token header passes (200).
func TestDualMiddleware_SessionUnsafeWithCSRF(t *testing.T) {
	f := newDualFixture(t)
	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users", nil)
	req.AddCookie(f.sessionCookie())
	req.Header.Set(csrfHeaderName, f.csrfTok)
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.called)
	assert.Nil(t, next.principal.Token)
	assert.True(t, next.principal.SessionAuth)
}

// TestDualMiddleware_NoCredential — no PAT and no session cookie → a uniform 401
// with the SAME body as the PAT middleware but, on this browser-facing plane, NO
// WWW-Authenticate header (so the SPA's status-code-401 interceptor redirects to
// /sign-in instead of the browser firing its native Basic popup). The git-plane
// counterpart that MUST still carry `Basic realm="lethe"` lives in
// middleware_test.go (TestMiddleware_MissingCredential) — that contrast is the
// regression guard.
func TestDualMiddleware_NoCredential(t *testing.T) {
	f := newDualFixture(t)
	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called)
	assert.Empty(t, rr.Header().Get("WWW-Authenticate"), "management plane must NOT advertise Basic")
	assert.Equal(t, unauthorizedBody, rr.Body.String(), "401 body must match the PAT middleware (no oracle)")
}

// TestDualMiddleware_InvalidSessionUniform401 — a revoked session cookie → the
// SAME uniform 401 as a missing credential (no enumeration oracle).
func TestDualMiddleware_InvalidSessionUniform401(t *testing.T) {
	f := newDualFixture(t)
	require.NoError(t, f.sessions.Revoke(context.Background(), f.sessionID))

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(f.sessionCookie())
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called)
	assert.Empty(t, rr.Header().Get("WWW-Authenticate"), "management plane must NOT advertise Basic")
	assert.Equal(t, unauthorizedBody, rr.Body.String())
}

// TestDualMiddleware_PATWinsOverStrayCookie — a PAT bearer + a stray session
// cookie → the PAT path wins (Token non-nil); the two are never merged.
func TestDualMiddleware_PATWinsOverStrayCookie(t *testing.T) {
	f := newDualFixture(t)
	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+f.patRaw)
	req.AddCookie(f.sessionCookie())
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.hadP)
	require.NotNil(t, next.principal.Token, "PAT must win over a stray cookie")
	assert.Equal(t, "tok-1", next.principal.Token.ID)
	assert.False(t, next.principal.SessionAuth)
}

// TestDualMiddleware_PATIsCSRFExempt — a PAT-authenticated unsafe method without
// any X-CSRF-Token passes (PAT is not browser-auto-attached, so CSRF is N/A).
func TestDualMiddleware_PATIsCSRFExempt(t *testing.T) {
	f := newDualFixture(t)
	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users", nil)
	req.Header.Set("Authorization", "Bearer "+f.patRaw)
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.called)
	require.NotNil(t, next.principal.Token)
}

// TestDualMiddleware_PrincipalResolverErrorYields401 — a backend error resolving
// the session user is fail-closed (401), not a 500 oracle.
func TestDualMiddleware_PrincipalResolverErrorYields401(t *testing.T) {
	f := newDualFixture(t)
	f.princ.err = errors.New("db down")

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(f.sessionCookie())
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called)
}

// TestDualMiddleware_BadPATNoChallenge — a well-formed but UNREGISTERED PAT
// bearer drives the PAT-reject branch of DualMiddleware → a uniform 401 with NO
// WWW-Authenticate header (management plane) and the SAME body. The git-plane
// counterpart that keeps `Basic realm="lethe"` is TestMiddleware_UnknownToken in
// middleware_test.go.
func TestDualMiddleware_BadPATNoChallenge(t *testing.T) {
	f := newDualFixture(t)

	// A well-formed but unregistered token (mirrors TestMiddleware_UnknownToken).
	other, err := tenancy.GenerateToken()
	require.NoError(t, err)

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+other)
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called, "next must not run on a bad PAT")
	assert.Empty(t, rr.Header().Get("WWW-Authenticate"), "management plane must NOT advertise Basic")
	assert.Equal(t, unauthorizedBody, rr.Body.String(), "401 body must be identical across reject branches (no oracle)")
}

// TestDualMiddleware_PrincipalNotFoundNoChallenge — a VALID session cookie whose
// user can no longer be resolved (LookupUserTenant found == false) drives the
// principal-not-found branch → a uniform 401 with NO WWW-Authenticate header
// (management plane) and the SAME body. Clearing the fixture's princ.users entry
// makes the resolver report not-found without an error (distinct from the
// backend-error branch covered by TestDualMiddleware_PrincipalResolverErrorYields401).
func TestDualMiddleware_PrincipalNotFoundNoChallenge(t *testing.T) {
	f := newDualFixture(t)
	// Drop the user so LookupUserTenant returns found == false (no error).
	delete(f.princ.users, f.userID)

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(f.sessionCookie())
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.False(t, next.called, "next must not run when the session principal cannot be resolved")
	assert.Empty(t, rr.Header().Get("WWW-Authenticate"), "management plane must NOT advertise Basic")
	assert.Equal(t, unauthorizedBody, rr.Body.String(), "401 body must be identical across reject branches (no oracle)")
}

// TestDualMiddleware_ActiveTenantSetsPrincipalTenantAndRole — a session active in
// T1 yields a Principal with Tenant.ID == T1 and User.Role == the membership role
// in T1 (the active-tenant Principal contract, AUTH-17).
func TestDualMiddleware_ActiveTenantSetsPrincipalTenantAndRole(t *testing.T) {
	f := newDualFixture(t)
	// Make user-1 an admin IN tenant-1 (the fixture's active tenant).
	f.princ.users["user-1"].Role = "member" // legacy column is stale on purpose
	f.princ.roles[roleKey("user-1", "tenant-1")] = "admin"

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(f.sessionCookie())
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.hadP)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID, "Principal tenant must be the session's active tenant")
	assert.Equal(t, "admin", next.principal.User.Role,
		"Principal role must be the PER-MEMBERSHIP role in the active tenant, not the legacy User.Role")
}

// TestDualMiddleware_RoleDivergesPerActiveTenant — the SAME user is admin in T1
// and member in T2; the Principal's role tracks the ACTIVE tenant, proving
// requireAdmin keys off the membership role with no handler change (SC#4 /
// T-21-03-ESC).
func TestDualMiddleware_RoleDivergesPerActiveTenant(t *testing.T) {
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	store := newFakeSessionStore(clock)
	sessions := NewSessionService(store, WithSessionClock(clock))

	princ := &fakePrincipals{
		users: map[string]*tenancy.User{
			"user-1": {ID: "user-1", TenantID: "T1", Email: "dev@acme.test", Role: "member", DefaultTenantID: "T1"},
		},
		tenants: map[string]*tenancy.Tenant{
			"T1": {ID: "T1", Slug: "t1", Name: "T1"},
			"T2": {ID: "T2", Slug: "t2", Name: "T2"},
		},
		roles: map[string]string{
			roleKey("user-1", "T1"): "admin",
			roleKey("user-1", "T2"): "member",
		},
	}
	_, _, fr := fixture(t, now) // a TokenResolver for the (unused-here) PAT branch

	// Issue two sessions for the same user, one active in T1, one in T2.
	t1Sess, err := sessions.Issue(context.Background(), Identity{UserID: "user-1"}, "T1", SessionMeta{})
	require.NoError(t, err)
	t2Sess, err := sessions.Issue(context.Background(), Identity{UserID: "user-1"}, "T2", SessionMeta{})
	require.NoError(t, err)

	mw := DualMiddleware(fr, sessions, princ, WithClock(clock))

	check := func(sessionID, wantTenant, wantRole string) {
		next := &capturingNext{}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionID})
		rr := httptest.NewRecorder()
		mw(next.handler()).ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		require.True(t, next.hadP)
		assert.Equal(t, wantTenant, next.principal.Tenant.ID)
		assert.Equal(t, wantRole, next.principal.User.Role)
	}

	check(t1Sess.ID, "T1", "admin")
	check(t2Sess.ID, "T2", "member")
}

// TestDualMiddleware_OrphanedActiveTenantFallsBackToDefault — the active tenant's
// membership was revoked mid-session; the resolver falls back to the user's
// default tenant when they are still a member there (fail-closed, no 500;
// T-21-04-ORPHAN).
func TestDualMiddleware_OrphanedActiveTenantFallsBackToDefault(t *testing.T) {
	f := newDualFixture(t)
	// Issue a session active in T2, then revoke that membership; default is tenant-1
	// where the user remains a member.
	f.princ.tenants["T2"] = &tenancy.Tenant{ID: "T2", Slug: "t2", Name: "T2"}
	// user-1 is NOT a member of T2 (no roles entry) but IS in tenant-1 (default).
	orphanSess, err := f.sessions.Issue(context.Background(), Identity{UserID: "user-1"}, "T2", SessionMeta{})
	require.NoError(t, err)

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: orphanSess.ID})
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "orphaned active tenant must fall back to default, not 500")
	require.True(t, next.hadP)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID, "fallback resolves to the default tenant")
	assert.Equal(t, "member", next.principal.User.Role)
}

// TestDualMiddleware_OrphanedActiveTenantNoDefaultRejects — the active tenant is
// orphaned AND the default is not a live membership: fail closed with a uniform
// 401, never a 500 oracle (T-21-04-ORPHAN).
func TestDualMiddleware_OrphanedActiveTenantNoDefaultRejects(t *testing.T) {
	f := newDualFixture(t)
	f.princ.tenants["T2"] = &tenancy.Tenant{ID: "T2", Slug: "t2", Name: "T2"}
	// Drop the user's last live membership and clear the default.
	delete(f.princ.roles, roleKey("user-1", "tenant-1"))
	f.princ.users["user-1"].DefaultTenantID = ""
	orphanSess, err := f.sessions.Issue(context.Background(), Identity{UserID: "user-1"}, "T2", SessionMeta{})
	require.NoError(t, err)

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: orphanSess.ID})
	rr := httptest.NewRecorder()

	f.middleware()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code, "no live membership must fail closed (401), not 500")
	assert.False(t, next.called)
	assert.Equal(t, unauthorizedBody, rr.Body.String(), "401 body identical (no oracle)")
}

// TestDualMiddleware_PAT_ScopedToTokenTenant_IgnoresSession — THE AUTH-20
// regression: a request carrying BOTH a valid PAT AND a valid session cookie
// whose active tenant is a DIFFERENT tenant must resolve to the TOKEN's tenant,
// never the session's active tenant. The PAT branch wins (no cookie consulted),
// SessionAuth == false, and the Principal is pinned to token.tenant_id. This
// proves a PAT can never be moved by the in-app switch or a stray session.
func TestDualMiddleware_PAT_ScopedToTokenTenant_IgnoresSession(t *testing.T) {
	f := newDualFixture(t)

	// Make user-1 a member of a SECOND tenant T2 and issue a session ACTIVE in T2.
	// The PAT (from the fixture) is for tenant-1. If the PAT path wrongly consulted
	// the session, the Principal would carry T2 — it must carry tenant-1.
	f.princ.tenants["T2"] = &tenancy.Tenant{ID: "T2", Slug: "t2", Name: "T2"}
	f.princ.roles[roleKey("user-1", "T2")] = "admin" // a DIFFERENT (higher) role in T2
	t2Sess, err := f.sessions.Issue(context.Background(), Identity{UserID: "user-1"}, "T2", SessionMeta{})
	require.NoError(t, err)

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+f.patRaw)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: t2Sess.ID})
	rr := httptest.NewRecorder()

	// Use the role-wired middleware: even with the membership resolver active, the
	// PAT role is read for the TOKEN tenant (tenant-1), not the session's T2.
	f.middlewareWithRoles()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	require.True(t, next.hadP)
	require.NotNil(t, next.principal.Token, "the PAT branch must win over the stray session cookie")
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID, "PAT stays pinned to its TOKEN tenant, never the session's active tenant (AUTH-20)")
	assert.False(t, next.principal.SessionAuth, "a PAT principal is never marked SessionAuth")
	// And the role is the membership role IN the token tenant (member), NOT the T2
	// admin role the session would have carried.
	assert.Equal(t, "member", next.principal.User.Role, "PAT role is the membership role for the TOKEN tenant, not the session's active tenant")
}

// TestDualMiddleware_PATRoleFromMembership — with the resolver wired, the PAT
// Principal's role is the PER-MEMBERSHIP role for the token tenant (admin in the
// token tenant -> admin; member -> member), consistent with the session path.
func TestDualMiddleware_PATRoleFromMembership(t *testing.T) {
	t.Run("admin membership in the token tenant", func(t *testing.T) {
		f := newDualFixture(t)
		f.princ.users["user-1"].Role = "member"                // legacy column stale on purpose
		f.princ.roles[roleKey("user-1", "tenant-1")] = "admin" // membership role is admin

		next := &capturingNext{}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+f.patRaw)
		rr := httptest.NewRecorder()
		f.middlewareWithRoles()(next.handler()).ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		require.NotNil(t, next.principal.Token)
		assert.Equal(t, "tenant-1", next.principal.Tenant.ID)
		assert.Equal(t, "admin", next.principal.User.Role, "PAT role is the membership role (admin) for the token tenant")
	})

	t.Run("member membership in the token tenant", func(t *testing.T) {
		f := newDualFixture(t)
		f.princ.roles[roleKey("user-1", "tenant-1")] = "member"

		next := &capturingNext{}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+f.patRaw)
		rr := httptest.NewRecorder()
		f.middlewareWithRoles()(next.handler()).ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "member", next.principal.User.Role)
	})
}

// TestDualMiddleware_PATNoMembershipInTokenTenant_FailsClosedRole — a PAT for a
// user with NO membership in the token tenant still authenticates (the token is
// valid) but does NOT borrow another tenant's role: it keeps the legacy/empty
// role rather than escalating, and does not 500.
func TestDualMiddleware_PATNoMembershipInTokenTenant_FailsClosedRole(t *testing.T) {
	f := newDualFixture(t)
	// The user is admin in a DIFFERENT tenant (T2) but has NO membership in the
	// token tenant (tenant-1). Clear the token-tenant membership; set a stale
	// legacy role so we can prove it is neither escalated nor borrowed from T2.
	delete(f.princ.roles, roleKey("user-1", "tenant-1"))
	f.princ.roles[roleKey("user-1", "T2")] = "admin"
	f.princ.users["user-1"].Role = "member" // legacy role kept (fail-closed for admin)

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+f.patRaw)
	rr := httptest.NewRecorder()
	f.middlewareWithRoles()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "a valid PAT still authenticates even with no membership in its token tenant")
	require.NotNil(t, next.principal.Token)
	assert.Equal(t, "tenant-1", next.principal.Tenant.ID, "still pinned to the token tenant")
	assert.NotEqual(t, "admin", next.principal.User.Role, "must NOT borrow the admin role from another tenant (fail closed)")
}

// TestDualMiddleware_PATRoleResolverErrorKeepsLegacy — a backend error from the
// membership-role resolver does not fail the PAT request and does not escalate:
// the legacy role is kept (the role stamp is best-effort, fail-closed).
func TestDualMiddleware_PATRoleResolverErrorKeepsLegacy(t *testing.T) {
	f := newDualFixture(t)
	f.princ.users["user-1"].Role = "member"
	f.princ.err = errors.New("db down") // GetRole now errors

	next := &capturingNext{}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+f.patRaw)
	rr := httptest.NewRecorder()
	f.middlewareWithRoles()(next.handler()).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code, "a role-resolver error must not fail the PAT request")
	require.NotNil(t, next.principal.Token)
	assert.Equal(t, "member", next.principal.User.Role, "a role-resolver error keeps the legacy role (fail closed)")
}
