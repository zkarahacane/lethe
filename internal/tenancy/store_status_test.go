package tenancy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTenantRepo_Status — Phase 16 (D-10/D-12, MGMT-04/SC#4): a tenant defaults
// to status "active"; SetStatus("suspended") flips ONLY the status flag;
// GetBySlug reflects it; SetStatus("active") restores access; re-activation is a
// pure flag flip — NO other column (slug/name/created_at) changed (the
// "without data loss" invariant). A second tenant is never mutated by the first
// tenant's SetStatus (cross-tenant boundary preserved).
func TestTenantRepo_Status(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenants := NewTenantRepo(pool)

	created, err := tenants.Create(ctx, Tenant{Slug: "org-a", Name: "Org A"})
	require.NoError(t, err)
	assert.Equal(t, "active", created.Status, "new tenant defaults to active")

	// A second tenant to prove SetStatus does not bleed across tenants.
	other, err := tenants.Create(ctx, Tenant{Slug: "org-b", Name: "Org B"})
	require.NoError(t, err)
	assert.Equal(t, "active", other.Status)

	// Snapshot the immutable columns before any status mutation.
	before, found, err := tenants.GetBySlug(ctx, "org-a")
	require.NoError(t, err)
	require.True(t, found)

	// Suspend org-a.
	require.NoError(t, tenants.SetStatus(ctx, created.ID, "suspended"))
	suspended, found, err := tenants.GetBySlug(ctx, "org-a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "suspended", suspended.Status, "GetBySlug reflects the suspension")

	// org-b is untouched by org-a's suspension (cross-tenant boundary).
	otherAfter, found, err := tenants.GetBySlug(ctx, "org-b")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "active", otherAfter.Status, "suspending org-a must not affect org-b")

	// Re-activate org-a — restores access with NO data loss.
	require.NoError(t, tenants.SetStatus(ctx, created.ID, "active"))
	reactivated, found, err := tenants.GetBySlug(ctx, "org-a")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "active", reactivated.Status, "re-activation flips the flag back")

	// The data-loss invariant: only status changed across the whole cycle.
	assert.Equal(t, before.ID, reactivated.ID)
	assert.Equal(t, before.Slug, reactivated.Slug)
	assert.Equal(t, before.Name, reactivated.Name)
	assert.True(t, before.CreatedAt.Equal(reactivated.CreatedAt), "created_at unchanged by status toggle")
}

// TestUserRepo_Status — Phase 16 (D-13/D-14): a user defaults to status
// "active"; SetStatus("pending") is reflected by GetByID and ListByTenant;
// SetStatus("active") flips it back (the invite-accept transition). A user in a
// different tenant is never mutated by the first user's SetStatus.
func TestUserRepo_Status(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenants := NewTenantRepo(pool)
	users := NewUserRepo(pool)

	ta, err := tenants.Create(ctx, Tenant{Slug: "ua"})
	require.NoError(t, err)
	tb, err := tenants.Create(ctx, Tenant{Slug: "ub"})
	require.NoError(t, err)

	u, err := users.Create(ctx, User{TenantID: ta.ID, Email: "u@ua.test"})
	require.NoError(t, err)
	assert.Equal(t, "active", u.Status, "new user defaults to active")

	// A user in another tenant, to prove the boundary holds.
	other, err := users.Create(ctx, User{TenantID: tb.ID, Email: "o@ub.test"})
	require.NoError(t, err)
	assert.Equal(t, "active", other.Status)

	// An explicitly-pending user (the invite-flow create path) round-trips.
	pending, err := users.Create(ctx, User{TenantID: ta.ID, Email: "p@ua.test", Status: "pending"})
	require.NoError(t, err)
	assert.Equal(t, "pending", pending.Status, "explicit pending status is persisted (invite flow)")

	// Flip u to pending, then accept (pending -> active).
	require.NoError(t, users.SetStatus(ctx, u.ID, "pending"))
	byID, found, err := users.GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "pending", byID.Status, "GetByID reflects pending")

	list, err := users.ListByTenant(ctx, ta.ID)
	require.NoError(t, err)
	statusByEmail := map[string]string{}
	for _, lu := range list {
		statusByEmail[lu.Email] = lu.Status
	}
	assert.Equal(t, "pending", statusByEmail["u@ua.test"], "ListByTenant reflects pending")
	assert.Equal(t, "pending", statusByEmail["p@ua.test"])

	require.NoError(t, users.SetStatus(ctx, u.ID, "active"))
	byID, found, err = users.GetByID(ctx, u.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "active", byID.Status, "invite accept flips pending -> active")

	// The other-tenant user was never mutated.
	otherAfter, found, err := users.GetByID(ctx, other.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "active", otherAfter.Status, "mutating u must not affect a user in another tenant")
}
