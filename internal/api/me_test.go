package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// meResponse mirrors the /me JSON shape for decoding in tests. It deliberately
// reuses the package DTOs so a token_hash leak would surface as a decode/assert
// failure on the raw bytes (asserted separately below), never via this struct.
type meResponse struct {
	User           userDTO         `json:"user"`
	Tokens         []tokenDTO      `json:"tokens"`
	Grants         []grantDTO      `json:"grants"`
	Tenants        []membershipDTO `json:"tenants"`
	ActiveTenantID string          `json:"active_tenant_id"`
}

func TestHandleMe(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Seed a repo + grant for the admin user so the grants array is non-empty,
	// and mint an extra named token so the tokens array has a known hash to
	// assert is never leaked.
	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u"})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.adminA.ID, RepoID: repoA.ID, Permission: tenancy.PermissionRead})
	require.NoError(t, err)

	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	seededHash := tenancy.HashToken(raw)
	_, err = env.tokens.Create(ctx, tenancy.Token{
		UserID: env.adminA.ID, TokenHash: seededHash, Name: "named",
	})
	require.NoError(t, err)

	t.Run("valid PAT returns identity, role, tokens, grants", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got := decodeBody[meResponse](t, rec)
		assert.Equal(t, env.adminA.ID, got.User.ID)
		assert.Equal(t, env.tenantA.ID, got.User.TenantID)
		assert.Equal(t, "admin", got.User.Role)
		assert.NotEmpty(t, got.User.Email)
		assert.NotEmpty(t, got.Tokens, "tokens array should list the caller's tokens")
		assert.NotEmpty(t, got.Grants, "grants array should list the caller's grants")
	})

	t.Run("no credential returns 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("invalid credential returns 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", "lethe_bogus", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("member role can call /me (no admin gate)", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[meResponse](t, rec)
		assert.Equal(t, "member", got.User.Role)
		assert.Equal(t, env.memberA.ID, got.User.ID)
	})

	t.Run("response never leaks a token hash", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.NotContains(t, body, "token_hash")
		assert.NotContains(t, body, seededHash, "the raw response must never carry a token hash value")
	})
}

// TestHandleMe_MembershipsAndActiveTenant covers AUTH-18: /me returns the
// caller's memberships (id, slug, name, role) ordered by slug AND the active
// tenant, while keeping the existing user/tokens/grants fields.
func TestHandleMe_MembershipsAndActiveTenant(t *testing.T) {
	env := newTestEnv(t)

	// Make adminA admin-in-T1 (seeded by newTestEnv) and member-in-T2. The seeded
	// tenant A slug is "acme", tenant B slug is "globex" — so the slug order is
	// acme (T1, admin) then globex (T2, member). The active tenant is T1 (the PAT
	// principal's tenant).
	env.memberships.add(env.adminA.ID, tenancy.TenantMembership{
		TenantID: env.tenantB.ID, Slug: env.tenantB.Slug, Name: env.tenantB.Name, Role: "member",
	})

	t.Run("tenants list carries id/slug/name/role ordered by slug", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[meResponse](t, rec)

		require.Len(t, got.Tenants, 2, "adminA is a member of two tenants")
		// Ordered by slug: acme (T1) before globex (T2).
		assert.Equal(t, env.tenantA.ID, got.Tenants[0].ID)
		assert.Equal(t, "acme", got.Tenants[0].Slug)
		assert.Equal(t, "Acme", got.Tenants[0].Name)
		assert.Equal(t, "admin", got.Tenants[0].Role, "admin role in T1")
		assert.Equal(t, env.tenantB.ID, got.Tenants[1].ID)
		assert.Equal(t, "globex", got.Tenants[1].Slug)
		assert.Equal(t, "member", got.Tenants[1].Role, "member role in T2")
	})

	t.Run("active_tenant_id is the principal's current tenant", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[meResponse](t, rec)
		assert.Equal(t, env.tenantA.ID, got.ActiveTenantID, "active tenant is the PAT principal's tenant (T1)")
	})

	t.Run("existing user/tokens/grants fields unchanged", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[meResponse](t, rec)
		assert.Equal(t, env.adminA.ID, got.User.ID)
		assert.Equal(t, "admin", got.User.Role)
		assert.NotEmpty(t, got.Tokens, "the caller's auth token is listed")
	})

	t.Run("tenants is [] not null in the raw JSON", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), `"tenants":[`, "tenants must serialize as an array, never null")
		assert.Contains(t, rec.Body.String(), `"active_tenant_id":`)
	})
}

// TestHandleMe_NoMembershipPlaneDegrades covers the optional-seam contract: with
// Memberships nil, /me omits the tenants list (empty []) and still reports
// active_tenant_id, never 500ing.
func TestHandleMe_NoMembershipPlaneDegrades(t *testing.T) {
	env := newTestEnv(t, func(d *Deps) { d.Memberships = nil })

	rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeBody[meResponse](t, rec)
	assert.Empty(t, got.Tenants, "no membership plane -> empty tenants list")
	assert.Equal(t, env.tenantA.ID, got.ActiveTenantID, "active_tenant_id still reported without the membership plane")
}
