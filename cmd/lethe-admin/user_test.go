package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// TestUserCreate_WithPasswordSetsArgon2idHash is the core bootstrap invariant:
// `user create --password` hashes the plaintext with the local-password provider
// and persists an argon2id PHC hash via SetPasswordHash. The created-user line is
// still printed (id present), exit is 0, and — critically — the RAW password
// NEVER appears on stdout or stderr (T-19-05-PW: hashed before persist, never
// echoed/logged), and the persisted value is a "$argon2id$"-prefixed hash, not
// the plaintext.
func TestUserCreate_WithPasswordSetsArgon2idHash(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	const pw = "correct horse battery staple"
	code, out, errb := runArgs(t, "user", "create", "--tenant", "acme",
		"--email", "boss@acme", "--password", pw)
	require.Equal(t, 0, code, "stderr: %s", errb)

	// The created-user line is unchanged (prints the id).
	require.Contains(t, out, "created user usr-1")
	require.Contains(t, out, "boss@acme")

	// The raw password must NEVER appear on stdout or stderr.
	require.NotContains(t, out, pw, "raw password must never be echoed to stdout")
	require.NotContains(t, errb, pw, "raw password must never be echoed to stderr")

	// SetPasswordHash was called with an argon2id PHC hash for the created user.
	require.Len(t, f.users, 1)
	hash, ok := f.passwordHashes[f.users[0].ID]
	require.True(t, ok, "SetPasswordHash must be called for the created user")
	require.True(t, strings.HasPrefix(hash, "$argon2id$"),
		"persisted password_hash must be an argon2id PHC string, got %q", hash)
	require.NotEqual(t, pw, hash, "the plaintext password must NOT be persisted")
	require.NotContains(t, hash, pw, "the plaintext must not be embedded in the hash")
}

// TestUserCreate_WithoutPasswordLeavesHashUnset asserts the no-password path is
// byte-unchanged from before: a PAT-only user is created with NO SetPasswordHash
// call, so password_hash stays NULL (the user has no local password).
func TestUserCreate_WithoutPasswordLeavesHashUnset(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	code, out, _ := runArgs(t, "user", "create", "--tenant", "acme", "--email", "patonly@acme")
	require.Equal(t, 0, code)
	require.Contains(t, out, "created user usr-1")

	require.Len(t, f.users, 1)
	_, ok := f.passwordHashes[f.users[0].ID]
	require.False(t, ok, "no --password ⇒ SetPasswordHash must NOT be called (NULL hash preserved)")
}

// TestUserCreate_EmptyPasswordFlagLeavesHashUnset asserts that an explicitly
// empty --password "" is treated as "no password" (NULL hash), not an attempt to
// hash the empty string — the flag is a presence switch.
func TestUserCreate_EmptyPasswordFlagLeavesHashUnset(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	code, _, _ := runArgs(t, "user", "create", "--tenant", "acme", "--email", "x@acme", "--password", "")
	require.Equal(t, 0, code)
	require.Len(t, f.users, 1)
	_, ok := f.passwordHashes[f.users[0].ID]
	require.False(t, ok, "an empty --password must not set a hash")
}

// TestUserCreate_WithPasswordRevokesSessions asserts the CR-02 credential-
// rotation invariant for the CLI reset path: `user create --password` revokes the
// user's existing sessions after persisting the hash (a reset must not leave a
// phished session live). The no-password path must NOT revoke.
func TestUserCreate_WithPasswordRevokesSessions(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	code, _, errb := runArgs(t, "user", "create", "--tenant", "acme",
		"--email", "boss@acme", "--password", "correct horse battery staple")
	require.Equal(t, 0, code, "stderr: %s", errb)

	require.Len(t, f.users, 1)
	assert.Equal(t, 1, f.revokedSessions[f.users[0].ID],
		"setting a password must revoke the user's existing sessions (CR-02)")
}

// TestUserCreate_WithoutPasswordDoesNotRevokeSessions asserts the no-password
// create path leaves sessions untouched (no rotation when no credential changes).
func TestUserCreate_WithoutPasswordDoesNotRevokeSessions(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	code, _, _ := runArgs(t, "user", "create", "--tenant", "acme", "--email", "patonly@acme")
	require.Equal(t, 0, code)

	require.Len(t, f.users, 1)
	assert.Equal(t, 0, f.revokedSessions[f.users[0].ID],
		"a no-password create must NOT revoke sessions")
}

