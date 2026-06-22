package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// switchEnv extends the auth env with a SECOND tenant adminA is a member of, so
// the in-app switch (T1 -> T2) is exercisable end to end over the REAL
// DualMiddleware + a REAL session. It wires the membership across every fake the
// flow consults: env.memberships (the GetRole + /me list), princ.roles (the
// middleware's active-tenant Principal resolver), and activeTenant.memberships
// (issuance resolution).
type switchEnv struct {
	*authEnv
	tenantBID string // the second tenant adminA can switch into
}

func newSwitchEnv(t *testing.T) *switchEnv {
	t.Helper()
	env := newAuthEnv(t)

	// adminA is already an admin in tenant A (seeded by newAuthEnv). Make them a
	// MEMBER of tenant B as well, across every fake the switch + follow-up consult.
	env.memberships.add(env.adminA.ID, tenancy.TenantMembership{
		TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member",
	})
	env.princ.roles[env.adminA.ID+"\x00"+env.tenantB.ID] = "member"
	env.activeTenant.memberships[env.adminA.ID] = []string{env.tenantA.ID, env.tenantB.ID}

	return &switchEnv{authEnv: env, tenantBID: env.tenantB.ID}
}

// login signs adminA in and returns the session cookie + the csrf token the
// double-submit gate requires on unsafe methods.
func (e *switchEnv) login(t *testing.T) (*http.Cookie, string) {
	t.Helper()
	rec := postJSON(t, e.handler, "/api/v1/auth/login", loginBody{
		Email: e.adminA.Email, Password: "correct horse",
	})
	require.Equal(t, http.StatusOK, rec.Code, "login: %s", rec.Body.String())
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "lethe_session" {
			cookie = c
		}
	}
	require.NotNil(t, cookie, "login must set a session cookie")
	var body struct {
		CSRFToken string `json:"csrf_token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotEmpty(t, body.CSRFToken)
	return cookie, body.CSRFToken
}

// switchReq issues POST /api/v1/me/active-tenant with the given session cookie,
// csrf header, and body. An empty csrf omits the header (to exercise the gate).
func (e *switchEnv) switchReq(t *testing.T, cookie *http.Cookie, csrf string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/me/active-tenant", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

// meReq issues GET /api/v1/me with the given session cookie (safe method, no CSRF).
func (e *switchEnv) meReq(t *testing.T, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

// TestSwitchActiveTenant_HappyPath — a member of T2 switches T1 -> T2: 200 with
// active_tenant_id == T2, and a follow-up GET /me on the SAME session reports the
// new active tenant (TEN-04: the session row was mutated, scoping subsequent
// requests).
func TestSwitchActiveTenant_HappyPath(t *testing.T) {
	env := newSwitchEnv(t)
	cookie, csrf := env.login(t)

	// Precondition: the active tenant starts as T1 (adminA's default).
	pre := decodeBody[meResponse](t, env.meReq(t, cookie))
	require.Equal(t, env.tenantA.ID, pre.ActiveTenantID, "precondition: active tenant is T1")

	rec := env.switchReq(t, cookie, csrf, switchActiveTenantRequest{TenantID: env.tenantBID})
	require.Equal(t, http.StatusOK, rec.Code, "switch body: %s", rec.Body.String())

	got := decodeBody[meResponse](t, rec)
	assert.Equal(t, env.tenantBID, got.ActiveTenantID, "switch response active_tenant_id == T2")
	// The refreshed-identity body reflects the membership role in the new tenant.
	assert.Equal(t, "member", got.User.Role, "role tracks the new active tenant (member in T2)")

	// Follow-up /me on the SAME session: the active tenant is now T2 (the session
	// row was mutated, so the middleware resolves T2 for subsequent requests).
	post := decodeBody[meResponse](t, env.meReq(t, cookie))
	assert.Equal(t, env.tenantBID, post.ActiveTenantID, "subsequent requests scope to the new active tenant (TEN-04)")
	assert.Equal(t, "member", post.User.Role, "subsequent role is the membership role in T2")
}

// TestSwitchActiveTenant_NonMember404Unchanged — switching to a tenant the user
// is NOT a member of is refused with 404 (the cross-tenant no-oracle status), and
// the session's active tenant is UNCHANGED.
func TestSwitchActiveTenant_NonMember404Unchanged(t *testing.T) {
	env := newSwitchEnv(t)
	cookie, csrf := env.login(t)

	// A tenant adminA does not belong to.
	ctx := context.Background()
	stranger, err := env.tenants.Create(ctx, tenancy.Tenant{Slug: "stranger", Name: "Stranger"})
	require.NoError(t, err)

	rec := env.switchReq(t, cookie, csrf, switchActiveTenantRequest{TenantID: stranger.ID})
	require.Equal(t, http.StatusNotFound, rec.Code, "non-member switch must be 404 (no oracle); body: %s", rec.Body.String())

	// The active tenant is unchanged (still T1).
	post := decodeBody[meResponse](t, env.meReq(t, cookie))
	assert.Equal(t, env.tenantA.ID, post.ActiveTenantID, "a refused switch must NOT change the active tenant")
}

// TestSwitchActiveTenant_MissingCSRF403 — the unsafe POST without a matching
// X-CSRF-Token is 403 (the DualMiddleware CSRF gate runs before the handler) and
// the active tenant is unchanged.
func TestSwitchActiveTenant_MissingCSRF403(t *testing.T) {
	env := newSwitchEnv(t)
	cookie, _ := env.login(t)

	rec := env.switchReq(t, cookie, "" /* no csrf header */, switchActiveTenantRequest{TenantID: env.tenantBID})
	require.Equal(t, http.StatusForbidden, rec.Code, "missing CSRF must be 403; body: %s", rec.Body.String())

	post := decodeBody[meResponse](t, env.meReq(t, cookie))
	assert.Equal(t, env.tenantA.ID, post.ActiveTenantID, "a CSRF-rejected switch must NOT change the active tenant")
}

// TestSwitchActiveTenant_PATCallerRefused — a PAT-authenticated caller cannot
// switch tenants (AUTH-20): a PAT carries no session, so the handler refuses with
// 403 and the active tenant is never touched.
func TestSwitchActiveTenant_PATCallerRefused(t *testing.T) {
	env := newSwitchEnv(t)

	// A PAT is CSRF-exempt under DualMiddleware, so it reaches the handler; the
	// handler's own PAT-refusal (SessionAuth == false / Token != nil) is what
	// blocks it.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/me/active-tenant",
		strings.NewReader(`{"tenant_id":"`+env.tenantBID+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+env.adminTok)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code, "a PAT must not switch tenants (AUTH-20); body: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "personal access token")
}

