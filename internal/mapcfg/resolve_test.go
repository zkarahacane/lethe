package mapcfg

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/types"
)

// TestResolve_InheritedDrivenByRowPresence — D-02/SC#1: Inherited is true exactly
// when there is no repo override row, regardless of field values.
func TestResolve_InheritedDrivenByRowPresence(t *testing.T) {
	org := &Config{Scope: "org-wide", DisabledCategories: []string{"ipv4"}}

	// No repo row -> inheriting the org defaults.
	rc := Resolve(nil, org)
	assert.True(t, rc.Inherited, "no repo row -> Inherited (using org defaults)")
	assert.Equal(t, "org-wide", rc.Scope)
	assert.Equal(t, []string{"ipv4"}, rc.DisabledCategories)

	// A repo row whose fields HAPPEN to equal the org defaults is still NOT
	// inherited — presence, not field-compare, drives the indicator.
	repoRow := &Config{Scope: "org-wide", DisabledCategories: []string{"ipv4"}}
	rc = Resolve(repoRow, org)
	assert.False(t, rc.Inherited, "a present repo row is an override even if values match")
}

// TestResolve_ThreeLevelMerge — repo override unions onto the org default; the
// repo scalar Scope wins; lists are deduped and sorted for determinism.
func TestResolve_ThreeLevelMerge(t *testing.T) {
	org := &Config{
		Scope:                  "org-wide",
		DisabledCategories:     []string{"ipv4"},
		Allowlist:              []string{"org.internal"},
		ExtraFQDNTLDs:          []string{".corp"},
		ExtraNamespaceSuffixes: []string{"perf"},
	}
	repoRow := &Config{
		Scope:                  "repo-specific",
		DisabledCategories:     []string{"hostname", "ipv4"}, // ipv4 duplicated across levels
		Allowlist:              []string{"repo.internal"},
		ExtraFQDNTLDs:          []string{".lan"},
		ExtraNamespaceSuffixes: []string{"bench"},
	}

	rc := Resolve(repoRow, org)

	assert.False(t, rc.Inherited)
	assert.Equal(t, "repo-specific", rc.Scope, "repo scalar wins over org")
	// Unioned + deduped + sorted.
	assert.Equal(t, []string{"hostname", "ipv4"}, rc.DisabledCategories)
	assert.Equal(t, []string{"org.internal", "repo.internal"}, rc.Allowlist)
	assert.Equal(t, []string{".corp", ".lan"}, rc.ExtraFQDNTLDs)
	assert.Equal(t, []string{"bench", "perf"}, rc.ExtraNamespaceSuffixes)
}

// TestResolve_BothNil_IsEngineDefaults — a brand-new tenant with no config at all
// resolves to the empty (compiled engine defaults) config; nothing disabled.
func TestResolve_BothNil_IsEngineDefaults(t *testing.T) {
	rc := Resolve(nil, nil)
	assert.True(t, rc.Inherited)
	assert.Empty(t, rc.DisabledCategories)
	assert.Empty(t, rc.Allowlist)
	assert.Empty(t, rc.ExtraFQDNTLDs)
	assert.Empty(t, rc.ExtraNamespaceSuffixes)
	assert.Equal(t, "", rc.Scope)
}

// TestResolve_Deterministic — repeated resolves of the same inputs produce the
// byte-identical ordered output (the wave-2 fingerprint hashes this, so a stable
// order is mandatory).
func TestResolve_Deterministic(t *testing.T) {
	org := &Config{Allowlist: []string{"z.internal", "a.internal", "m.internal"}}
	repoRow := &Config{Allowlist: []string{"b.internal", "a.internal"}}

	first := Resolve(repoRow, org)
	for i := 0; i < 20; i++ {
		got := Resolve(repoRow, org)
		assert.Equal(t, first.Allowlist, got.Allowlist, "resolve output must be stable across runs")
	}
	assert.Equal(t, []string{"a.internal", "b.internal", "m.internal", "z.internal"}, first.Allowlist)
}

// TestResolvedConfig_PatternSet — the conversion to engine.PatternSet maps the
// category names to engine.Category and carries the additive lists across.
func TestResolvedConfig_PatternSet(t *testing.T) {
	rc := Resolve(&Config{
		DisabledCategories:     []string{"ipv4", "hostname"},
		Allowlist:              []string{"x.internal"},
		ExtraFQDNTLDs:          []string{".corp"},
		ExtraNamespaceSuffixes: []string{"perf"},
	}, nil)

	ps := rc.PatternSet()
	require.Len(t, ps.DisabledCategories, 2)
	assert.Contains(t, ps.DisabledCategories, types.CategoryHostname)
	assert.Contains(t, ps.DisabledCategories, types.CategoryIPv4)
	assert.Equal(t, []string{"x.internal"}, ps.AllowlistAdditions)
	assert.Equal(t, []string{".corp"}, ps.ExtraFQDNTLDs)
	assert.Equal(t, []string{"perf"}, ps.ExtraNamespaceSuffixes)

	// The PatternSet must build a real engine without error (validation: TLDs
	// start with '.', allowlist entries non-empty).
	store := newResolveTestStore()
	_, err := engine.NewWithPatterns([]byte("resolve-test-secret"), store, ps)
	require.NoError(t, err, "resolved PatternSet must produce a valid engine")
}

// newResolveTestStore is a throwaway in-memory engine.Store for the PatternSet
// build check above (the resolve suite is otherwise DB-free).
func newResolveTestStore() engine.Store { return &resolveMemStore{m: map[string]types.Entry{}} }

type resolveMemStore struct{ m map[string]types.Entry }

func (s *resolveMemStore) Get(o string) (string, bool, error) {
	e, ok := s.m[o]
	return e.Fake, ok, nil
}
func (s *resolveMemStore) GetReverse(string) (string, bool, error) { return "", false, nil }
func (s *resolveMemStore) Put(o, f string, c types.Category) error {
	s.m[o] = types.Entry{Original: o, Fake: f, Category: c}
	return nil
}
func (s *resolveMemStore) List() ([]types.Entry, error)            { return nil, nil }
func (s *resolveMemStore) Export() (map[string]types.Entry, error) { return s.m, nil }
func (s *resolveMemStore) Close() error                            { return nil }
