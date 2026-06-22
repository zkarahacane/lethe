package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// seedSession inserts a live (un-revoked) session row for userID/tenantID into
// the auth env's fake session store and returns its id. It mirrors what
// SessionService.Issue would persist, so a rotation test can assert the row was
// revoked afterwards.
func seedSession(t *testing.T, env *authEnv, userID, tenantID string) string {
	t.Helper()
	now := time.Now()
	id := "seed-session-" + userID
	_, err := env.store.Create(context.Background(), tenancy.Session{
		ID:                id,
		UserID:            userID,
		TenantID:          tenantID,
		CSRFToken:         "seed-csrf-" + userID,
		IdleExpiresAt:     now.Add(30 * time.Minute),
		AbsoluteExpiresAt: now.Add(12 * time.Hour),
	})
	require.NoError(t, err)
	return id
}

// sessionRevoked reports whether the seeded session row now carries a non-nil
// revoked_at (i.e. RevokeAllForUser killed it).
func sessionRevoked(env *authEnv, id string) bool {
	s, ok, _ := env.store.GetByID(context.Background(), id)
	return ok && s.RevokedAt != nil
}

// --- CR-01: role change revokes the target's sessions ----------------------

// TestPatchUserRole_RevokesTargetSessions proves that changing a user's role
// (a privilege change) revokes every live session of that target so the new role
// is enforced immediately and any pre-change session is killed.
func TestPatchUserRole_RevokesTargetSessions(t *testing.T) {
	env := newAuthEnv(t)

	// memberA has a live session; promote them to admin.
	sid := seedSession(t, env, env.memberA.ID, env.tenantA.ID)
	require.False(t, sessionRevoked(env, sid), "precondition: session is live")

	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.memberA.ID, env.adminTok,
		map[string]any{"role": "admin"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, sessionRevoked(env, sid),
		"a role change must revoke the target's existing sessions (CR-01)")
}

// TestPatchUserRole_NoChangeDoesNotRevoke proves an idempotent same-role PATCH
// does NOT revoke sessions (no privilege change ⇒ no rotation).
func TestPatchUserRole_NoChangeDoesNotRevoke(t *testing.T) {
	env := newAuthEnv(t)

	// memberA stays "member"; their session must survive a no-op PATCH.
	sid := seedSession(t, env, env.memberA.ID, env.tenantA.ID)

	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.memberA.ID, env.adminTok,
		map[string]any{"role": "member"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.False(t, sessionRevoked(env, sid),
		"an unchanged role must NOT revoke the target's sessions")
}

// TestPatchUserRole_DemotionRevokesSessions proves the demotion direction also
// kills the target's sessions — the out-of-band revocation intent the operator
// expects ("I changed their role; their access is now what I set").
func TestPatchUserRole_DemotionRevokesSessions(t *testing.T) {
	env := newAuthEnv(t)
	ctx := context.Background()

	// Two admins so adminA can demote the other (last-admin guard does not fire).
	// The per-tenant admin count is membership-based (TEN-05), so promote the
	// membership role too.
	require.NoError(t, env.users.SetRole(ctx, env.memberA.ID, "admin"))
	env.memberships.setRole(env.memberA.ID, env.tenantA.ID, "admin")
	sid := seedSession(t, env, env.memberA.ID, env.tenantA.ID)

	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.memberA.ID, env.adminTok,
		map[string]any{"role": "member"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, sessionRevoked(env, sid),
		"a demotion must revoke the target's existing sessions (CR-01)")
}

// --- CR-02: invite→set-password revokes prior sessions ---------------------

// TestAcceptInvite_WithPasswordRevokesSessions proves that setting a password
// during invite redemption rotates (revokes) every pre-existing session of the
// user — a password set/reset is a credential rotation (CR-02).
func TestAcceptInvite_WithPasswordRevokesSessions(t *testing.T) {
	env := newAuthEnv(t)

	// Wire the set-password plane (hasher) onto the already-built auth env's deps
	// by re-using the standard set-password env: invite a member, seed them a live
	// session, then redeem WITH a password and assert the session was revoked.
	rawToken, inviteeID := inviteAndGetTokenAuth(t, env)
	sid := seedSession(t, env, inviteeID, env.tenantA.ID)
	require.False(t, sessionRevoked(env, sid), "precondition: invitee session is live")

	rec := env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken, "password": "correct horse battery staple"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.True(t, sessionRevoked(env, sid),
		"a password set during invite redemption must revoke the user's existing sessions (CR-02)")
}

// inviteAndGetTokenAuth invites a member through the auth env and returns
// (rawToken, inviteeID). It mirrors inviteAndGetToken but operates on *authEnv.
func inviteAndGetTokenAuth(t *testing.T, env *authEnv) (string, string) {
	t.Helper()
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "rotate-invitee@acme", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	resp := decodeBody[map[string]any](t, rec)
	return resp["invite_token"].(string), resp["id"].(string)
}