// TestSwitchActiveTenant_EmptyTenantID400 — a missing/empty tenant_id is a 400.
func TestSwitchActiveTenant_EmptyTenantID400(t *testing.T) {
	env := newSwitchEnv(t)
	cookie, csrf := env.login(t)

	rec := env.switchReq(t, cookie, csrf, switchActiveTenantRequest{TenantID: ""})
	require.Equal(t, http.StatusBadRequest, rec.Code, "empty tenant_id must be 400; body: %s", rec.Body.String())
}

// TestSwitchActiveTenant_AuditsSwitchAndRefusal — a successful switch records a
// user.switch_tenant ResultOK; a non-member refusal records a denied event. The
// switch endpoint is never silent (T-21-12).
func TestSwitchActiveTenant_AuditsSwitchAndRefusal(t *testing.T) {
	env := newSwitchEnv(t)
	cookie, csrf := env.login(t)

	// Successful switch.
	rec := env.switchReq(t, cookie, csrf, switchActiveTenantRequest{TenantID: env.tenantBID})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Non-member refusal.
	ctx := context.Background()
	stranger, err := env.tenants.Create(ctx, tenancy.Tenant{Slug: "stranger2", Name: "Stranger2"})
	require.NoError(t, err)
	rec = env.switchReq(t, cookie, csrf, switchActiveTenantRequest{TenantID: stranger.ID})
	require.Equal(t, http.StatusNotFound, rec.Code)

	var sawOK, sawDenied bool
	for _, ev := range env.audit.recorded {
		if ev.Action != "user.switch_tenant" {
			continue
		}
		switch ev.Result {
		case "ok":
			sawOK = true
		case "denied":
			sawDenied = true
		}
	}
	assert.True(t, sawOK, "a successful switch must record user.switch_tenant ok")
	assert.True(t, sawDenied, "a refused switch must record user.switch_tenant denied")
}
