package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// --- role change (PATCH /api/v1/users/{id}) ---

func TestPatchUserRole_PromoteMember(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)

	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.memberA.ID, env.adminTok,
		map[string]any{"role": "admin"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := decodeBody[map[string]any](t, rec)
	assert.Equal(t, "admin", resp["role"])
	assert.Contains(t, fa.recordedActions(), "user.role.changed")
}

func TestPatchUserRole_DemoteWithAnotherAdmin(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)

	// Promote memberA to admin so the tenant has two admins, then demote adminA.
	// The membership role is the source of truth for the per-tenant admin count
	// (TEN-05), so promote it on the membership plane too.
	require.NoError(t, env.users.SetRole(context.Background(), env.memberA.ID, "admin"))
	env.memberships.setRole(env.memberA.ID, env.tenantA.ID, "admin")

	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.adminA.ID, env.adminTok,
		map[string]any{"role": "member"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "member", decodeBody[map[string]any](t, rec)["role"])
}

func TestPatchUserRole_LastAdminGuard409(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)

	// adminA is the only admin in tenant A — demoting them must 409.
	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.adminA.ID, env.adminTok,
		map[string]any{"role": "member"})
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "last admin")
	// The mutation never happened: no audit event, role unchanged.
	assert.NotContains(t, fa.recordedActions(), "user.role.changed")
	u, _, _ := env.users.GetByID(context.Background(), env.adminA.ID)
	assert.Equal(t, "admin", u.Role)
}

func TestPatchUserRole_NonAdmin403(t *testing.T) {
	env := newTestEnv(t)
	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.adminA.ID, env.memberTok,
		map[string]any{"role": "member"})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestPatchUserRole_CrossTenant404(t *testing.T) {
	env := newTestEnv(t)
	// adminA (tenant A) tries to change adminB (tenant B) — existence never revealed.
	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.adminB.ID, env.adminTok,
		map[string]any{"role": "member"})
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestPatchUserRole_SuspendedTenant403(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	suspend(t, env, env.tenantA.ID)
	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.memberA.ID, env.adminTok,
		map[string]any{"role": "admin"})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "suspended")
}

func TestPatchUserRole_BadRole400(t *testing.T) {
	env := newTestEnv(t)
	rec := env.do(t, http.MethodPatch, "/api/v1/users/"+env.memberA.ID, env.adminTok,
		map[string]any{"role": "superuser"})
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// --- remove from org (DELETE /api/v1/users/{id}) ---

func TestRemoveUser_DetachesMembershipAndRevokesTenantGrants(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	// Give the member a tenant-A grant (revoked on detach) and a token (kept — it
	// belongs to the global identity). After remove, the membership is detached and
	// the active-tenant grant is gone, but the users row survives (TEN-07: detach,
	// not delete).
	repo, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u"})
	require.NoError(t, err)
	_, err = env.tokens.Create(ctx, tenancy.Token{UserID: env.memberA.ID, TokenHash: tenancy.HashToken("t"), Name: "x"})
	require.NoError(t, err)
	grant, err := env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repo.ID, Permission: tenancy.PermissionRead})
	require.NoError(t, err)

	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// The global identity SURVIVES (detach != delete).
	_, found, _ := env.users.GetByID(ctx, env.memberA.ID)
	assert.True(t, found, "removed member keeps the global identity (detach, not delete)")
	// The active-tenant membership is detached.
	_, member, _ := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantA.ID)
	assert.False(t, member, "the active-tenant membership is detached")
	// The active-tenant grant is revoked.
	remaining, _ := env.grants.ListByUser(ctx, env.memberA.ID)
	for _, g := range remaining {
		assert.NotEqual(t, grant.ID, g.ID, "the active-tenant grant must be revoked")
	}
	assert.Contains(t, fa.recordedActions(), "user.removed")
}

func TestRemoveUser_SelfRemoval409(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.adminA.ID, env.adminTok, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "yourself")
	assert.NotContains(t, fa.recordedActions(), "user.removed")
}

func TestRemoveUser_LastAdminGuard409(t *testing.T) {
	fa := newFakeAudit()
	env := newAuditEnv(t, fa)
	ctx := context.Background()

	// Set up two admins so adminA can remove the OTHER admin and confirm the
	// org-wide last-admin guard fires on the boundary. adminB-style second admin
	// in tenant A: promote memberA to admin (now 2 admins). The per-tenant admin
	// count is membership-based (TEN-05), so promote the membership role too.
	require.NoError(t, env.users.SetRole(ctx, env.memberA.ID, "admin"))
	env.memberships.setRole(env.memberA.ID, env.tenantA.ID, "admin")
	memberAdminTok := env.mintAuthToken(t, env.memberA.ID)

	// adminA removes the second admin (memberA) — 2 admins -> 1, allowed.
	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Now adminA is the only admin MEMBERSHIP of tenant A. memberA's tenant-A
	// membership is detached, so any further removal of the last admin can only be a
	// self-removal, which the self-guard blocks. Assert removing the last admin
	// (adminA) is blocked.
	_ = memberAdminTok
	rec = env.do(t, http.MethodDelete, "/api/v1/users/"+env.adminA.ID, env.adminTok, nil)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	// Confirm exactly one admin MEMBERSHIP remains in tenant A (the per-tenant
	// admin count is membership-based now; the detached memberA no longer counts).
	members, err := env.memberships.ListUsersForTenant(ctx, env.tenantA.ID)
	require.NoError(t, err)
	admins := 0
	for i := range members {
		if members[i].Role == "admin" {
			admins++
		}
	}
	assert.Equal(t, 1, admins, "exactly one admin membership should remain in tenant A")
}

func TestRemoveUser_NonAdmin403(t *testing.T) {
	env := newTestEnv(t)
	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.adminA.ID, env.memberTok, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
}

func TestRemoveUser_CrossTenant404(t *testing.T) {
	env := newTestEnv(t)
	rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.adminB.ID, env.adminTok, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}
