// tenant_provider.go provides the cache.RunnerProvider implementation that
// backs the tenant-scoped data-path (Phase 13A). It lives in internal/gateway
// rather than internal/pipeline because it must reference cache.Runner /
// cache.RunnerProvider AND construct *pipeline.Runner from an *engine.Registry:
// the gateway already imports all three (cache, pipeline, engine), whereas
// making pipeline import cache would couple the consumer-defined cache.Runner
// interface back into its implementer. The engine package itself imports
// neither pipeline nor cache, so no import cycle is introduced.
package gateway

import (
	"fmt"
	"sync"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/pipeline"
)

// registryRunnerProvider adapts an *engine.Registry to cache.RunnerProvider AND
// cache.RepoRunnerProvider (Phase 17). It returns pipeline.NewRunner(registry.
// For(tenantID)) cached per tenant, and pipeline.NewRunner(registry.ForRepo(
// tenantID, repoID, patterns)) cached per (tenant, repo) — the registry already
// caches the *Engine; this layer caches the *pipeline.Runner wrapper so repeated
// RunnerFor/RunnerForRepo calls return the identical Runner without re-wrapping.
//
// Per-tenant fingerprint: fingerprintFor is supplied by the wiring layer
// (main.go) so the cache/gateway packages stay free of the engine secret /
// pattern-set / mapcfg fingerprint computation. A tenant's cache must invalidate
// when ITS engine's fingerprint changes; the closure typically computes
// computePatternsFP(DeriveTenantSecret(master, tenantID), patterns).
//
// Per-repo extension (D-04): patternsForRepo + fingerprintForRepo are two
// OPTIONAL closures (also supplied by main.go, which owns the mapcfg resolver) so
// the gateway stays free of mapcfg/DB knowledge (consumer-defined interface). When
// BOTH are nil, the per-repo surface falls back to the tenant runner/fingerprint
// — the no-override byte-identical Alt B path. When supplied, patternsForRepo
// yields the repo's resolved engine.PatternSet (so registry.ForRepo builds the
// per-repo engine) and fingerprintForRepo folds the resolved-config hash so a
// toggle rotates the fingerprint.
type registryRunnerProvider struct {
	registry          *engine.Registry
	fingerprintFor    func(tenantID string) (string, error)
	patternsForRepo   func(tenantID, repoID string) (engine.PatternSet, error)
	fingerprintForRpo func(tenantID, repoID string) (string, error)
	// statsSinkForRepo, when non-nil, yields the per-(tenant,repo) stats sink the
	// per-repo runner reports its once-per-op substitution delta to (Phase 17,
	// D-06). It is supplied by main.go (which owns the mapcfg repo) so the gateway
	// package stays free of any mapcfg/DB import. When nil, RunnerForRepo builds a
	// plain (non-counting) runner — byte-identical, no stats.
	statsSinkForRepo func(tenantID, repoID string) pipeline.StatsSink

	mu          sync.Mutex
	runners     map[string]cache.Runner
	repoRunners map[string]cache.Runner // keyed "tenantID\x00repoID"
}

// repoRunnerKey is the composite cache key for a per-repo runner. The NUL
// separator keeps the (tenantID, repoID) keyspace disjoint from the tenant-only
// runners map and prevents "a"+"bc" colliding with "ab"+"c".
func repoRunnerKey(tenantID, repoID string) string { return tenantID + "\x00" + repoID }

// NewRegistryRunnerProvider builds a provider over an *engine.Registry and a
// per-tenant fingerprint function. registry and fingerprintFor are required. The
// per-repo closures (patternsForRepo, fingerprintForRepo) are OPTIONAL: pass nil
// for both to keep the per-repo surface byte-identical to the tenant path (Alt B,
// no-override). Supplying exactly one is rejected — they must be wired together so
// the per-repo engine and the per-repo fingerprint stay consistent. The returned
// provider satisfies cache.RunnerProvider and cache.RepoRunnerProvider and is
// safe for concurrent use.
func NewRegistryRunnerProvider(
	registry *engine.Registry,
	fingerprintFor func(tenantID string) (string, error),
	patternsForRepo func(tenantID, repoID string) (engine.PatternSet, error),
	fingerprintForRepo func(tenantID, repoID string) (string, error),
) (cache.RunnerProvider, error) {
	return NewRegistryRunnerProviderWithStats(registry, fingerprintFor, patternsForRepo, fingerprintForRepo, nil)
}

