package tenancy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTokenRepo_FindByHash_PopulatesStatus locks the MGMT-04 / SC#4 fix: the
// per-request auth lookup FindByHash must populate the principal's Tenant.Status
// and User.Status from the DB, so the management-API guard requireActiveTenant
// (which branches on p.Tenant.Status == "suspended") can actually fire. The
// regression it guards: FindByHash used to omit u.status / n.status from the
// SELECT, so a suspended org's API mutations were never blocked.
//
// Real-Postgres only (reuses the store_test.go testcontainer harness): create a
// tenant, flip it to "suspended" via TenantRepo.SetStatus, create a user
// (defaults to "active") + a token, then resolve the token by hash and assert
// the tenant comes back "suspended" AND the user comes back "active".
func TestTokenRepo_FindByHash_PopulatesStatus(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()

	tenants := NewTenantRepo(pool)
	tenant, err := tenants.Create(ctx, Tenant{Slug: "susp", Name: "Suspended Org"})
	require.NoError(t, err)

	// Suspend the org — the single-column soft flag the API guard reads.
	require.NoError(t, tenants.SetStatus(ctx, tenant.ID, "suspended"))

	// User defaults to status "active" on Create (store.go UserRepo.Create).
	user, err := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@susp.test"})
	require.NoError(t, err)
	require.Equal(t, "active", user.Status, "user defaults to active on create")

	tokens := NewTokenRepo(pool)
	raw, err := GenerateToken()
	require.NoError(t, err)
	exp := time.Now().Add(24 * time.Hour)
	_, err = tokens.Create(ctx, Token{
		UserID: user.ID, TokenHash: HashToken(raw), Name: "ci", ExpiresAt: &exp,
	})
	require.NoError(t, err)

	tok, u, n, err := tokens.FindByHash(ctx, HashToken(raw))
	require.NoError(t, err)
	require.NotNil(t, tok, "known hash must resolve a token")
	require.NotNil(t, u, "known hash must resolve a user")
	require.NotNil(t, n, "known hash must resolve a tenant")

	// The fix: status flows through the join into the returned principal.
	assert.Equal(t, "suspended", n.Status, "tenant status must be selected + scanned (MGMT-04 guard depends on it)")
	assert.Equal(t, "active", u.Status, "user status must be selected + scanned (non-empty)")
	assert.NotEmpty(t, u.Status, "user status must never be empty after FindByHash")
}
