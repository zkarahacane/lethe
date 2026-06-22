package tenancy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These are REAL round-trips against the postgres:16-alpine testcontainer booted
// by TestMain (store_test.go). They prove the membership DAL contracts at the
// data layer: TEN-01 (multi-tenant membership), TEN-02 (default tenant), TEN-03
// (per-membership role), the single-membership removal primitive, and FK-cascade
// isolation. They reuse newMigratedPool (which now truncates user_tenants +
// sessions too) — no second TestMain. When Docker is absent they skip cleanly via
// skipIfNoPostgres inside newMigratedPool.

// TestMembershipRepo_CRUD — add a membership, read its role, list it as a
// TenantMembership, remove it, and confirm removal leaves the global identity and
// the tenant intact (the TEN-07 removal primitive at the data layer).
func TestMembershipRepo_CRUD(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "acme", Name: "Acme Corp"})
	require.NoError(t, err)
	user, err := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@acme.test"})
	require.NoError(t, err)
	members := NewMembershipRepo(pool)

	// Add an admin membership; created_at comes back populated.
	m, err := members.Add(ctx, Membership{UserID: user.ID, TenantID: tenant.ID, Role: "admin"})
	require.NoError(t, err)
	assert.Equal(t, "admin", m.Role)
	assert.False(t, m.CreatedAt.IsZero(), "Add returns the DB created_at")

	// GetRole resolves the per-membership role and reports found=true.
	role, found, err := members.GetRole(ctx, user.ID, tenant.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "admin", role)

	// ListTenantsForUser surfaces the joined tenant identity + the membership role.
	tms, err := members.ListTenantsForUser(ctx, user.ID)
	require.NoError(t, err)
	require.Len(t, tms, 1)
	assert.Equal(t, tenant.ID, tms[0].TenantID)
	assert.Equal(t, "acme", tms[0].Slug)
	assert.Equal(t, "Acme Corp", tms[0].Name)
	assert.Equal(t, "admin", tms[0].Role)

	// Remove the one membership: GetRole now reports found=false.
	require.NoError(t, members.Remove(ctx, user.ID, tenant.ID))
	_, found, err = members.GetRole(ctx, user.ID, tenant.ID)
	require.NoError(t, err)
	assert.False(t, found, "removed membership is gone (found=false)")

	// The global identity and the tenant still exist — Remove deletes only the
	// (user,tenant) row, never the user or the tenant (TEN-07 primitive).
	_, found, err = NewUserRepo(pool).GetByID(ctx, user.ID)
	require.NoError(t, err)
	assert.True(t, found, "removing a membership keeps the global user identity")
	_, found, err = NewTenantRepo(pool).GetByID(ctx, tenant.ID)
	require.NoError(t, err)
	assert.True(t, found, "removing a membership keeps the tenant")

	// A second Remove of the now-missing pair is a no-op (zero rows, no error).
	require.NoError(t, members.Remove(ctx, user.ID, tenant.ID), "double-remove is idempotent")
}

// TestMembershipRepo_Add_Upsert — re-adding an existing (user,tenant) updates the
// role rather than erroring (the ON CONFLICT DO UPDATE primitive). The
// member-management semantics belong to Phase 22; the DAL must not fail a re-add.
func TestMembershipRepo_Add_Upsert(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "up"})
	user, _ := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@up.test"})
	members := NewMembershipRepo(pool)

	// First add defaults the role to "member" when Role is "".
	first, err := members.Add(ctx, Membership{UserID: user.ID, TenantID: tenant.ID})
	require.NoError(t, err)
	assert.Equal(t, "member", first.Role, "empty role defaults to member")

	// Re-add the same pair with role "admin" — UPSERT updates, does not error.
	second, err := members.Add(ctx, Membership{UserID: user.ID, TenantID: tenant.ID, Role: "admin"})
	require.NoError(t, err, "re-adding a membership must not error")
	assert.Equal(t, "admin", second.Role)

	role, found, err := members.GetRole(ctx, user.ID, tenant.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "admin", role, "the role was updated by the re-add")

	// Still exactly one membership for the user (UPSERT, not a duplicate insert).
	tms, err := members.ListTenantsForUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Len(t, tms, 1)
}

