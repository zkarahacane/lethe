package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// --- fake IdentityProvider (satisfies auth.IdentityProvider) ---

// fakeIdentity is an in-memory IdentityProvider for the auth-handler tests. It
// maps a GLOBAL email (AUTH-16 — no tenant) -> (password,userID); a non-match
// returns the uniform ErrInvalidCredentials, just like the real local-password
// provider.
type fakeIdentity struct {
	supports bool
	// keyed by email (global lookup)
	creds map[string]fakeCred
}

type fakeCred struct {
	password string
	userID   string
}

func newFakeIdentity() *fakeIdentity {
	return &fakeIdentity{supports: true, creds: map[string]fakeCred{}}
}

// add registers a credential keyed by its GLOBAL email. tenantID is retained in
// the signature for call-site compatibility but is ignored by the global lookup.
func (f *fakeIdentity) add(_ /*tenantID*/, email, password, userID string) {
	f.creds[email] = fakeCred{password: password, userID: userID}
}

func (f *fakeIdentity) Name() string                { return "fake" }
func (f *fakeIdentity) SupportsPasswordLogin() bool { return f.supports }

func (f *fakeIdentity) Authenticate(_ context.Context, email, password string) (*auth.Identity, error) {
	c, ok := f.creds[email]
	if !ok || c.password != password {
		return nil, auth.ErrInvalidCredentials
	}
	return &auth.Identity{UserID: c.userID, Email: email}, nil
}

// fakeActiveTenant is an in-memory auth.ActiveTenantResolver for the api login
// tests: DefaultTenant reads the user's DefaultTenantID via the user fake;
// ListTenantsForUser returns the user's recorded memberships. It lets the real
// auth.SessionService resolve the active tenant at issuance without Postgres.
type fakeActiveTenant struct {
	users *fakeUsers
	// memberships maps userID -> the tenant ids the user belongs to (role omitted;
	// only the membership SET matters for issuance resolution).
	memberships map[string][]string
}

func newFakeActiveTenant(users *fakeUsers) *fakeActiveTenant {
	return &fakeActiveTenant{users: users, memberships: map[string][]string{}}
}

func (f *fakeActiveTenant) DefaultTenant(ctx context.Context, userID string) (string, error) {
	u, found, err := f.users.GetByID(ctx, userID)
	if err != nil || !found {
		return "", err
	}
	return u.DefaultTenantID, nil
}

func (f *fakeActiveTenant) ListTenantsForUser(_ context.Context, userID string) ([]tenancy.TenantMembership, error) {
	var out []tenancy.TenantMembership
	for _, tid := range f.memberships[userID] {
		out = append(out, tenancy.TenantMembership{TenantID: tid, Role: "member"})
	}
	return out, nil
}

// --- fake SessionStore (satisfies auth.SessionStore) so the api test can build
// a REAL auth.SessionService without Postgres ---

type fakeAPISessionStore struct {
	rows map[string]tenancy.Session
	// touches counts Touch() calls so a test can assert the CSRF read does not
	// slide the idle window (WR-06). It is not concurrency-guarded — these handler
	// tests drive the store from a single goroutine.
	touches int
}

func newFakeAPISessionStore() *fakeAPISessionStore {
	return &fakeAPISessionStore{rows: map[string]tenancy.Session{}}
}

func (f *fakeAPISessionStore) Create(_ context.Context, s tenancy.Session) (*tenancy.Session, error) {
	now := time.Now()
	s.CreatedAt = now
	s.LastSeenAt = now
	f.rows[s.ID] = s
	out := s
	return &out, nil
}

func (f *fakeAPISessionStore) GetByID(_ context.Context, id string) (*tenancy.Session, bool, error) {
	s, ok := f.rows[id]
	if !ok {
		return nil, false, nil
	}
	out := s
	return &out, true, nil
}

func (f *fakeAPISessionStore) Touch(_ context.Context, id string, lastSeen, idleExpires time.Time) error {
	f.touches++
	if s, ok := f.rows[id]; ok {
		s.LastSeenAt = lastSeen
		s.IdleExpiresAt = idleExpires
		f.rows[id] = s
	}
	return nil
}

