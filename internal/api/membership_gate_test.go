package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// TestLoadUserScoped_MembershipGate proves loadUserScoped authorizes a user
// target by MEMBERSHIP in the active tenant, not the legacy users.tenant_id
// column (TEN-05, T-22-01-XT). A user that exists globally but is NOT a member of
// the active tenant returns the SAME 404 envelope as an absent user (no existence
// oracle) on EVERY user-targeting handler.
func TestLoadUserScoped_MembershipGate(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// outsider exists globally (legacy tenant_id = tenant A so the legacy check
	// would PASS) but has NO membership in tenant A — only in tenant B. The
	// membership gate must 404 it for an active-tenant-A caller.
	outsider, err := env.users.Create(ctx, tenancy.User{TenantID: env.tenantA.ID, Email: "ghost@acme", Role: "member"})
	require.NoError(t, err)
	env.memberships.add(outsider.ID, tenancy.TenantMembership{
		TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member",
	})

	t.Run("handleGetUser 404 for a global non-member", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users/"+outsider.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("handleCreateToken 404 for a global non-member target", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tokens", env.adminTok,
			map[string]any{"user_id": outsider.ID, "name": "x"})
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("handleCreateGrant 404 for a global non-member target", func(t *testing.T) {
		repoA, rerr := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u"})
		require.NoError(t, rerr)
		rec := env.do(t, http.MethodPost, "/api/v1/grants", env.adminTok,
			map[string]any{"user_id": outsider.ID, "repo_id": repoA.ID, "permission": "read"})
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("a genuinely absent user still 404s", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users/does-not-exist", env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("a member of the active tenant is reachable", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[userDTO](t, rec)
		assert.Equal(t, env.memberA.ID, got.ID)
		assert.Equal(t, "member", got.Role, "the per-membership role for the active tenant is stamped")
	})
}

// TestLoadUserScoped_StampsMembershipRole proves the role returned for a target is
// the PER-MEMBERSHIP role in the active tenant, not the legacy users.role
// (T-22-02-ESC). A user who is admin-in-A and member-in-B reads as "admin" when
// targeted in A and "member" when targeted in B.
func TestLoadUserScoped_StampsMembershipRole(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// dual is created with legacy role "member" but is an ADMIN in tenant A via
	// membership and a MEMBER in tenant B via membership.
	dual, err := env.users.Create(ctx, tenancy.User{TenantID: env.tenantA.ID, Email: "dual@acme", Role: "member"})
	require.NoError(t, err)
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantA.ID, Slug: env.tenantA.Slug, Name: env.tenantA.Name, Role: "admin"})
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member"})

	// Acting in tenant A (adminTok), the target's stamped role is the A-membership
	// role (admin), NOT the legacy users.role (member).
	rec := env.do(t, http.MethodGet, "/api/v1/users/"+dual.ID, env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeBody[userDTO](t, rec)
	assert.Equal(t, "admin", got.Role, "the active-tenant membership role is surfaced, not the legacy users.role")
}

// TestMembershipIsolation_ListUsers proves the member list (GET /users) is built
// from the user_tenants join scoped to the active tenant, and surfaces the
// per-membership role (T-22-03-LEAK). A user who is admin-in-A / member-in-B,
// acting in A, sees A's members with their A-membership roles; B-only users are
// absent.
func TestMembershipIsolation_ListUsers(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// dual is a member of BOTH tenants (admin in A, member in B). A B-only user
	// must never appear in tenant A's list.
	dual, err := env.users.Create(ctx, tenancy.User{TenantID: env.tenantA.ID, Email: "dual@acme", Role: "member"})
	require.NoError(t, err)
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantA.ID, Slug: env.tenantA.Slug, Name: env.tenantA.Name, Role: "admin"})
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member"})

	t.Run("active tenant A member set is exact with membership roles", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]userDTO](t, rec)

		byID := map[string]userDTO{}
		for _, u := range got {
			byID[u.ID] = u
		}
		// Tenant A members: adminA (admin), memberA (member), dual (admin-in-A).
		require.Len(t, got, 3, "exactly tenant A's three members")
		assert.Equal(t, "admin", byID[env.adminA.ID].Role)
		assert.Equal(t, "member", byID[env.memberA.ID].Role)
		assert.Equal(t, "admin", byID[dual.ID].Role, "dual reads as ADMIN in tenant A (membership role)")
		_, hasB := byID[env.adminB.ID]
		assert.False(t, hasB, "a B-only user never appears in tenant A's list")
	})

	t.Run("active tenant B sees dual as a MEMBER", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", env.otherTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]userDTO](t, rec)

		byID := map[string]userDTO{}
		for _, u := range got {
			byID[u.ID] = u
		}
		// Tenant B members: adminB (admin), dual (member-in-B).
		require.Len(t, got, 2, "exactly tenant B's two members")
		assert.Equal(t, "member", byID[dual.ID].Role, "dual reads as MEMBER in tenant B (membership role)")
		_, hasA := byID[env.adminA.ID]
		assert.False(t, hasA, "a tenant-A-only user never appears in tenant B's list")
	})
}

