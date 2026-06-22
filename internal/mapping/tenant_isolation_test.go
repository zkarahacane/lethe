// Package mapping_test — tenant-isolation integration tests (Phase 9).
//
// These exercise PostgresStore.ForTenant views together with the engine
// Registry against a live Postgres to prove the Phase 9 success criteria:
//
//   - Isolation: the same original under two tenants yields different fakes.
//   - No cross-substitution: tenant A's Deanonymize never substitutes a fake
//     minted under tenant B.
//   - Per-tenant bijection: bijection holds within a tenant; the same fake may
//     appear across two tenants without collision.
//
// They reuse the TestMain / skipIfNoPostgres / exportPGEnv harness defined in
// postgres_test.go (same mapping_test package) so the testcontainers gate is
// shared and `go test ./...` stays green without Docker.
package mapping_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// openRootStore opens a fresh root PostgresStore, registers Close cleanup, and
// truncates the mappings table so prior tests cannot shape results. The root
// owns the pool; ForTenant views over it must NOT be closed via the pool.
func openRootStore(t *testing.T) *mapping.PostgresStore {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	root, err := mapping.NewPostgresStore(context.Background())
	require.NoError(t, err, "NewPostgresStore failed against testcontainers DSN")
	t.Cleanup(func() { _ = root.Close() })
	truncateMappings(t, dsn)
	return root
}

// TestForTenant_NilOnEmpty — ForTenant("") is a programming-error guard that
// returns nil so callers never silently bind queries to an empty tenant.
func TestForTenant_NilOnEmpty(t *testing.T) {
	root := openRootStore(t)
	assert.Nil(t, root.ForTenant(""), `ForTenant("") must return nil`)
	assert.NotNil(t, root.ForTenant("acme"), "ForTenant(non-empty) must return a view")
}

// TestForTenant_ViewCloseIsNoop — closing a view must NOT tear down the shared
// pool; the root and other views keep working afterwards.
func TestForTenant_ViewCloseIsNoop(t *testing.T) {
	root := openRootStore(t)
	view := root.ForTenant("acme")
	require.NotNil(t, view)

	require.NoError(t, view.Close(), "view Close must be a no-op returning nil")
	require.NoError(t, view.Close(), "view Close must remain idempotent")

	// Pool still alive: a fresh view over the same root can read/write.
	view2 := root.ForTenant("acme")
	require.NotNil(t, view2)
	require.NoError(t, view2.Put("x.prod.internal", "fake.x.internal", mapping.CategoryFQDN),
		"shared pool must still be usable after a view Close")
}

// TestForTenant_StoreIsolation — at the store layer, the same (original, fake)
// can be written under two tenants, each tenant sees only its own rows, and a
// fake minted in tenant A is invisible to tenant B's GetReverse.
func TestForTenant_StoreIsolation(t *testing.T) {
	root := openRootStore(t)
	acme := root.ForTenant("acme")
	globex := root.ForTenant("globex")
	require.NotNil(t, acme)
	require.NotNil(t, globex)

	const original = "payment-service-prod"
	require.NoError(t, acme.Put(original, "acme-fake-prod", mapping.CategoryNamespace))
	require.NoError(t, globex.Put(original, "globex-fake-prod", mapping.CategoryNamespace))

	// Each tenant sees only its own forward mapping.
	fakeA, found, err := acme.Get(original)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "acme-fake-prod", fakeA)

	fakeG, found, err := globex.Get(original)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "globex-fake-prod", fakeG)

	// No cross-substitution: acme's fake is invisible to globex's reverse view.
	_, found, err = globex.GetReverse("acme-fake-prod")
	require.NoError(t, err)
	assert.False(t, found, "tenant B must not resolve a fake minted by tenant A")

	// List is tenant-scoped.
	listA, err := acme.List()
	require.NoError(t, err)
	assert.Len(t, listA, 1)
	assert.Equal(t, "acme-fake-prod", listA[0].Fake)
}

