package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/types"
)

// clusterLocalFQDN is a K8s in-cluster DNS name the FQDN detector masks by
// default (it ends in the internal TLD `.local` and has >=3 labels). Adding
// `cluster.local` to the allowlist must suppress it — the live config-staleness
// bug was that this suppression had NO effect because ForRepo returned the
// engine built on first use (empty allowlist) from cache.
const clusterLocalFQDN = "front-end.ns.svc.cluster.local"

// TestRegistry_ForRepo_CacheHitSamePatterns — same (tenant, repo) with the SAME
// PatternSet returns the identical *Engine pointer (cache hit). This is the
// unchanged-config contract: no rebuild when nothing changed.
func TestRegistry_ForRepo_CacheHitSamePatterns(t *testing.T) {
	var storeCalls int
	factory := func(string) (Store, error) {
		storeCalls++
		return newP9RegMemStore(), nil
	}
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	patternsA := PatternSet{AllowlistAdditions: []string{"cluster.local"}}

	e1, err := reg.ForRepo("acme", "repo-a", patternsA)
	require.NoError(t, err)
	e2, err := reg.ForRepo("acme", "repo-a", patternsA)
	require.NoError(t, err)

	assert.Same(t, e1, e2, "same (tenant, repo, PatternSet) must return the identical cached *Engine")
	assert.Equal(t, 1, storeCalls, "the per-tenant store is built once on cache hit")
}

// TestRegistry_ForRepo_RebuildsOnConfigChange — THE regression test for the
// config-staleness bug. The same (tenant, repo) called first with an empty
// allowlist then with `cluster.local` added must return a DIFFERENT *Engine
// whose behavior reflects the new config: the cluster-local FQDN is masked by
// engine A (empty allowlist) and suppressed (allowlisted) by engine B. Before
// the fix, ForRepo ignored the PatternSet and returned the stale engine A, so
// the operator's allowlist change had no effect until gateway restart.
func TestRegistry_ForRepo_RebuildsOnConfigChange(t *testing.T) {
	factory := func(string) (Store, error) { return newP9RegMemStore(), nil }
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	// First use: empty allowlist (the engine built on first ForRepo).
	engA, err := reg.ForRepo("acme", "repo-a", PatternSet{})
	require.NoError(t, err)

	occA, err := engA.Detect([]byte(clusterLocalFQDN))
	require.NoError(t, err)
	require.Len(t, occA, 1, "empty allowlist: the cluster-local FQDN must be detected (masked)")
	assert.Equal(t, clusterLocalFQDN, occA[0].Value)
	assert.Equal(t, types.CategoryFQDN, occA[0].Category)

	// Operator adds cluster.local to the allowlist via the mapping-config API.
	patternsB := PatternSet{AllowlistAdditions: []string{"cluster.local"}}
	engB, err := reg.ForRepo("acme", "repo-a", patternsB)
	require.NoError(t, err)

	assert.NotSame(t, engA, engB,
		"a changed PatternSet must REBUILD the per-repo engine, not return the stale cached one")

	occB, err := engB.Detect([]byte(clusterLocalFQDN))
	require.NoError(t, err)
	assert.Empty(t, occB,
		"after allowlisting cluster.local, the FQDN must be suppressed — the config change takes effect immediately (bug fixed)")
}

// TestRegistry_ForRepo_ToggleBackRebuildsToA — toggling config A -> B -> A must
// return an engine that again behaves like A (a fresh rebuild), never a stale B.
// Bounded cache: the entry is replaced each time, so going back to A produces an
// A-behaving engine rather than the leftover B.
func TestRegistry_ForRepo_ToggleBackRebuildsToA(t *testing.T) {
	factory := func(string) (Store, error) { return newP9RegMemStore(), nil }
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	patternsA := PatternSet{}                                              // empty allowlist: FQDN masked
	patternsB := PatternSet{AllowlistAdditions: []string{"cluster.local"}} // allowlisted: suppressed

	engA1, err := reg.ForRepo("acme", "repo-a", patternsA)
	require.NoError(t, err)

	_, err = reg.ForRepo("acme", "repo-a", patternsB)
	require.NoError(t, err)

	engA2, err := reg.ForRepo("acme", "repo-a", patternsA)
	require.NoError(t, err)

	assert.NotSame(t, engA1, engA2,
		"toggling A -> B -> A rebuilds (the B engine replaced A in the cache, so A is rebuilt fresh)")

	occ, err := engA2.Detect([]byte(clusterLocalFQDN))
	require.NoError(t, err)
	require.Len(t, occ, 1,
		"the rebuilt A engine must behave like A (FQDN masked), not like a stale B (suppressed)")
	assert.Equal(t, clusterLocalFQDN, occ[0].Value)
}