// TestMembershipStats_MemberSet proves the dashboard Users count is the
// active-tenant member set (membership join), and the token active/expired walk
// iterates the MEMBER set — never the legacy users.tenant_id set (T-22-03-LEAK).
func TestMembershipStats_MemberSet(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// dual is a member of A (and B). Tenant A's Users count must include the
	// seeded admin+member PLUS dual = 3.
	dual, err := env.users.Create(ctx, tenancy.User{TenantID: env.tenantA.ID, Email: "dual@acme", Role: "member"})
	require.NoError(t, err)
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantA.ID, Slug: env.tenantA.Slug, Name: env.tenantA.Name, Role: "member"})
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member"})

	// A user who exists with legacy tenant_id = A but has NO membership in A must
	// NOT be counted in tenant A's stats.
	ghost, err := env.users.Create(ctx, tenancy.User{TenantID: env.tenantA.ID, Email: "ghost@acme", Role: "member"})
	require.NoError(t, err)
	env.memberships.add(ghost.ID, tenancy.TenantMembership{TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member"})

	rec := env.do(t, http.MethodGet, "/api/v1/stats", env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeBody[statsDTO](t, rec)
	assert.Equal(t, 3, got.Users, "Users count = active-tenant member set (adminA, memberA, dual) — ghost excluded")
}

// TestMembershipListTokens_OwnerMap proves the admin org-wide owner-email map is
// built from the MEMBER set: a token owned by a member of the active tenant
// resolves to their email, and a non-member's email never appears.
func TestMembershipListTokens_OwnerMap(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// dual is a member of A; give them a token. The org-wide owner map must
	// resolve dual's email from the A member set.
	dual, err := env.users.Create(ctx, tenancy.User{TenantID: env.tenantA.ID, Email: "dual@acme", Role: "member"})
	require.NoError(t, err)
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantA.ID, Slug: env.tenantA.Slug, Name: env.tenantA.Name, Role: "member"})
	_, err = env.tokens.Create(ctx, tenancy.Token{UserID: dual.ID, TokenHash: tenancy.HashToken("dual-ci"), Name: "dual-ci"})
	require.NoError(t, err)

	rec := env.do(t, http.MethodGet, "/api/v1/tokens", env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeBody[[]tokenDTO](t, rec)

	var sawDual bool
	for _, tok := range got {
		if tok.UserID == dual.ID {
			sawDual = true
			assert.Equal(t, "dual@acme", tok.OwnerEmail, "owner email resolved from the member set")
		}
	}
	assert.True(t, sawDual, "dual's token appears in the org-wide listing with its owner email")
}

// TestCountActiveAdmins_PerTenant proves the last-admin guard counts admins of the
// ACTIVE tenant via membership roles (T-22-02-ESC): a user who is admin in A but
// member in B does not count toward B's admin total.
func TestCountActiveAdmins_PerTenant(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// dual is admin-in-A but member-in-B. Tenant B's admin count must be exactly 1
	// (adminB) — dual's A-admin role must not leak into B's count.
	dual, err := env.users.Create(ctx, tenancy.User{TenantID: env.tenantA.ID, Email: "dual@acme", Role: "admin"})
	require.NoError(t, err)
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantA.ID, Slug: env.tenantA.Slug, Name: env.tenantA.Name, Role: "admin"})
	env.memberships.add(dual.ID, tenancy.TenantMembership{TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member"})

	nA, err := env.server().countActiveAdmins(ctx, env.tenantA.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, nA, "tenant A has adminA + dual as admins")

	nB, err := env.server().countActiveAdmins(ctx, env.tenantB.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, nB, "tenant B has only adminB as admin; dual is a member there")
}

// TestMembershipGate_NilFallback proves the nil-Memberships single-tenant build
// falls back to the legacy users.tenant_id check (T-22-04-FAILOPEN): loadUserScoped
// gates on the legacy column and the member list comes from Users.ListByTenant, so
// a build without the membership plane still serves.
func TestMembershipGate_NilFallback(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) { d.Memberships = nil })

	t.Run("loadUserScoped falls back to the legacy tenant check", func(t *testing.T) {
		// memberA has legacy tenant_id = A; with no membership plane the legacy check
		// reaches them.
		rec := env.do(t, http.MethodGet, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		// adminB has legacy tenant_id = B; cross-tenant still 404 via the legacy check.
		rec = env.do(t, http.MethodGet, "/api/v1/users/"+env.adminB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("member list falls back to Users.ListByTenant", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]userDTO](t, rec)
		require.Len(t, got, 2, "legacy fallback lists tenant A's two users by users.tenant_id")
	})
}