// TestMembershipRepo_PerTenantRole (TEN-03) — one global identity is admin in
// tenant A and member in tenant B, expressed entirely through user_tenants.role.
func TestMembershipRepo_PerTenantRole(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenants := NewTenantRepo(pool)
	ta, _ := tenants.Create(ctx, Tenant{Slug: "alpha", Name: "Alpha"})
	tb, _ := tenants.Create(ctx, Tenant{Slug: "beta", Name: "Beta"})
	// The user's global identity is anchored in tenant A (legacy users.tenant_id),
	// but the membership in B makes it a cross-tenant identity at the data layer.
	user, _ := NewUserRepo(pool).Create(ctx, User{TenantID: ta.ID, Email: "shared@x.test"})
	members := NewMembershipRepo(pool)

	_, err := members.Add(ctx, Membership{UserID: user.ID, TenantID: ta.ID, Role: "admin"})
	require.NoError(t, err)
	_, err = members.Add(ctx, Membership{UserID: user.ID, TenantID: tb.ID, Role: "member"})
	require.NoError(t, err)

	// Divergent roles per tenant.
	roleA, found, err := members.GetRole(ctx, user.ID, ta.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "admin", roleA)
	roleB, found, err := members.GetRole(ctx, user.ID, tb.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "member", roleB)

	// ListTenantsForUser returns both with the correct per-tenant role (ordered
	// by slug: alpha, beta).
	tms, err := members.ListTenantsForUser(ctx, user.ID)
	require.NoError(t, err)
	require.Len(t, tms, 2)
	byTenant := map[string]TenantMembership{tms[0].TenantID: tms[0], tms[1].TenantID: tms[1]}
	assert.Equal(t, "admin", byTenant[ta.ID].Role)
	assert.Equal(t, "member", byTenant[tb.ID].Role)
	assert.Equal(t, "alpha", tms[0].Slug, "ordered by slug")
	assert.Equal(t, "beta", tms[1].Slug)
}

// TestMembershipRepo_ListUsersForTenant — two users belong to one tenant via
// memberships; the list returns both, each carrying its MEMBERSHIP role (the
// documented return-shape contract: User.Role is overwritten with ut.role).
func TestMembershipRepo_ListUsersForTenant(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "lut"})
	users := NewUserRepo(pool)
	u1, _ := users.Create(ctx, User{TenantID: tenant.ID, Email: "one@lut.test", Role: "member"})
	u2, _ := users.Create(ctx, User{TenantID: tenant.ID, Email: "two@lut.test", Role: "member"})
	members := NewMembershipRepo(pool)

	// u1 is admin in this tenant via the MEMBERSHIP role (legacy users.role stays
	// "member") — proving the membership role is what ListUsersForTenant surfaces.
	_, err := members.Add(ctx, Membership{UserID: u1.ID, TenantID: tenant.ID, Role: "admin"})
	require.NoError(t, err)
	_, err = members.Add(ctx, Membership{UserID: u2.ID, TenantID: tenant.ID, Role: "member"})
	require.NoError(t, err)

	list, err := members.ListUsersForTenant(ctx, tenant.ID)
	require.NoError(t, err)
	require.Len(t, list, 2)
	byID := map[string]User{list[0].ID: list[0], list[1].ID: list[1]}
	assert.Equal(t, "admin", byID[u1.ID].Role, "ListUsersForTenant carries the membership role, not users.role")
	assert.Equal(t, "member", byID[u2.ID].Role)
	assert.Equal(t, "one@lut.test", byID[u1.ID].Email)

	// A different tenant sees none of these members (cross-tenant scoping).
	other, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "other"})
	empty, err := members.ListUsersForTenant(ctx, other.ID)
	require.NoError(t, err)
	assert.Empty(t, empty, "a tenant with no memberships returns an empty list")
}

