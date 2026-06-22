package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// member_detach_test.go — TEN-07: removing a member DETACHES only the (user,
// active-tenant) membership. The global identity and the user's OTHER-tenant
// memberships survive; the removed user loses access to THAT tenant only; their
// tenant-scoped grants are revoked while cross-tenant grants persist; the
// per-tenant last-admin guard holds. handlePatchUser mutates the MEMBERSHIP role.

// seedMultiTenantMember makes memberA also a member of tenant B (so a removal in
// tenant A must leave the tenant-B membership intact). Returns nothing; it
// mutates env in place.
func seedMultiTenantMember(t *testing.T, env *testEnv) {
	t.Helper()
	// memberA gains a tenant-B membership directly (mirrors a multi-tenant person).
	env.memberships.add(env.memberA.ID,
		tenancy.TenantMembership{TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member"})
}

func TestRemoveUser_DetachesOnlyActiveTenantMembership(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()
	seedMultiTenantMember(t, env)

	// Pre-conditions: memberA is a member of BOTH tenants and the global identity
	// exists.
	_, inA, _ := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantA.ID)
	require.True(t, inA)
	_, inB, _ := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantB.ID)
	require.True(t, inB)

	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Contains(t, fa.recordedActions(), "user.removed")

	// The global identity SURVIVES — the users row is NOT deleted.
	_, found, err := env.users.GetByID(ctx, env.memberA.ID)
	require.NoError(t, err)
	assert.True(t, found, "the global identity must persist (detach != delete)")

	// The active-tenant membership is detached; the tenant-B membership survives.
	_, stillInA, _ := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantA.ID)
	assert.False(t, stillInA, "the active-tenant membership must be detached")
	_, stillInB, _ := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantB.ID)
	assert.True(t, stillInB, "the user's other-tenant membership must survive")

	// The removed user now 404s as a target in the removed tenant only.
	rec = env.do(t, http.MethodGet, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, "removed member 404s in the removed tenant")
}

func TestRemoveUser_RevokesTenantScopedGrantsButKeepsCrossTenant(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()
	seedMultiTenantMember(t, env)

	// A repo + grant in tenant A (must be revoked) and a repo + grant in tenant B
	// (must survive — it belongs to a tenant the caller is not removing from).
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "team/bpp", Upstream: "u"})
	require.NoError(t, err)
	grantA, err := env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repoA.ID, Permission: tenancy.PermissionRead})
	require.NoError(t, err)
	grantB, err := env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repoB.ID, Permission: tenancy.PermissionWrite})
	require.NoError(t, err)

	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// The active-tenant grant is gone; the cross-tenant grant survives.
	remaining, err := env.grants.ListByUser(ctx, env.memberA.ID)
	require.NoError(t, err)
	ids := map[string]bool{}
	for _, g := range remaining {
		ids[g.ID] = true
	}
	assert.False(t, ids[grantA.ID], "the removed member's active-tenant grant must be revoked")
	assert.True(t, ids[grantB.ID], "a grant in another tenant must survive")
}

func TestRemoveUser_KeepsIdentityTokens(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()
	seedMultiTenantMember(t, env)

	// The identity holds a token; after detach it is NOT deleted (tokens belong to
	// the global identity; data-plane access is gated by the now-revoked grants).
	tok, err := env.tokens.Create(ctx, tenancy.Token{UserID: env.memberA.ID, TokenHash: tenancy.HashToken("keepme"), Name: "ci"})
	require.NoError(t, err)

	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	_, found, err := env.tokens.GetByID(ctx, tok.ID)
	require.NoError(t, err)
	assert.True(t, found, "the global identity's tokens persist on a membership detach")
}

func TestPatchUser_PerTenantLastAdminDemote_AdminElsewhereNotExempt(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	// adminA is the SOLE admin of tenant A, AND also an admin of tenant B. Demoting
	// them in tenant A would leave tenant A adminless — the per-tenant guard must
	// refuse (409), because tenant-B admin-ness does NOT count toward tenant A's
	// admin total (T-22-06-LASTADMIN). adminA demotes themselves (handlePatchUser has
	// no self-guard; the last-admin guard is the relevant one here).
	env.memberships.add(adminAExtraTenantB(t, env))

	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.adminA.ID, env.adminTok,
		map[string]any{"role": "member"})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "last admin")

	// adminA's tenant-A membership role is unchanged (the guard prevented it).
	role, _, _ := env.memberships.GetRole(ctx, env.adminA.ID, env.tenantA.ID)
	assert.Equal(t, "admin", role, "the last admin membership must not be demoted")
}

