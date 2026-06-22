package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// member_attach_test.go — TEN-06: member management is membership-attach on a
// GLOBAL identity. handleCreateUser/handleInvite attach a membership to the
// active tenant; a KNOWN email attaches to the existing identity (no second
// users row), an UNKNOWN email creates a new global user (legacy tenant_id +
// default_tenant_id = active tenant) AND attaches. handleAcceptInvite ensures
// the membership exists on redeem.

// countUsersWithEmail returns how many users rows carry the given email, across
// every tenant — the spoofing guard (T-22-09-DUPID): a known email must NEVER
// produce a second identity.
func countUsersWithEmail(t *testing.T, env *testEnv, email string) int {
	t.Helper()
	env.users.mu.Lock()
	defer env.users.mu.Unlock()
	n := 0
	for _, u := range env.users.data {
		if u.Email == email {
			n++
		}
	}
	return n
}

// --- create user (POST /api/v1/users) ---

func TestCreateUser_UnknownEmail_CreatesGlobalIdentityAndAttachesMembership(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	rec := env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
		createUserRequest{Email: "fresh@acme", Role: "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	got := decodeBody[userDTO](t, rec)

	// A new global identity exists, with legacy tenant_id AND default_tenant_id set
	// to the active tenant.
	assert.Equal(t, env.tenantA.ID, got.TenantID)
	assert.Equal(t, "fresh@acme", got.Email)
	assert.Equal(t, "member", got.Role, "response role is the attached membership role")
	stored, found, err := env.users.GetByID(ctx, got.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, env.tenantA.ID, stored.TenantID, "legacy tenant_id satisfies NOT NULL")
	assert.Equal(t, env.tenantA.ID, stored.DefaultTenantID, "default_tenant_id = active tenant")

	// The membership was attached in the active tenant with the requested role.
	role, member, err := env.memberships.GetRole(ctx, got.ID, env.tenantA.ID)
	require.NoError(t, err)
	require.True(t, member, "a membership must be attached for the created identity")
	assert.Equal(t, "member", role)

	// The new identity is now targetable WITHOUT a manual membership seed (the
	// whole point of the attach).
	rec = env.do(t, http.MethodGet, "/api/v1/users/"+got.ID, env.adminTok, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestCreateUser_KnownEmail_AttachesToExistingIdentityNoSecondRow(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// adminB is a global identity in tenant B. Adding them by email to tenant A
	// must attach a membership to the SAME identity, not create a second row.
	before := countUsersWithEmail(t, env, "admin@globex")
	require.Equal(t, 1, before)

	rec := env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
		createUserRequest{Email: "admin@globex", Role: "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	got := decodeBody[userDTO](t, rec)

	// SAME identity (adminB.ID), no second users row.
	assert.Equal(t, env.adminB.ID, got.ID, "must attach to the EXISTING global identity")
	assert.Equal(t, 1, countUsersWithEmail(t, env, "admin@globex"), "no second users row")
	assert.Equal(t, "member", got.Role, "response role is the just-attached active-tenant membership role")

	// The membership now exists in tenant A with the requested role; the tenant-B
	// membership (admin) is untouched.
	roleA, memberA, err := env.memberships.GetRole(ctx, env.adminB.ID, env.tenantA.ID)
	require.NoError(t, err)
	require.True(t, memberA)
	assert.Equal(t, "member", roleA)
	roleB, memberB, err := env.memberships.GetRole(ctx, env.adminB.ID, env.tenantB.ID)
	require.NoError(t, err)
	require.True(t, memberB)
	assert.Equal(t, "admin", roleB, "cross-tenant membership/role unchanged")
}

func TestCreateUser_DuplicateMember_409(t *testing.T) {
	env := newTestEnv(t)
	// memberA is already a member of tenant A — re-adding them is a 409, not a
	// silent re-role (that is handlePatchUser).
	rec := env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
		createUserRequest{Email: "member@acme", Role: "admin"})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "already a member")

	// The role did NOT change to admin (the 409 prevented any mutation).
	role, _, err := env.memberships.GetRole(context.Background(), env.memberA.ID, env.tenantA.ID)
	require.NoError(t, err)
	assert.Equal(t, "member", role, "duplicate add must not change the role")
}

func TestCreateUser_DefaultsRoleToMember(t *testing.T) {
	env := newTestEnv(t)
	rec := env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
		createUserRequest{Email: "norole@acme"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	got := decodeBody[userDTO](t, rec)
	assert.Equal(t, "member", got.Role)
}

// --- invite (POST /api/v1/users/invite) ---

func TestInvite_UnknownEmail_CreatesGlobalIdentityAndAttachesMembership(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "invitee@acme", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	resp := decodeBody[map[string]any](t, rec)
	require.NotEmpty(t, resp["invite_token"])
	assert.Equal(t, "pending", resp["status"])
	inviteeID := resp["id"].(string)

	// New global identity with default_tenant_id set + a pending-intent membership.
	stored, found, err := env.users.GetByID(ctx, inviteeID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, env.tenantA.ID, stored.DefaultTenantID, "invite of an unknown email sets default_tenant_id")
	role, member, err := env.memberships.GetRole(ctx, inviteeID, env.tenantA.ID)
	require.NoError(t, err)
	require.True(t, member, "invite attaches a membership in the inviting tenant")
	assert.Equal(t, "member", role)
	assert.Contains(t, fa.recordedActions(), "user.invited")
}

func TestInvite_KnownEmail_AttachesToExistingIdentity(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	// adminB exists in tenant B; inviting them by email to tenant A attaches a
	// membership to the SAME identity (no second row).
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "admin@globex", "role": "member"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	resp := decodeBody[map[string]any](t, rec)
	assert.Equal(t, env.adminB.ID, resp["id"], "invite of a known email attaches to the existing identity")
	assert.Equal(t, 1, countUsersWithEmail(t, env, "admin@globex"), "no second users row on invite")

	role, member, err := env.memberships.GetRole(ctx, env.adminB.ID, env.tenantA.ID)
	require.NoError(t, err)
	require.True(t, member)
	assert.Equal(t, "member", role)
}

func TestInvite_KnownEmailAlreadyActiveMember_409(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	// memberA is already an active member of tenant A — inviting them again is 409.
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "member@acme", "role": "member"})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "already a member")
}

// --- accept invite (POST /api/v1/invites/accept) ---

func TestAcceptInvite_EnsuresMembershipOnRedeem(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	// Invite an unknown email, then accept; the accept must ensure the membership
	// exists in the inviting tenant (idempotent attach).
	rec := env.do(t, http.MethodPost, "/api/v1/users/invite", env.adminTok,
		map[string]any{"email": "joiner@acme", "role": "admin"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	resp := decodeBody[map[string]any](t, rec)
	rawToken := resp["invite_token"].(string)
	inviteeID := resp["id"].(string)

	rec = env.do(t, http.MethodPost, "/api/v1/invites/accept", env.adminTok,
		map[string]any{"token": rawToken})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Active + a membership in the inviting tenant with the invited role.
	u, _, _ := env.users.GetByID(ctx, inviteeID)
	assert.Equal(t, "active", u.Status)
	role, member, err := env.memberships.GetRole(ctx, inviteeID, env.tenantA.ID)
	require.NoError(t, err)
	require.True(t, member, "accept ensures the membership exists")
	assert.Equal(t, "admin", role, "the accepted membership keeps the invited role")
	assert.Contains(t, fa.recordedActions(), "user.invite.accepted")
}

// ensure the tenancy import is used even if a refactor drops it.
var _ = tenancy.Membership{}
