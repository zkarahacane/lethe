package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// staticMembershipServiceCheck is a compile-time assertion that the real
// *tenancy.MembershipRepo structurally satisfies the (extended) MembershipService
// seam — the interface-first contract 22-02 builds against. If a method is added
// to MembershipService that the real repo does not implement, this line fails to
// compile, surfacing the drift at build time (the same guarantee
// `go build ./cmd/lethe-gateway/...` gives via the live wiring).
var _ MembershipService = (*tenancy.MembershipRepo)(nil)

// TestMembershipSeam_FakeBothDirections proves the in-memory fakeMemberships
// answers BOTH membership directions consistently and implements the three new
// seam methods (Add, Remove, ListUsersForTenant), mirroring the real repo's
// return-shape contract: ListUsersForTenant returns each member as a tenancy.User
// whose Role is the PER-MEMBERSHIP role and whose identity fields come from the
// shared user fake.
func TestMembershipSeam_FakeBothDirections(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	t.Run("ListUsersForTenant returns members with the membership role", func(t *testing.T) {
		// Tenant A is seeded with adminA (admin) and memberA (member) memberships.
		members, err := env.memberships.ListUsersForTenant(ctx, env.tenantA.ID)
		require.NoError(t, err)

		byID := map[string]tenancy.User{}
		for _, u := range members {
			byID[u.ID] = u
		}
		require.Len(t, members, 2, "tenant A has exactly two members")
		assert.Equal(t, "admin", byID[env.adminA.ID].Role, "membership role surfaces, not legacy users.role")
		assert.Equal(t, "member", byID[env.memberA.ID].Role)
		// Identity fields come from the shared user fake (consistency check).
		assert.Equal(t, "admin@acme", byID[env.adminA.ID].Email)
		assert.Equal(t, env.tenantA.ID, byID[env.adminA.ID].TenantID)
	})

	t.Run("ListUsersForTenant never over-returns another tenant's members", func(t *testing.T) {
		members, err := env.memberships.ListUsersForTenant(ctx, env.tenantB.ID)
		require.NoError(t, err)
		require.Len(t, members, 1, "tenant B has exactly one member (adminB)")
		assert.Equal(t, env.adminB.ID, members[0].ID)
		assert.Equal(t, "admin", members[0].Role)
	})

	t.Run("Add upserts a membership (default role member) visible in both directions", func(t *testing.T) {
		// memberA joins tenant B with no explicit role -> defaults to "member".
		_, err := env.memberships.Add(ctx, tenancy.Membership{UserID: env.memberA.ID, TenantID: env.tenantB.ID})
		require.NoError(t, err)

		role, found, err := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantB.ID)
		require.NoError(t, err)
		require.True(t, found, "the new membership is visible to GetRole")
		assert.Equal(t, "member", role, "empty role defaults to member, mirroring the real repo")

		members, err := env.memberships.ListUsersForTenant(ctx, env.tenantB.ID)
		require.NoError(t, err)
		require.Len(t, members, 2, "tenant B now has adminB + memberA")

		// Re-adding with an explicit role updates it (UPSERT semantics).
		_, err = env.memberships.Add(ctx, tenancy.Membership{UserID: env.memberA.ID, TenantID: env.tenantB.ID, Role: "admin"})
		require.NoError(t, err)
		role, _, err = env.memberships.GetRole(ctx, env.memberA.ID, env.tenantB.ID)
		require.NoError(t, err)
		assert.Equal(t, "admin", role, "Add is an upsert: re-adding updates the role")
	})

	t.Run("Remove deletes exactly one membership, idempotently", func(t *testing.T) {
		// memberA was added to tenant B above; remove it.
		require.NoError(t, env.memberships.Remove(ctx, env.memberA.ID, env.tenantB.ID))
		_, found, err := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantB.ID)
		require.NoError(t, err)
		assert.False(t, found, "the membership is gone after Remove")

		// memberA's tenant-A membership is untouched.
		_, foundA, err := env.memberships.GetRole(ctx, env.memberA.ID, env.tenantA.ID)
		require.NoError(t, err)
		assert.True(t, foundA, "Remove deletes only the targeted (user,tenant) pair")

		// Double-remove is a no-op (idempotent).
		require.NoError(t, env.memberships.Remove(ctx, env.memberA.ID, env.tenantB.ID))
	})
}
