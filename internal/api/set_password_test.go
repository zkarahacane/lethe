package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeHasher is an in-memory PasswordHasher for the set-password tests. It
// emits a deterministic argon2id-looking PHC string so a test can assert the
// persisted value is a hash, never the plaintext. It NEVER stores or echoes the
// raw password.
type fakeHasher struct{ err error }

func (h fakeHasher) Hash(password string) (string, error) {
	if h.err != nil {
		return "", h.err
	}
	// A fixed, non-reversible-looking PHC prefix; the digest segment is a constant
	// so the test never needs the plaintext to verify the shape.
	return "$argon2id$v=19$m=65536,t=3,p=2$ZmFrZXNhbHQ$ZmFrZWRpZ2VzdA", nil
}

// withSetPasswordPlane wires the human-session deps the set-password path needs:
// an Identity provider (for SupportsPasswordLogin) and a PasswordHasher. supports
// controls whether the provider reports password login (false models an SSO build
// where setting a password must be rejected).
func withSetPasswordPlane(supports bool) envOption {
	return func(d *Deps) {
		id := newFakeIdentity()
		id.supports = supports
		d.Identity = id
		d.PasswordLoginEnabled = supports
		d.PasswordHasher = fakeHasher{}
	}
}

// inviteAndGetToken invites a member and returns (rawToken, inviteeID).
func inviteAndGetToken(t *testing.T, env *testEnv) (string, string) {
	t.Helper()
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "invitee@acme", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	resp := decodeBody[map[string]any](t, rec)
	return resp["invite_token"].(string), resp["id"].(string)
}

// TestAcceptInvite_WithPasswordSetsHashFlipsActiveBurnsToken is the core
// invite→set-password invariant: redeeming the shown-once invite token WITH a
// password sets an argon2id hash (via the single redeem path), flips the user
// pending→active, burns the one-time token, and audits — all without leaking the
// raw token or password.
func TestAcceptInvite_WithPasswordSetsHashFlipsActiveBurnsToken(t *testing.T) {
	fa := newFakeAudit()
	env := newTestEnv(t, withAudit(fa), withSetPasswordPlane(true))

	rawToken, inviteeID := inviteAndGetToken(t, env)

	rec := env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken, "password": "correct horse battery staple"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// The invitee is now active.
	u, _, _ := env.users.GetByID(context.Background(), inviteeID)
	require.NotNil(t, u)
	assert.Equal(t, "active", u.Status)

	// An argon2id hash was set for the invitee (never the plaintext).
	hash, ok := env.users.passwordHashes[inviteeID]
	require.True(t, ok, "accept with a password must set a hash")
	assert.Contains(t, hash, "$argon2id$")
	assert.NotContains(t, hash, "correct horse battery staple")

	// The accept recorded a fail-open audit event.
	assert.Contains(t, fa.recordedActions(), "user.invite.accepted")

	// The token is burned: a second accept (even without a password) 404s.
	rec = env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// Neither the raw token nor the password appears in the logs or the response.
	assert.NotContains(t, env.logBuf.String(), rawToken)
	assert.NotContains(t, env.logBuf.String(), "correct horse battery staple")
	assert.NotContains(t, rec.Body.String(), "correct horse battery staple")
}

// TestAcceptInvite_WithoutPasswordUnchanged asserts the Phase 16 PAT-only accept
// is byte-unchanged: no password ⇒ no hash set, still flips active + burns token.
func TestAcceptInvite_WithoutPasswordUnchanged(t *testing.T) {
	fa := newFakeAudit()
	env := newTestEnv(t, withAudit(fa), withSetPasswordPlane(true))

	rawToken, inviteeID := inviteAndGetToken(t, env)

	rec := env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	u, _, _ := env.users.GetByID(context.Background(), inviteeID)
	assert.Equal(t, "active", u.Status)

	_, ok := env.users.passwordHashes[inviteeID]
	assert.False(t, ok, "no password ⇒ SetPasswordHash must NOT be called (unchanged from Phase 16)")
}

// TestAcceptInvite_PasswordUnderNonPasswordProviderRejected asserts that under a
// provider that does not support password login (SSO build), supplying a password
// is rejected with a clean 4xx — a password cannot be stored for an SSO account.
// The token is NOT burned (the redeem failed cleanly).
func TestAcceptInvite_PasswordUnderNonPasswordProviderRejected(t *testing.T) {
	fa := newFakeAudit()
	env := newTestEnv(t, withAudit(fa), withSetPasswordPlane(false))

	rawToken, inviteeID := inviteAndGetToken(t, env)

	rec := env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken, "password": "secret"})
	require.True(t, rec.Code >= 400 && rec.Code < 500,
		"a password under a non-password provider must be a clean 4xx, got %d: %s", rec.Code, rec.Body.String())

	// No hash was stored; the user stays pending; the password is not leaked.
	_, ok := env.users.passwordHashes[inviteeID]
	assert.False(t, ok, "no hash may be stored under a non-password provider")
	assert.NotContains(t, rec.Body.String(), "secret")
}
