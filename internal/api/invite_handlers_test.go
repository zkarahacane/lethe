package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// suspend flips a tenant in the fake store to "suspended" so a principal whose
// tenant is that tenant sees p.Tenant.Status == "suspended" (the resolver reads
// the tenant via fakeTenants.GetByID).
func suspend(t *testing.T, env *testEnv, tenantID string) {
	t.Helper()
	ctx := context.Background()
	tn, found, err := env.tenants.GetByID(ctx, tenantID)
	require.NoError(t, err)
	require.True(t, found)
	tn.Status = "suspended"
	_, err = env.tenants.Create(ctx, *tn) // Create upserts by ID in the fake
	require.NoError(t, err)
}

func TestInvite_CreatesPendingUserAndOneTimeToken(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)

	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "invitee@acme", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	resp := decodeBody[map[string]any](t, rec)
	// The one-time invite token is present in the create body.
	rawToken, _ := resp["invite_token"].(string)
	require.NotEmpty(t, rawToken, "create response must carry the one-time invite_token")
	assert.True(t, len(rawToken) > 0)

	// The embedded userDTO shows status:"pending" and no secret-bearing field.
	assert.Equal(t, "pending", resp["status"])
	assert.Equal(t, "invitee@acme", resp["email"])
	for _, banned := range []string{"token_hash", "password", "secret"} {
		_, has := resp[banned]
		assert.False(t, has, "invite response must not carry %q", banned)
	}

	// The raw token never appears in the logs.
	assert.NotContains(t, env.logBuf.String(), rawToken)

	// The invite mutation recorded a fail-open audit event "user.invited" (ok).
	assert.Contains(t, fa.recordedActions(), "user.invited")
}

func TestInvite_Member403(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.memberTok,
		map[string]any{"email": "x@acme"})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestInvite_SuspendedTenant403(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	suspend(t, env, env.tenantA.ID)
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "x@acme"})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "suspended")
}

func TestInvite_BadEmail400(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": ""})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

func TestAcceptInvite_FlipsPendingToActiveAndBurnsToken(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)

	// Invite a member; capture the raw token.
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "invitee@acme", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	resp := decodeBody[map[string]any](t, rec)
	rawToken := resp["invite_token"].(string)
	inviteeID := resp["id"].(string)

	// The invited user is pending in the store.
	u, found, err := env.users.GetByID(context.Background(), inviteeID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "pending", u.Status)

	// Accept with the raw token (authenticated; the admin's PAT is fine — the
	// accept resolves the INVITE token by hash, not the bearer).
	rec = env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// The user is now active.
	u, _, _ = env.users.GetByID(context.Background(), inviteeID)
	assert.Equal(t, "active", u.Status)

	// The accept recorded EXACTLY user.invite.accepted (SC#5).
	assert.Contains(t, fa.recordedActions(), "user.invite.accepted")

	// The token is burned: a second accept with the same token fails (no re-escalate).
	rec = env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken})
	assert.True(t, rec.Code == http.StatusNotFound || rec.Code == http.StatusGone,
		"second accept must fail (token burned), got %d: %s", rec.Code, rec.Body.String())

	// The raw token never appears in the logs.
	assert.NotContains(t, env.logBuf.String(), rawToken)
}

func TestAcceptInvite_UnknownToken404(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	rec := env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": "lethe_nope"})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// TestRecord_FailOpen asserts an audit Record error never fails the mutation: the
// invite still returns 201 even when the audit store errors.
func TestRecord_FailOpen(t *testing.T) {
	fa := newFakeAudit()
	fa.recordErr = errors.New("audit store down")
	env := newAuditEnv(t, fa)

	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "failopen@acme"})
	require.Equal(t, http.StatusCreated, rec.Code, "a failed audit Record must NOT fail the mutation")
	// The failure was logged, not swallowed silently.
	assert.Contains(t, env.logBuf.String(), "audit record failed")
}

// TestMutation_RecordsAudit asserts a representative non-invite mutation
// (token revoke) records its fail-open audit event with the right action.
func TestMutation_RecordsAudit(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)

	// Mint a token for a fresh user, then revoke it. handleCreateUser now ATTACHES
	// the new identity's active-tenant membership (Phase 22, TEN-06), so the user is
	// targetable by the membership-gated handlers (TEN-05) with no manual seed.
	target := decodeBody[userDTO](t, env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
		createUserRequest{Email: "audited@acme", Role: "member"}))
	created := decodeBody[createTokenResponse](t, env.do(t, http.MethodPost, "/api/v1/tokens", env.adminTok,
		createTokenRequest{UserID: target.ID, Name: "ci"}))

	rec := env.do(t, http.MethodDelete, "/api/v1/tokens/"+created.ID, env.adminTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	actions := fa.recordedActions()
	assert.Contains(t, actions, "user.created")
	assert.Contains(t, actions, "token.created")
	assert.Contains(t, actions, "token.revoked")
}

// TestSuspend_BlocksMutationAllowsRead asserts a suspended org blocks a mutation
// (403) while a read stays open (D-12).
func TestSuspend_BlocksMutationAllowsRead(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	suspend(t, env, env.tenantA.ID)

	// Mutation blocked (create user).
	rec := env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
		createUserRequest{Email: "blocked@acme"})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "suspended")

	// Read stays open (list users) so the SPA can render the banner.
	rec = env.do(t, http.MethodGet, "/api/v1/users", env.adminTok, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// ensure the tenancy import is used even if a refactor drops it.
var _ = tenancy.User{}
