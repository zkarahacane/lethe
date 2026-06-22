package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// hasSessionCookie reports whether the response set a lethe_session cookie.
func hasSessionCookie(rec *httptest.ResponseRecorder) bool {
	for _, c := range rec.Result().Cookies() {
		if c.Name == "lethe_session" {
			return true
		}
	}
	return false
}

// TestLogin_PendingUserDenied proves login is refused (uniform 401, no cookie)
// for a user whose status is "pending" even when the password is correct — the
// invite-acceptance gate cannot be bypassed by logging straight in (WR-02).
func TestLogin_PendingUserDenied(t *testing.T) {
	env := newAuthEnv(t)
	ctx := context.Background()

	// A pending user in tenant A with a valid password registered in the provider.
	pending, err := env.users.Create(ctx, tenancy.User{
		TenantID: env.tenantA.ID, Email: "pending@acme", Role: "member", Status: "pending",
	})
	require.NoError(t, err)
	env.identity.add(env.tenantA.ID, pending.Email, "correct horse", pending.ID)

	rec := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: pending.Email, Password: "correct horse",
	})

	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	assert.False(t, hasSessionCookie(rec), "no session cookie may be minted for a pending user")

	// The real reason is audited server-side (ResultUnauthorized) for detection.
	require.NotEmpty(t, env.audit.recorded)
	assert.Equal(t, "user.login", env.audit.recorded[len(env.audit.recorded)-1].Action)
}

// TestLogin_SuspendedTenantNoLongerBlocksLoginItself documents the AUTH-16/17
// contract change: login is now a GLOBAL-identity action (email+password, no
// tenant slug), and the session's active tenant is resolved INSIDE Sessions.Issue
// (which does not surface the resolved tenant's status). So the per-LOGIN
// suspended-org refusal is GONE — login of an active user succeeds even when their
// (resolved) org is suspended. The suspended-org guarantee is NOT dropped: it
// moves to the authenticated requests that follow, where the DualMiddleware
// PrincipalResolver + the Phase-16 suspended-tenant handler guards refuse a
// suspended org on every subsequent call (see the suspended_org_*_403 cases in
// the letheignore/freeze RBAC tests). A fresh cookie alone grants no access to a
// suspended org. The non-active-USER gate (WR-02) is unaffected (see
// TestLogin_PendingUserDenied).
func TestLogin_SuspendedTenantNoLongerBlocksLoginItself(t *testing.T) {
	env := newAuthEnv(t)

	// adminA has a valid credential (seeded by newAuthEnv); suspend their org.
	suspend(t, env.testEnv, env.tenantA.ID)

	rec := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: env.adminA.Email, Password: "correct horse",
	})

	// Login itself succeeds for an ACTIVE user — the suspended-org check is no
	// longer on the login path (it now lives on subsequent authenticated requests).
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, hasSessionCookie(rec), "an active user logs in; org-suspension is enforced on subsequent requests")
}

// TestLogin_ActiveUserActiveTenantStillSucceeds is the control: the status gate
// does not regress the happy path — an active user in an active org logs in.
func TestLogin_ActiveUserActiveTenantStillSucceeds(t *testing.T) {
	env := newAuthEnv(t)

	rec := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: env.adminA.Email, Password: "correct horse",
	})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, hasSessionCookie(rec), "an active user in an active org must still get a session")
}