// NewRegistryRunnerProviderWithStats is NewRegistryRunnerProvider plus an OPTIONAL
// per-(tenant,repo) stats-sink factory (Phase 17, D-06). When statsSinkForRepo is
// non-nil, the per-repo runner is a counting runner whose success path reports the
// op's substitution delta to statsSinkForRepo(tenantID, repoID) (which main.go
// wires to mapcfg.MapcfgRepo.UpsertStats). When nil, the per-repo runner is the
// plain (non-counting) runner — byte-identical, no stats. The sink factory is the
// consumer-defined seam that keeps the gateway free of any mapcfg/DB import.
func NewRegistryRunnerProviderWithStats(
	registry *engine.Registry,
	fingerprintFor func(tenantID string) (string, error),
	patternsForRepo func(tenantID, repoID string) (engine.PatternSet, error),
	fingerprintForRepo func(tenantID, repoID string) (string, error),
	statsSinkForRepo func(tenantID, repoID string) pipeline.StatsSink,
) (cache.RunnerProvider, error) {
	if registry == nil {
		return nil, fmt.Errorf("gateway: runner provider requires a non-nil engine registry")
	}
	if fingerprintFor == nil {
		return nil, fmt.Errorf("gateway: runner provider requires a non-nil fingerprint function")
	}
	if (patternsForRepo == nil) != (fingerprintForRepo == nil) {
		return nil, fmt.Errorf("gateway: runner provider per-repo closures must be supplied together (both nil = Alt B fallback)")
	}
	return &registryRunnerProvider{
		registry:          registry,
		fingerprintFor:    fingerprintFor,
		patternsForRepo:   patternsForRepo,
		fingerprintForRpo: fingerprintForRepo,
		statsSinkForRepo:  statsSinkForRepo,
		runners:           make(map[string]cache.Runner),
		repoRunners:       make(map[string]cache.Runner),
	}, nil
}

// RunnerFor returns the tenant's pipeline runner, building it on first use from
// the tenant's engine. A registry failure (e.g. transient store-factory error)
// is wrapped and returned so the tenant-scoped cache Get fails closed; nothing
// is cached on failure so a later retry can succeed.
func (p *registryRunnerProvider) RunnerFor(tenantID string) (cache.Runner, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if r, ok := p.runners[tenantID]; ok {
		return r, nil
	}
	eng, err := p.registry.For(tenantID)
	if err != nil {
		return nil, fmt.Errorf("gateway: engine for tenant %s: %w", tenantID, err)
	}
	r := pipeline.NewRunner(eng)
	p.runners[tenantID] = r
	return r, nil
}

// FingerprintFor returns the tenant's pattern/secret fingerprint via the wiring
// closure. An error is wrapped and surfaced so the tenant-scoped cache Get fails
// closed rather than serving with a wrong/empty fingerprint.
func (p *registryRunnerProvider) FingerprintFor(tenantID string) (string, error) {
	fp, err := p.fingerprintFor(tenantID)
	if err != nil {
		return "", fmt.Errorf("gateway: fingerprint for tenant %s: %w", tenantID, err)
	}
	return fp, nil
}

// RunnerForRepo returns the (tenant, repo) pipeline runner (D-04). When no
// per-repo closures are wired it falls back to the tenant runner (Alt B
// byte-identical no-override path). Otherwise it resolves the repo's PatternSet
// via patternsForRepo and builds pipeline.NewRunner(registry.ForRepo(...)),
// cached per (tenant, repo) so two repos with different resolved patterns get
// DISTINCT runners (cross-repo isolation) and repeated calls return the identical
// Runner. Nothing is cached on failure so a later retry can succeed.
func (p *registryRunnerProvider) RunnerForRepo(tenantID, repoID string) (cache.Runner, error) {
	if p.patternsForRepo == nil {
		// Alt B: no per-repo dimension wired — use the tenant runner verbatim so
		// the no-override clone is byte-identical to the per-tenant path.
		return p.RunnerFor(tenantID)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	key := repoRunnerKey(tenantID, repoID)
	if r, ok := p.repoRunners[key]; ok {
		return r, nil
	}
	set, err := p.patternsForRepo(tenantID, repoID)
	if err != nil {
		return nil, fmt.Errorf("gateway: patterns for repo %s/%s: %w", tenantID, repoID, err)
	}
	eng, err := p.registry.ForRepo(tenantID, repoID, set)
	if err != nil {
		return nil, fmt.Errorf("gateway: engine for repo %s/%s: %w", tenantID, repoID, err)
	}
	// Phase 17 (D-06): when a stats-sink factory is wired, the per-repo runner is a
	// counting runner whose success path upserts mapping_stats once per git op via
	// the per-(tenant,repo) sink. Otherwise it is the plain runner (byte-identical).
	var r cache.Runner
	if p.statsSinkForRepo != nil {
		r = pipeline.NewCountingRunner(eng, p.statsSinkForRepo(tenantID, repoID))
	} else {
		r = pipeline.NewRunner(eng)
	}
	p.repoRunners[key] = r
	return r, nil
}

// FingerprintForRepo returns the (tenant, repo) fingerprint (D-04). When no
// per-repo closures are wired it falls back to the tenant fingerprint (Alt B), so
// a no-override repo's cache stays warm at the tenant default. Otherwise it folds
// the resolved-config hash via fingerprintForRepo so a per-repo toggle rotates the
// fingerprint and the next clone re-anonymizes (SC#2). A wrapped error fails the
// per-repo Get closed.
func (p *registryRunnerProvider) FingerprintForRepo(tenantID, repoID string) (string, error) {
	if p.fingerprintForRpo == nil {
		return p.FingerprintFor(tenantID)
	}
	fp, err := p.fingerprintForRpo(tenantID, repoID)
	if err != nil {
		return "", fmt.Errorf("gateway: fingerprint for repo %s/%s: %w", tenantID, repoID, err)
	}
	return fp, nil
}