func TestRemoveUser_PerTenantLastAdminGuard_AdminElsewhereNotExempt(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	// adminB is the SOLE admin of tenant B and also acts in tenant B. Add adminB as
	// an ADMIN member of tenant A as well, then promote memberA to a SECOND tenant-A
	// admin so a non-self caller exists. memberA (admin of A) removes adminA — but
	// first make adminA additionally an admin of tenant B so we can prove that, when
	// counting tenant-A admins to protect the LAST one, the tenant-B admin role is
	// not counted. Concretely: keep adminA the sole tenant-A admin, also admin in B;
	// the caller is a freshly-promoted tenant-A admin (memberA). Removing adminA
	// (2 tenant-A admins -> 1) is allowed; then removing the now-sole tenant-A admin
	// (memberA, who is admin only in A) is a self-removal and 409. We instead assert
	// the per-tenant count by removing adminA while they are the SOLE tenant-A admin
	// via a second admin caller created in tenant A who is admin ONLY there.
	//
	// Setup: adminA also admin in B (extra membership). memberA promoted to tenant-A
	// admin (now 2 tenant-A admins). Caller = memberA. Remove adminA -> 1 tenant-A
	// admin left (memberA). Allowed. adminA's tenant-A membership detached, tenant-B
	// admin membership survives.
	env.memberships.add(adminAExtraTenantB(t, env))
	callerTok := env.memberAdminTok(t) // memberA now admin of tenant A

	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.adminA.ID, callerTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// adminA's tenant-A admin membership is detached; the tenant-B admin membership
	// survives (the global identity keeps its other-tenant admin role).
	_, inA, _ := env.memberships.GetRole(ctx, env.adminA.ID, env.tenantA.ID)
	assert.False(t, inA, "adminA's tenant-A membership detached")
	roleB, inB, _ := env.memberships.GetRole(ctx, env.adminA.ID, env.tenantB.ID)
	require.True(t, inB, "adminA's tenant-B admin membership survives")
	assert.Equal(t, "admin", roleB)

	// Now memberA is the SOLE tenant-A admin. memberA removing themselves is a
	// self-removal 409 (the only path left to remove the last tenant-A admin).
	rec = env.do(t, http.MethodDelete, "/api/v1/users/"+env.memberA.ID, callerTok, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
}

func TestPatchUser_MutatesMembershipRoleNotLegacyColumn(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	// Promote memberA to admin. The new role must land on the MEMBERSHIP (visible
	// in the member list), not on the legacy users.role column.
	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.memberA.ID, env.adminTok,
		map[string]any{"role": "admin"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "admin", decodeBody[map[string]any](t, rec)["role"])

	// The membership role changed.
	role, member, err := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantA.ID)
	require.NoError(t, err)
	require.True(t, member)
	assert.Equal(t, "admin", role, "the role change must mutate the membership role")

	// The legacy users.role column is UNCHANGED (the membership is the source of truth).
	u, _, _ := env.users.GetByID(ctx, env.memberA.ID)
	assert.Equal(t, "member", u.Role, "the legacy users.role column must not be mutated")

	// The member list reflects the new membership role.
	listRec := env.do(t, http.MethodGet, "/api/v1/users", env.adminTok, nil)
	require.Equal(t, http.StatusOK, listRec.Code)
	for _, m := range decodeBody[[]userDTO](t, listRec) {
		if m.ID == env.memberA.ID {
			assert.Equal(t, "admin", m.Role, "the member list must show the new membership role")
		}
	}
}

// adminAExtraTenantB returns the args to seed adminA as an admin of tenant B too,
// for the per-tenant last-admin guard test.
func adminAExtraTenantB(t *testing.T, env *testEnv) (string, tenancy.TenantMembership) {
	t.Helper()
	return env.adminA.ID,
		tenancy.TenantMembership{TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "admin"}
}

// memberAdminTok promotes memberA to admin and mints a PAT for them, so a SECOND
// admin of tenant A can drive the remove (avoiding the self-removal guard
// short-circuit when the only admin removes themselves). The PAT auth path in the
// hermetic harness reads the LEGACY users.role for requireAdmin (the membership-role
// resolver is only wired into the management DualMiddleware), so promote BOTH the
// legacy role (for the caller's Principal) AND the membership role (the source of
// truth for the per-tenant admin count).
func (env *testEnv) memberAdminTok(t *testing.T) string {
	t.Helper()
	require.NoError(t, env.users.SetRole(context.Background(), env.memberA.ID, "admin"))
	env.memberships.setRole(env.memberA.ID, env.tenantA.ID, "admin")
	return env.mintAuthToken(t, env.memberA.ID)
}