// TestMembershipRepo_FKCascade (security T-20-03 / T-20-06-CASCADE) — deleting a
// tenant or a user cascades that user's memberships away (FK ON DELETE CASCADE),
// while the OTHER side's memberships survive.
func TestMembershipRepo_FKCascade(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenants := NewTenantRepo(pool)
	users := NewUserRepo(pool)
	members := NewMembershipRepo(pool)

	// thome anchors uShared's GLOBAL identity (legacy users.tenant_id) and is NOT
	// deleted in this test, so deleting tenant A exercises the MEMBERSHIP cascade
	// in isolation — the user row survives (its tenant_id points at thome), and
	// only its (uShared, ta) membership is purged. Anchoring the user in ta would
	// instead cascade the whole user row away (users → tenant FK is still live in
	// the expand phase), conflating two distinct cascades.
	thome, _ := tenants.Create(ctx, Tenant{Slug: "chome"})
	ta, _ := tenants.Create(ctx, Tenant{Slug: "ca"})
	tb, _ := tenants.Create(ctx, Tenant{Slug: "cb"})
	// uShared's identity lives in thome and is a member of A and B; uOther's
	// identity lives in tb and is a member of tb only.
	uShared, _ := users.Create(ctx, User{TenantID: thome.ID, Email: "shared@c.test"})
	uOther, _ := users.Create(ctx, User{TenantID: tb.ID, Email: "other@c.test"})
	_, err := members.Add(ctx, Membership{UserID: uShared.ID, TenantID: ta.ID, Role: "admin"})
	require.NoError(t, err)
	_, err = members.Add(ctx, Membership{UserID: uShared.ID, TenantID: tb.ID, Role: "member"})
	require.NoError(t, err)
	_, err = members.Add(ctx, Membership{UserID: uOther.ID, TenantID: tb.ID, Role: "member"})
	require.NoError(t, err)

	// Delete tenant A: uShared's membership in A is purged; its membership in B
	// survives (the cascade is scoped to the deleted tenant), and the global user
	// identity (anchored in thome) survives too.
	require.NoError(t, tenants.Delete(ctx, ta.ID))
	_, found, err := members.GetRole(ctx, uShared.ID, ta.ID)
	require.NoError(t, err)
	assert.False(t, found, "membership in the deleted tenant is cascade-purged")
	roleB, found, err := members.GetRole(ctx, uShared.ID, tb.ID)
	require.NoError(t, err)
	require.True(t, found, "the user's OTHER-tenant membership survives the tenant delete")
	assert.Equal(t, "member", roleB)
	// The global user identity survives a delete of a tenant it was only a MEMBER
	// of (its identity is anchored in thome, which is untouched).
	_, found, err = NewUserRepo(pool).GetByID(ctx, uShared.ID)
	require.NoError(t, err)
	require.True(t, found, "the global identity survives a member tenant's deletion (anchored elsewhere)")
	_, found, err = NewUserRepo(pool).GetByID(ctx, uOther.ID)
	require.NoError(t, err)
	require.True(t, found)

	// Delete user uOther: its membership in tb is purged; tb and uShared's
	// membership in tb both survive.
	require.NoError(t, users.Delete(ctx, uOther.ID))
	_, found, err = members.GetRole(ctx, uOther.ID, tb.ID)
	require.NoError(t, err)
	assert.False(t, found, "deleted user's membership is cascade-purged")
	_, found, err = NewTenantRepo(pool).GetByID(ctx, tb.ID)
	require.NoError(t, err)
	assert.True(t, found, "the tenant survives a member's deletion")
	_, found, err = members.GetRole(ctx, uShared.ID, tb.ID)
	require.NoError(t, err)
	assert.True(t, found, "a sibling's membership survives another user's deletion")
}