// TestRegistry_ForRepo_DistinctReposUnaffectedByRebuild — rebuilding one repo's
// engine on a config change must not disturb a sibling repo's cached engine
// (distinct composite keys; T-17-03 isolation preserved by the fix).
func TestRegistry_ForRepo_DistinctReposUnaffectedByRebuild(t *testing.T) {
	factory := func(string) (Store, error) { return newP9RegMemStore(), nil }
	reg, err := NewRegistry([]byte("master"), PatternSet{}, factory)
	require.NoError(t, err)

	siblingFirst, err := reg.ForRepo("acme", "repo-b", PatternSet{})
	require.NoError(t, err)

	// repo-a goes through a config change (forces a rebuild on its own key).
	_, err = reg.ForRepo("acme", "repo-a", PatternSet{})
	require.NoError(t, err)
	_, err = reg.ForRepo("acme", "repo-a", PatternSet{AllowlistAdditions: []string{"cluster.local"}})
	require.NoError(t, err)

	// repo-b with its unchanged config is still a cache hit on the same pointer.
	siblingAgain, err := reg.ForRepo("acme", "repo-b", PatternSet{})
	require.NoError(t, err)
	assert.Same(t, siblingFirst, siblingAgain,
		"a sibling repo's cached engine must be untouched by another repo's rebuild")
}

// TestPatternSetFingerprint_OrderIndependent — two PatternSets that differ only
// in slice element order (and duplicates) must produce the SAME fingerprint, so
// a config that is semantically identical but serialized in a different order is
// a cache HIT (no needless rebuild).
func TestPatternSetFingerprint_OrderIndependent(t *testing.T) {
	a := PatternSet{
		ExtraFQDNTLDs:          []string{".alpha", ".beta"},
		AllowlistAdditions:     []string{"a.local", "b.local"},
		ExtraNamespaceSuffixes: []string{"perf", "soak"},
		CustomTerms:            []string{"prometheus", "grafana"},
		DisabledCategories:     []types.Category{types.CategoryIPv4, types.CategoryHostname},
	}
	b := PatternSet{
		ExtraFQDNTLDs:          []string{".beta", ".alpha", ".alpha"}, // reordered + dup
		AllowlistAdditions:     []string{"b.local", "a.local"},
		ExtraNamespaceSuffixes: []string{"soak", "perf"},
		CustomTerms:            []string{"grafana", "prometheus"},
		DisabledCategories:     []types.Category{types.CategoryHostname, types.CategoryIPv4},
	}

	assert.Equal(t, patternSetFingerprint(a), patternSetFingerprint(b),
		"fingerprint must be independent of slice element order and duplicates")
}

// TestPatternSetFingerprint_DistinguishesEveryField — a change in ANY
// detection/anonymization-affecting field must rotate the fingerprint, so the
// cache rebuilds when (and only when) behavior would change. Also asserts an
// empty PatternSet has a stable, distinct baseline.
func TestPatternSetFingerprint_DistinguishesEveryField(t *testing.T) {
	base := PatternSet{}
	baseFP := patternSetFingerprint(base)

	cases := map[string]PatternSet{
		"ExtraFQDNTLDs":          {ExtraFQDNTLDs: []string{".myco"}},
		"AllowlistAdditions":     {AllowlistAdditions: []string{"cluster.local"}},
		"ExtraNamespaceSuffixes": {ExtraNamespaceSuffixes: []string{"perf"}},
		"CustomTerms":            {CustomTerms: []string{"prometheus"}},
		"DisabledCategories":     {DisabledCategories: []types.Category{types.CategoryIPv4}},
	}

	seen := map[string]string{baseFP: "empty"}
	for field, set := range cases {
		fp := patternSetFingerprint(set)
		assert.NotEqual(t, baseFP, fp, "changing %s must rotate the fingerprint", field)
		if other, dup := seen[fp]; dup {
			t.Errorf("fingerprint collision: %s collides with %s (fp=%s)", field, other, fp)
		}
		seen[fp] = field
	}
}

// TestPatternSetFingerprint_NoCrossFieldCollision — the same value in different
// fields must NOT produce the same fingerprint (the per-field separator does its
// job): allowlisting "x" is not the same config as a custom-term "x".
func TestPatternSetFingerprint_NoCrossFieldCollision(t *testing.T) {
	asAllow := patternSetFingerprint(PatternSet{AllowlistAdditions: []string{"x"}})
	asTerm := patternSetFingerprint(PatternSet{CustomTerms: []string{"x"}})
	assert.NotEqual(t, asAllow, asTerm,
		"the same literal in different PatternSet fields must fingerprint differently")
}