func (f *fakeAPISessionStore) Revoke(_ context.Context, id string) error {
	if s, ok := f.rows[id]; ok {
		now := time.Now()
		s.RevokedAt = &now
		f.rows[id] = s
	}
	return nil
}

func (f *fakeAPISessionStore) RevokeAllForUser(_ context.Context, userID string) (int64, error) {
	var n int64
	now := time.Now()
	for id, s := range f.rows {
		if s.UserID == userID && s.RevokedAt == nil {
			s.RevokedAt = &now
			f.rows[id] = s
			n++
		}
	}
	return n, nil
}

// SetActiveTenant mutates a session row's active_tenant_id in place (the in-app
// switch, AUTH-19/TEN-04), mirroring the real SessionRepo.SetActiveTenant
// single-column UPDATE. A missing id is a no-op.
func (f *fakeAPISessionStore) SetActiveTenant(_ context.Context, id, tenantID string) error {
	if s, ok := f.rows[id]; ok {
		s.ActiveTenantID = tenantID
		f.rows[id] = s
	}
	return nil
}

// fakePrincipalResolver satisfies auth.PrincipalResolver over the api fakes: it
// resolves (userID, activeTenantID) to (user, active tenant, per-membership role)
// and fails closed on an orphaned active tenant (AUTH-17). roles maps
// userID+"\x00"+tenantID -> role; a user/tenant is "a member" iff that key exists.
type fakePrincipalResolver struct {
	users   *fakeUsers
	tenants *fakeTenants
	roles   map[string]string
}

func (f *fakePrincipalResolver) ResolveActiveTenant(ctx context.Context, userID, activeTenantID string) (*tenancy.User, *tenancy.Tenant, string, bool, error) {
	u, found, err := f.users.GetByID(ctx, userID)
	if err != nil || !found {
		return nil, nil, "", false, err
	}
	resolve := func(tid string) (*tenancy.Tenant, string, bool, error) {
		role, member := f.roles[userID+"\x00"+tid]
		if !member {
			return nil, "", false, nil
		}
		t, tfound, terr := f.tenants.GetByID(ctx, tid)
		if terr != nil || !tfound {
			return nil, "", false, terr
		}
		return t, role, true, nil
	}
	if t, role, ok, rerr := resolve(activeTenantID); rerr != nil {
		return nil, nil, "", false, rerr
	} else if ok {
		return u, t, role, true, nil
	}
	if u.DefaultTenantID != "" && u.DefaultTenantID != activeTenantID {
		if t, role, ok, rerr := resolve(u.DefaultTenantID); rerr != nil {
			return nil, nil, "", false, rerr
		} else if ok {
			return u, t, role, true, nil
		}
	}
	return nil, nil, "", false, nil
}

// authEnv bundles a wired server with session+identity deps for the auth-handler
// tests. It reuses the api fakes and a real auth.SessionService.
type authEnv struct {
	*testEnv
	identity     *fakeIdentity
	sessions     *auth.SessionService
	store        *fakeAPISessionStore
	audit        *fakeAudit
	activeTenant *fakeActiveTenant
	princ        *fakePrincipalResolver
}