// TestForTenant_SameFakeAcrossTenants — the per-tenant bijection (UNIQUE
// (tenant_id, fake)) allows the SAME fake to legitimately exist under two
// tenants without colliding, while still rejecting a duplicate fake WITHIN a
// tenant.
func TestForTenant_SameFakeAcrossTenants(t *testing.T) {
	root := openRootStore(t)
	acme := root.ForTenant("acme")
	globex := root.ForTenant("globex")

	const sharedFake = "shared-fake.internal"
	require.NoError(t, acme.Put("acme-original.internal", sharedFake, mapping.CategoryFQDN))
	require.NoError(t, globex.Put("globex-original.internal", sharedFake, mapping.CategoryFQDN),
		"same fake under a different tenant must be allowed (per-tenant bijection)")

	// Within a tenant, the same fake for a different original is still rejected.
	err := acme.Put("acme-other.internal", sharedFake, mapping.CategoryFQDN)
	require.Error(t, err, "duplicate fake within a tenant must be rejected")
	assert.Contains(t, err.Error(), "bijection violation",
		"intra-tenant bijection must still fire")
}

// TestRegistry_PostgresIsolation — the end-to-end Phase 9 criterion: two
// registry engines (one per tenant) over ForTenant views of one root pool.
// Same original anonymizes to different fakes per tenant, and tenant A's
// Deanonymize never substitutes tenant B's fake.
func TestRegistry_PostgresIsolation(t *testing.T) {
	root := openRootStore(t)

	// newStore wraps the root's ForTenant — exactly the production wiring.
	newStore := func(tenantID string) (engine.Store, error) {
		view := root.ForTenant(tenantID)
		if view == nil {
			return nil, assertNilTenant(tenantID)
		}
		return view, nil
	}

	reg, err := engine.NewRegistry([]byte("master-secret"), engine.PatternSet{}, newStore)
	require.NoError(t, err)
	// Registry.Close sweeps the views (no-op Close); the root closes the pool
	// via the openRootStore cleanup. Order: registry first, then root.
	t.Cleanup(func() { _ = reg.Close() })

	acme, err := reg.For("acme")
	require.NoError(t, err)
	globex, err := reg.For("globex")
	require.NoError(t, err)

	const original = "app.prod.company.internal"
	// Phase 26 ("the vanne"): Anonymize is a pure store-driven sweep — freeze the
	// original into each tenant's store first. The per-tenant secrets make Mint
	// derive DIFFERENT fakes, which is the isolation property under test.
	_, err = acme.Mint(original, engine.CategoryFQDN)
	require.NoError(t, err)
	_, err = globex.Mint(original, engine.CategoryFQDN)
	require.NoError(t, err)

	encA, err := acme.Anonymize([]byte(original))
	require.NoError(t, err)
	encG, err := globex.Anonymize([]byte(original))
	require.NoError(t, err)

	assert.NotEqual(t, original, string(encA))
	assert.NotEqual(t, string(encA), string(encG),
		"same original under two tenants must yield different fakes")

	// Round-trip within each tenant.
	decA, err := acme.Deanonymize(encA)
	require.NoError(t, err)
	assert.Equal(t, original, string(decA), "tenant A round-trip must restore the original")

	decG, err := globex.Deanonymize(encG)
	require.NoError(t, err)
	assert.Equal(t, original, string(decG), "tenant B round-trip must restore the original")

	// No cross-substitution: tenant A deanonymizing tenant B's ciphertext must
	// NOT resolve B's fake (A's store has no row for it), so B's fake passes
	// through unchanged rather than being mapped to A's original.
	crossA, err := acme.Deanonymize(encG)
	require.NoError(t, err)
	assert.Equal(t, string(encG), string(crossA),
		"tenant A must not substitute a fake minted under tenant B")
	assert.NotEqual(t, original, string(crossA),
		"tenant A must not recover tenant B's original from B's fake")
}

// assertNilTenant builds the error returned when a tenant id is empty inside the
// registry factory — kept tiny so the closure stays readable.
func assertNilTenant(tenantID string) error {
	return &nilTenantError{tenantID: tenantID}
}

type nilTenantError struct{ tenantID string }

func (e *nilTenantError) Error() string {
	return "tenant id produced a nil store view: " + e.tenantID
}