// TestUserCreate_UnknownEmailAttachesMembershipAndDefaultTenant is the seed-gap
// fix (T-22-10-NOMEMBER): creating an UNKNOWN email yields a global user whose
// DefaultTenantID == the target tenant AND a user_tenants membership
// {user, tenant, role}. With both present the Phase-21 email-only login resolves
// an active tenant instead of ErrNoMembership — the created user is LOGINNABLE.
func TestUserCreate_UnknownEmailAttachesMembershipAndDefaultTenant(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	code, out, errb := runArgs(t, "user", "create", "--tenant", "acme",
		"--email", "boss@acme", "--role", "admin")
	require.Equal(t, 0, code, "stderr: %s", errb)
	require.Contains(t, out, "created user usr-1")
	require.Contains(t, out, "role=admin")

	// Exactly one users row, with DefaultTenantID == the target tenant id.
	require.Len(t, f.users, 1)
	assert.Equal(t, "ten-1", f.users[0].TenantID, "legacy tenant_id still populated")
	assert.Equal(t, "ten-1", f.users[0].DefaultTenantID,
		"a created user must have its default tenant set (loginnable)")

	// A membership {user, tenant, role} was attached.
	require.Len(t, f.memberships, 1, "create must attach exactly one membership")
	assert.Equal(t, f.users[0].ID, f.memberships[0].UserID)
	assert.Equal(t, "ten-1", f.memberships[0].TenantID)
	assert.Equal(t, "admin", f.memberships[0].Role,
		"the membership role reflects --role")
}

// TestUserCreate_KnownEmailAttachesSecondMembership is the one-identity-many-
// memberships invariant (T-22-11-DUPID): creating an already-existing email under
// a SECOND tenant attaches a SECOND membership to the existing GLOBAL identity —
// it does NOT insert a second users row, and the FIRST membership stays intact.
func TestUserCreate_KnownEmailAttachesSecondMembership(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "beta", "--name", "Beta")

	// First create under acme (admin).
	code, _, errb := runArgs(t, "user", "create", "--tenant", "acme",
		"--email", "shared@x", "--role", "admin")
	require.Equal(t, 0, code, "stderr: %s", errb)
	require.Len(t, f.users, 1)
	firstID := f.users[0].ID
	require.Equal(t, "ten-1", f.users[0].DefaultTenantID)

	// Second create with the SAME email under beta (member).
	code, out, errb := runArgs(t, "user", "create", "--tenant", "beta",
		"--email", "shared@x", "--role", "member")
	require.Equal(t, 0, code, "stderr: %s", errb)
	require.Contains(t, out, "created user "+firstID,
		"a known email reuses the existing identity (no new users row)")

	// No second users row — still exactly one global identity.
	require.Len(t, f.users, 1, "a known email must NOT create a second users row")
	// Default tenant is left as-is when already set (not overwritten to beta).
	assert.Equal(t, "ten-1", f.users[0].DefaultTenantID,
		"an already-set default tenant must NOT be overwritten")

	// Two memberships now exist for the one identity: {acme, admin} + {beta, member}.
	require.Len(t, f.memberships, 2, "a second membership must be attached")
	roles := map[string]string{}
	for _, m := range f.memberships {
		require.Equal(t, firstID, m.UserID, "both memberships belong to the one identity")
		roles[m.TenantID] = m.Role
	}
	assert.Equal(t, "admin", roles["ten-1"], "the first membership stays intact (admin in acme)")
	assert.Equal(t, "member", roles["ten-2"], "the second membership is member in beta")
}

// TestUserCreate_KnownEmailWithoutDefaultSetsDefault asserts that when a known
// identity has NO default tenant yet (empty), a re-create under a tenant sets the
// default to that tenant — closing the loginnable gap for a pre-existing
// default-less identity, while never clobbering an already-set default (covered
// above).
func TestUserCreate_KnownEmailWithoutDefaultSetsDefault(t *testing.T) {
	f := newFakeStores()
	defer f.install()()
	_, _, _ = runArgs(t, "tenant", "create", "--slug", "acme", "--name", "Acme")

	// Seed a default-less identity directly (simulating a pre-0009/legacy row).
	f.users = append(f.users, tenancy.User{ID: "usr-legacy", TenantID: "ten-1",
		Email: "legacy@x", Role: "member", DefaultTenantID: ""})

	code, _, errb := runArgs(t, "user", "create", "--tenant", "acme",
		"--email", "legacy@x", "--role", "admin")
	require.Equal(t, 0, code, "stderr: %s", errb)

	require.Len(t, f.users, 1, "no new users row for a known email")
	assert.Equal(t, "ten-1", f.users[0].DefaultTenantID,
		"a default-less known identity gets its default set to the target tenant")
	require.Len(t, f.memberships, 1)
	assert.Equal(t, "usr-legacy", f.memberships[0].UserID)
}
