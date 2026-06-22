package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/types"
)

// TestRegistry_ForRepo_DistinctEnginesPerConfig — D-04/T-17-03: two repos in one
// tenant with DIFFERENT PatternSets get DISTINCT *Engine pointers, so one repo's
// category toggle cannot bleed into another repo's engine.
func TestRegistry_ForRepo_DistinctEnginesPerConfig(t *testing.T) {
	factory := func(string) (Store, error) { return newP9RegMemStore(), nil }
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	repoA, err := reg.ForRepo("acme", "repo-a", PatternSet{DisabledCategories: []types.Category{types.CategoryIPv4}})
	require.NoError(t, err)
	repoB, err := reg.ForRepo("acme", "repo-b", PatternSet{DisabledCategories: []types.Category{types.CategoryHostname}})
	require.NoError(t, err)

	assert.NotSame(t, repoA, repoB, "two repos with different configs must get distinct engines")
}

// TestRegistry_ForRepo_NoOverrideMatchesForTenant — D-04 Alt B: a repo whose
// resolved PatternSet equals the tenant default behaves IDENTICALLY to For(tenant)
// on the same input (same fake), even though it has its own cache entry. They
// also share the per-tenant store view (D-06).
func TestRegistry_ForRepo_NoOverrideMatchesForTenant(t *testing.T) {
	factory := func(string) (Store, error) { return newP9RegMemStore(), nil }
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	const ip = "10.42.3.15"

	tenantEng, err := reg.For("acme")
	require.NoError(t, err)
	tenantOut, err := tenantEng.Anonymize([]byte(ip))
	require.NoError(t, err)

	// No-override repo: same (empty) PatternSet as the tenant default.
	repoEng, err := reg.ForRepo("acme", "repo-c", PatternSet{})
	require.NoError(t, err)
	assert.NotSame(t, tenantEng, repoEng, "the repo engine is a distinct instance (its own cache entry)")

	repoOut, err := repoEng.Anonymize([]byte(ip))
	require.NoError(t, err)
	assert.Equal(t, string(tenantOut), string(repoOut),
		"a no-override repo must anonymize byte-identically to For(tenant) (Alt B)")

	// Shared store view (D-06): the value the tenant engine minted deanonymizes
	// through the no-override repo engine because they share the per-tenant store.
	restored, err := repoEng.Deanonymize(tenantOut)
	require.NoError(t, err)
	assert.Equal(t, ip, string(restored), "per-repo engines share the per-tenant store (D-06)")
}

// TestRegistry_ForRepo_CachesPerRepo — repeated ForRepo for the SAME (tenant,
// repo) returns the identical cached *Engine pointer.
func TestRegistry_ForRepo_CachesPerRepo(t *testing.T) {
	var calls int
	factory := func(string) (Store, error) {
		calls++
		return newP9RegMemStore(), nil
	}
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	e1, err := reg.ForRepo("acme", "repo-a", PatternSet{})
	require.NoError(t, err)
	e2, err := reg.ForRepo("acme", "repo-a", PatternSet{})
	require.NoError(t, err)

	assert.Same(t, e1, e2, "repeated ForRepo(same tenant, repo) must return the identical *Engine")
	assert.Equal(t, 1, calls, "the per-tenant store is built once and shared across repos")
}

// TestRegistry_ForRepo_SharesTenantStoreWithFor — the store factory is invoked
// once per TENANT even when both For and ForRepo are used: the per-repo engines
// share the per-tenant store view (D-06), keeping the bijection per-tenant.
func TestRegistry_ForRepo_SharesTenantStoreWithFor(t *testing.T) {
	var calls int
	factory := func(string) (Store, error) {
		calls++
		return newP9RegMemStore(), nil
	}
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	_, err = reg.For("acme")
	require.NoError(t, err)
	_, err = reg.ForRepo("acme", "repo-a", PatternSet{})
	require.NoError(t, err)
	_, err = reg.ForRepo("acme", "repo-b", PatternSet{})
	require.NoError(t, err)

	assert.Equal(t, 1, calls, "store factory invoked once per tenant; repos share the store view (D-06)")
}
