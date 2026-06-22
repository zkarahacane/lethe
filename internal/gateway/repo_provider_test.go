// repo_provider_test.go exercises the per-repo surface of the
// registryRunnerProvider (Phase 17): two repos in one tenant with DIFFERENT
// resolved PatternSets get DISTINCT pipeline runners (cross-repo engine
// isolation, T-17-05), a no-override provider (nil per-repo closures) returns the
// tenant runner verbatim (Alt B byte-identical), the per-repo fingerprint is
// sourced from the wired closure (toggle rotation), and a one-sided per-repo
// closure pair is rejected at construction.
package gateway_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/gateway"
)

// buildRepoTestRegistry builds a registry whose newStore hands each tenant an
// isolated in-memory store, mirroring build2TenantRegistry but returning the
// master + registry so the test can construct its own per-repo closures.
func buildRepoTestRegistry(t *testing.T) *engine.Registry {
	t.Helper()
	master := []byte("phase-17-repo-provider-master-secret-32!")

	var mu sync.Mutex
	stores := make(map[string]*tenantMemStore)
	newStore := func(tenantID string) (engine.Store, error) {
		mu.Lock()
		defer mu.Unlock()
		s, ok := stores[tenantID]
		if !ok {
			s = newTenantMemStore()
			stores[tenantID] = s
		}
		return s, nil
	}

	reg, err := engine.NewRegistry(master, engine.PatternSet{}, newStore)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reg.Close() })
	return reg
}

// TestRunnerForRepo_DistinctRunnersForDifferentPatterns proves two repos in the
// SAME tenant with DIFFERENT resolved PatternSets get DISTINCT runners — the
// cross-repo isolation guarantee. A toggled-off category in repo-2 must not be
// shared with repo-1's engine.
func TestRunnerForRepo_DistinctRunnersForDifferentPatterns(t *testing.T) {
	reg := buildRepoTestRegistry(t)

	patternsForRepo := func(tenantID, repoID string) (engine.PatternSet, error) {
		if repoID == "repo-2" {
			// repo-2 disables IPv4 — a per-repo override.
			return engine.PatternSet{DisabledCategories: []engine.Category{engine.CategoryIPv4}}, nil
		}
		return engine.PatternSet{}, nil
	}
	fpForRepo := func(tenantID, repoID string) (string, error) { return "fp-" + tenantID + "-" + repoID, nil }
	fpFor := func(tenantID string) (string, error) { return "fp-" + tenantID, nil }

	p, err := gateway.NewRegistryRunnerProvider(reg, fpFor, patternsForRepo, fpForRepo)
	require.NoError(t, err)
	rp, ok := p.(cache.RepoRunnerProvider)
	require.True(t, ok, "provider must implement RepoRunnerProvider")

	r1, err := rp.RunnerForRepo("tenant-a", "repo-1")
	require.NoError(t, err)
	r2, err := rp.RunnerForRepo("tenant-a", "repo-2")
	require.NoError(t, err)

	assert.NotSame(t, r1, r2, "two repos with different resolved patterns must get distinct runners")

	// Caching: the same (tenant, repo) returns the IDENTICAL runner.
	r1again, err := rp.RunnerForRepo("tenant-a", "repo-1")
	require.NoError(t, err)
	assert.Same(t, r1, r1again, "same (tenant, repo) must return the cached runner")

	// Per-repo fingerprints are distinct and sourced from the wired closure.
	fp1, err := rp.FingerprintForRepo("tenant-a", "repo-1")
	require.NoError(t, err)
	fp2, err := rp.FingerprintForRepo("tenant-a", "repo-2")
	require.NoError(t, err)
	assert.Equal(t, "fp-tenant-a-repo-1", fp1)
	assert.Equal(t, "fp-tenant-a-repo-2", fp2)
	assert.NotEqual(t, fp1, fp2)
}

// TestRunnerForRepo_NoOverrideReturnsTenantRunner proves a provider with NIL
// per-repo closures falls back to the tenant runner + tenant fingerprint for the
// per-repo surface — the Alt B byte-identical no-override path.
func TestRunnerForRepo_NoOverrideReturnsTenantRunner(t *testing.T) {
	reg := buildRepoTestRegistry(t)
	fpFor := func(tenantID string) (string, error) { return "tfp-" + tenantID, nil }

	p, err := gateway.NewRegistryRunnerProvider(reg, fpFor, nil, nil)
	require.NoError(t, err)
	rp, ok := p.(cache.RepoRunnerProvider)
	require.True(t, ok, "provider must implement RepoRunnerProvider even in Alt B")

	tenantRunner, err := p.RunnerFor("tenant-a")
	require.NoError(t, err)
	repoRunner, err := rp.RunnerForRepo("tenant-a", "repo-1")
	require.NoError(t, err)
	assert.Same(t, tenantRunner, repoRunner,
		"no-override repo must reuse the tenant runner (Alt B byte-identical)")

	tenantFP, err := p.FingerprintFor("tenant-a")
	require.NoError(t, err)
	repoFP, err := rp.FingerprintForRepo("tenant-a", "repo-1")
	require.NoError(t, err)
	assert.Equal(t, tenantFP, repoFP,
		"no-override repo must reuse the tenant fingerprint so its cache stays warm")
}

// TestNewRegistryRunnerProvider_OneSidedRepoClosuresRejected proves the per-repo
// closures must be wired together — supplying exactly one is a programmer error
// caught at construction (the engine and the fingerprint would otherwise diverge).
func TestNewRegistryRunnerProvider_OneSidedRepoClosuresRejected(t *testing.T) {
	reg := buildRepoTestRegistry(t)
	fpFor := func(string) (string, error) { return "fp", nil }
	patternsForRepo := func(string, string) (engine.PatternSet, error) { return engine.PatternSet{}, nil }

	_, err := gateway.NewRegistryRunnerProvider(reg, fpFor, patternsForRepo, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-repo closures must be supplied together")

	fpForRepo := func(string, string) (string, error) { return "fp", nil }
	_, err = gateway.NewRegistryRunnerProvider(reg, fpFor, nil, fpForRepo)
	require.Error(t, err)
}