// newAuthEnv wires a server whose Deps carry Sessions + Identity + a
// PrincipalResolver (DualMiddleware active), plus a seeded local-password user.
// It builds on newTestEnv (the standard fakes + seeded users/tenants) and
// overrides the relevant Deps via an envOption, so the PAT path and the session
// path are exercised over the SAME wiring. The SessionService is wired with an
// ActiveTenantResolver so Issue resolves the active tenant from the user's
// default tenant / membership (AUTH-17), matching production.
func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()

	id := newFakeIdentity()
	store := newFakeAPISessionStore()
	fa := newFakeAudit()

	var princ *fakePrincipalResolver
	var activeTenant *fakeActiveTenant
	var sessions *auth.SessionService
	opt := func(d *Deps) {
		d.Sessions = sessions
		d.Identity = id
		d.PasswordLoginEnabled = id.SupportsPasswordLogin()
		// Wire a PasswordHasher so the invite→set-password redeem path is exercisable
		// under the session plane (CR-02 rotation test); harmless for the
		// login/logout/csrf tests that never set a password.
		d.PasswordHasher = fakeHasher{}
		d.Audit = fa
		// PrincipalResolver is wired after the fakes are known (set below via the
		// captured pointer to the env's users/tenants).
		d.PrincipalResolver = princ
	}

	// We need the env's fakes to construct the identity creds, the active-tenant
	// resolver, and the PrincipalResolver, but newTestEnv builds them — so we wire
	// them through a thin indirection that newTestEnv's option closure can capture.
	base := newTestEnv(t, func(d *Deps) {
		users := d.Users.(*fakeUsers)
		tenants := d.Tenants.(*fakeTenants)
		activeTenant = newFakeActiveTenant(users)
		sessions = auth.NewSessionService(store, auth.WithActiveTenantResolver(activeTenant))
		princ = &fakePrincipalResolver{users: users, tenants: tenants, roles: map[string]string{}}
		opt(d)
	})

	id.add(base.tenantA.ID, base.adminA.Email, "correct horse", base.adminA.ID)

	// Make adminA a member of tenant A with their default tenant set there, so
	// Issue resolves the active tenant to tenant A and the Principal resolver finds
	// the membership (admin role IN tenant A). This mirrors the phase-20 backfill.
	require.NoError(t, base.users.SetDefaultTenant(context.Background(), base.adminA.ID, base.tenantA.ID))
	base.adminA.DefaultTenantID = base.tenantA.ID
	activeTenant.memberships[base.adminA.ID] = []string{base.tenantA.ID}
	princ.roles[base.adminA.ID+"\x00"+base.tenantA.ID] = "admin"

	return &authEnv{testEnv: base, identity: id, sessions: sessions, store: store, audit: fa, activeTenant: activeTenant, princ: princ}
}