// TestUserRepo_DefaultTenant (TEN-02) — SetDefaultTenant + GetByID round-trip;
// a user created without a default reads "" (NULL → ""); clearing it via
// SetDefaultTenant("") stores NULL again.
func TestUserRepo_DefaultTenant(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "dt"})
	users := NewUserRepo(pool)

	// A freshly created user has no default tenant (NULL → "").
	u, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "u@dt.test"})
	require.NoError(t, err)
	assert.Equal(t, "", u.DefaultTenantID, "no default tenant reads as empty string")

	got, found, err := users.GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "", got.DefaultTenantID, "NULL default_tenant_id reads back as \"\"")

	// Set the default and read it back.
	require.NoError(t, users.SetDefaultTenant(ctx, u.ID, tenant.ID))
	got, found, err = users.GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, tenant.ID, got.DefaultTenantID)

	// GetByEmail and ListByTenant also surface the default.
	byEmail, found, err := users.GetByEmail(ctx, tenant.ID, "u@dt.test")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, tenant.ID, byEmail.DefaultTenantID)
	list, err := users.ListByTenant(ctx, tenant.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, tenant.ID, list[0].DefaultTenantID)

	// Clear it: SetDefaultTenant("") stores SQL NULL, read back as "".
	require.NoError(t, users.SetDefaultTenant(ctx, u.ID, ""))
	got, _, err = users.GetByID(ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, "", got.DefaultTenantID, "clearing the default stores NULL → \"\"")

	// Create-with-default also round-trips (the INSERT path writes a real FK).
	u2, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "u2@dt.test", DefaultTenantID: tenant.ID})
	require.NoError(t, err)
	got2, _, err := users.GetByID(ctx, u2.ID)
	require.NoError(t, err)
	assert.Equal(t, tenant.ID, got2.DefaultTenantID, "default_tenant_id set at Create round-trips")
}

// TestSessionRepo_ActiveTenant — Create-with-active-tenant + GetByID round-trip;
// SetActiveTenant changes it; the legacy tenant_id column is unaffected
// (expand-contract: both tenant columns are independently readable).
func TestSessionRepo_ActiveTenant(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenants := NewTenantRepo(pool)
	ta, _ := tenants.Create(ctx, Tenant{Slug: "sa"})
	tb, _ := tenants.Create(ctx, Tenant{Slug: "sb"})
	user, _ := NewUserRepo(pool).Create(ctx, User{TenantID: ta.ID, Email: "u@sa.test"})
	sessions := NewSessionRepo(pool)

	now := time.Now()
	// The session is scoped (tenant_id) to ta and starts active in ta.
	created, err := sessions.Create(ctx, Session{
		ID:                "sess-active-1",
		UserID:            user.ID,
		TenantID:          ta.ID,
		CSRFToken:         "csrf-1",
		IdleExpiresAt:     now.Add(30 * time.Minute),
		AbsoluteExpiresAt: now.Add(12 * time.Hour),
		ActiveTenantID:    ta.ID,
	})
	require.NoError(t, err)
	assert.Equal(t, ta.ID, created.ActiveTenantID)

	got, found, err := sessions.GetByID(ctx, "sess-active-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, ta.ID, got.ActiveTenantID, "active_tenant_id round-trips through GetByID")
	assert.Equal(t, ta.ID, got.TenantID, "legacy tenant_id is the scoped tenant")

	// Switch the active tenant to tb; tenant_id (the scoped tenant) is unchanged.
	require.NoError(t, sessions.SetActiveTenant(ctx, "sess-active-1", tb.ID))
	got, found, err = sessions.GetByID(ctx, "sess-active-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, tb.ID, got.ActiveTenantID, "SetActiveTenant moved the active tenant")
	assert.Equal(t, ta.ID, got.TenantID, "tenant_id is untouched by the switch (expand-contract)")

	// A session created with no active tenant reads "" (NULL → ""); SetActiveTenant("")
	// stores NULL again.
	_, err = sessions.Create(ctx, Session{
		ID:                "sess-null",
		UserID:            user.ID,
		TenantID:          ta.ID,
		CSRFToken:         "csrf-2",
		IdleExpiresAt:     now.Add(30 * time.Minute),
		AbsoluteExpiresAt: now.Add(12 * time.Hour),
	})
	require.NoError(t, err)
	gotNull, found, err := sessions.GetByID(ctx, "sess-null")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "", gotNull.ActiveTenantID, "NULL active_tenant_id reads back as \"\"")

	require.NoError(t, sessions.SetActiveTenant(ctx, "sess-active-1", ""))
	got, _, err = sessions.GetByID(ctx, "sess-active-1")
	require.NoError(t, err)
	assert.Equal(t, "", got.ActiveTenantID, "clearing the active tenant stores NULL → \"\"")
}
