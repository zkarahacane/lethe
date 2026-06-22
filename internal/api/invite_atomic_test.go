package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeInviteRedeemer is an in-memory InviteRedeemer that mirrors the real
// tenancy.InviteRepo transaction semantics over the api fakes: it applies the
// set-hash + activate + burn writes ATOMICALLY. The failBurn toggle simulates a
// DB hiccup on the token-burn step; when set, RedeemInvite returns an error and
// applies NONE of the writes (the all-or-nothing guarantee a single tx gives),
// proving WR-01 — a partial failure never leaves the token consumed while the
// user is active/has a password.
type fakeInviteRedeemer struct {
	users    *fakeUsers
	tokens   *fakeTokens
	failBurn bool
}

func (f *fakeInviteRedeemer) RedeemInvite(ctx context.Context, userID string, passwordHash *string, tokenID string) error {
	// Simulate the burn failing INSIDE the transaction: nothing is committed, so we
	// apply no writes at all and return the error (the real tx rolls back).
	if f.failBurn {
		return errors.New("tenancy: redeem invite: burn token: simulated db hiccup")
	}
	// Happy path: apply all three writes (the tx commits as a unit).
	if passwordHash != nil {
		_ = f.users.SetPasswordHash(ctx, userID, *passwordHash)
	}
	_ = f.users.SetStatus(ctx, userID, "active")
	_ = f.tokens.Delete(ctx, tokenID)
	return nil
}

// withInviteRedeem wires an atomic InviteRedeemer into the test Deps.
func withInviteRedeem(r InviteRedeemer) envOption {
	return func(d *Deps) { d.InviteRedeem = r }
}

// TestAcceptInvite_PartialFailureLeavesTokenUnburned proves the WR-01 invariant:
// when the redeem's burn step fails, the WHOLE redeem is rolled back — the
// single-use token is NOT consumed, the user is NOT activated, and no password is
// set. The accept returns an error status, and a retry with the SAME token can
// still succeed once the transient failure clears.
func TestAcceptInvite_PartialFailureLeavesTokenUnburned(t *testing.T) {
	fa := newFakeAudit()
	redeemer := &fakeInviteRedeemer{failBurn: true}
	env := newTestEnv(t, withAudit(fa), withSetPasswordPlane(true), withInviteRedeem(redeemer))
	redeemer.users = env.users
	redeemer.tokens = env.tokens

	rawToken, inviteeID := inviteAndGetToken(t, env)

	// First accept: the burn fails inside the redeem → atomic rollback.
	rec := env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken, "password": "correct horse battery staple"})
	require.GreaterOrEqual(t, rec.Code, 500, "a redeem failure must surface as a 5xx, got: %s", rec.Body.String())

	// Nothing was applied: the user is still pending, no hash was set...
	u, _, _ := env.users.GetByID(context.Background(), inviteeID)
	require.NotNil(t, u)
	assert.Equal(t, "pending", u.Status, "a failed redeem must NOT activate the user")
	_, hashed := env.users.passwordHashes[inviteeID]
	assert.False(t, hashed, "a failed redeem must NOT set a password")

	// ...and crucially the one-time token is NOT burned: a retry can succeed.
	redeemer.failBurn = false
	rec = env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken, "password": "correct horse battery staple"})
	require.Equal(t, http.StatusOK, rec.Code, "the token must still be redeemable after a rolled-back redeem: %s", rec.Body.String())

	u, _, _ = env.users.GetByID(context.Background(), inviteeID)
	assert.Equal(t, "active", u.Status, "the retried redeem activates the user")
	_, hashed = env.users.passwordHashes[inviteeID]
	assert.True(t, hashed, "the retried redeem sets the password")
}

// TestAcceptInvite_AtomicRedeemHappyPath proves the atomic redeemer path (when
// wired) sets the hash, activates the user, and burns the token — equivalent to
// the legacy sequence, but as one transaction.
func TestAcceptInvite_AtomicRedeemHappyPath(t *testing.T) {
	fa := newFakeAudit()
	redeemer := &fakeInviteRedeemer{}
	env := newTestEnv(t, withAudit(fa), withSetPasswordPlane(true), withInviteRedeem(redeemer))
	redeemer.users = env.users
	redeemer.tokens = env.tokens

	rawToken, inviteeID := inviteAndGetToken(t, env)

	rec := env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken, "password": "correct horse battery staple"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	u, _, _ := env.users.GetByID(context.Background(), inviteeID)
	assert.Equal(t, "active", u.Status)
	hash, hashed := env.users.passwordHashes[inviteeID]
	assert.True(t, hashed)
	assert.Contains(t, hash, "$argon2id$")

	// Token burned: a second accept 404s.
	rec = env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	assert.Contains(t, fa.recordedActions(), "user.invite.accepted")
}