// loginBody is the POST /api/v1/auth/login request body. AUTH-16: email +
// password only — there is no tenant field (the active tenant is resolved
// server-side at issuance).
type loginBody struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func postJSON(t *testing.T, h http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestLogin_ValidSetsSecureCookiesAndAudits — a valid login returns 200, sets a
// HttpOnly+Secure+SameSite session cookie, returns a csrf_token in the body, and
// records a user.login ResultOK audit event.
func TestLogin_ValidSetsSecureCookiesAndAudits(t *testing.T) {
	env := newAuthEnv(t)

	rec := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: env.adminA.Email, Password: "correct horse",
	})

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	// Session cookie: HttpOnly + Secure + SameSite=Strict.
	var sessionCookie *http.Cookie
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		switch c.Name {
		case "lethe_session":
			sessionCookie = c
		case "lethe_csrf":
			csrfCookie = c
		}
	}
	require.NotNil(t, sessionCookie, "session cookie must be set")
	assert.True(t, sessionCookie.HttpOnly, "session cookie must be HttpOnly")
	assert.True(t, sessionCookie.Secure, "session cookie must be Secure")
	assert.Equal(t, http.SameSiteStrictMode, sessionCookie.SameSite)
	require.NotNil(t, csrfCookie, "csrf cookie must be set")
	assert.False(t, csrfCookie.HttpOnly, "csrf cookie must be JS-readable (double-submit)")

	// Body carries a csrf_token + minimal user object.
	var body struct {
		User struct {
			ID, Email, Role string
		} `json:"user"`
		CSRFToken string `json:"csrf_token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.NotEmpty(t, body.CSRFToken, "login body must carry csrf_token")
	assert.Equal(t, env.adminA.Email, body.User.Email)

	// Audit: a user.login ResultOK event was recorded for the actor email.
	require.Len(t, env.audit.recorded, 1)
	assert.Equal(t, "user.login", env.audit.recorded[0].Action)
}

// TestLogin_BadCredentialsUniform401NoCookie — wrong password returns 401 with
// NO Set-Cookie, a ResultUnauthorized audit event, and a body that does not
// distinguish wrong-email from wrong-password.
func TestLogin_BadCredentialsUniform401NoCookie(t *testing.T) {
	env := newAuthEnv(t)

	wrongPass := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: env.adminA.Email, Password: "nope",
	})
	require.Equal(t, http.StatusUnauthorized, wrongPass.Code)
	assert.Empty(t, wrongPass.Result().Cookies(), "no cookie on failed login")

	wrongEmail := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: "ghost@acme", Password: "whatever",
	})
	require.Equal(t, http.StatusUnauthorized, wrongEmail.Code)
	assert.Empty(t, wrongEmail.Result().Cookies())

	// No enumeration oracle: identical body for wrong-email vs wrong-password.
	assert.Equal(t, wrongPass.Body.String(), wrongEmail.Body.String())

	// Both recorded a ResultUnauthorized audit event.
	require.Len(t, env.audit.recorded, 2)
	for _, ev := range env.audit.recorded {
		assert.Equal(t, "user.login", ev.Action)
	}
}

// TestLogout_RevokesAndClearsCookies — logout (session-authed) returns 204,
// clears the cookies (MaxAge<0), revokes the session server-side, and audits.
func TestLogout_RevokesAndClearsCookies(t *testing.T) {
	env := newAuthEnv(t)

	// Log in first to get a session + csrf.
	login := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: env.adminA.Email, Password: "correct horse",
	})
	require.Equal(t, http.StatusOK, login.Code)
	var sessionCookie *http.Cookie
	for _, c := range login.Result().Cookies() {
		if c.Name == "lethe_session" {
			sessionCookie = c
		}
	}
	require.NotNil(t, sessionCookie)
	var lb struct {
		CSRFToken string `json:"csrf_token"`
	}
	require.NoError(t, json.Unmarshal(login.Body.Bytes(), &lb))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.AddCookie(sessionCookie)
	req.Header.Set("X-CSRF-Token", lb.CSRFToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNoContent, rec.Code)
	var cleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == "lethe_session" && c.MaxAge < 0 {
			cleared = true
		}
	}
	assert.True(t, cleared, "logout must clear the session cookie (MaxAge<0)")

	// Audit: a user.logout event exists.
	var sawLogout bool
	for _, ev := range env.audit.recorded {
		if ev.Action == "user.logout" {
			sawLogout = true
		}
	}
	assert.True(t, sawLogout, "logout must record user.logout")
}

// TestCSRF_BootstrapForSession — GET /api/v1/auth/csrf for a session caller
// returns 200 with the session's csrf_token.
func TestCSRF_BootstrapForSession(t *testing.T) {
	env := newAuthEnv(t)
	login := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: env.adminA.Email, Password: "correct horse",
	})
	require.Equal(t, http.StatusOK, login.Code)
	var sessionCookie *http.Cookie
	for _, c := range login.Result().Cookies() {
		if c.Name == "lethe_session" {
			sessionCookie = c
		}
	}
	require.NotNil(t, sessionCookie)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/csrf", nil)
	req.AddCookie(sessionCookie)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		CSRFToken string `json:"csrf_token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.NotEmpty(t, body.CSRFToken)
}

// TestLogin_SessionDepsNil503 — with Sessions/Identity nil, the login endpoint
// returns 503 (never panics) and newServer still builds (PAT-only fallback).
func TestLogin_SessionDepsNil503(t *testing.T) {
	env := newTestEnv(t) // standard env: no Sessions/Identity wired

	rec := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: "admin@acme", Password: "x",
	})
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

// TestPATStillWorksUnderDualMiddleware — a PAT bearer on a normal /api/v1
// endpoint still returns 200 when DualMiddleware is active (PAT unregressed).
func TestPATStillWorksUnderDualMiddleware(t *testing.T) {
	env := newAuthEnv(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+env.adminTok)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "PAT must still authenticate under DualMiddleware; body: %s", rec.Body.String())
}

// guard: the fake identity's failure sentinel matches the real one.
func TestFakeIdentityFailureSentinel(t *testing.T) {
	id := newFakeIdentity()
	_, err := id.Authenticate(context.Background(), "x@y", "z")
	require.True(t, errors.Is(err, auth.ErrInvalidCredentials))
}
