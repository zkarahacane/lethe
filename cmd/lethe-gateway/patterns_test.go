// patterns_test.go — locks the D-06 custom_terms config→engine wiring added to
// mergePatterns + computePatternsFP (06.1-04). Package main, in-package so it
// can call the unexported mergePatterns/computePatternsFP directly, mirroring
// the construction style of the existing mergePatterns tests in main_test.go.
package main

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
)

// TestMergePatterns_CustomTerms proves the D-06 wiring: custom_terms fold from
// global + every overlay into engine.PatternSet.CustomTerms (sorted, deduped,
// nil-for-empty), and that a term change rotates the patterns fingerprint while
// an empty term set leaves it unchanged (cache-invalidation correctness).
func TestMergePatterns_CustomTerms(t *testing.T) {
	t.Run("global+overlay fold to sorted-deduped union", func(t *testing.T) {
		cfg := &config.Config{
			Global: config.GlobalConfig{
				Patterns: config.PatternConfig{
					CustomTerms: []string{"beta", "alpha"},
				},
			},
			Overlays: map[string]config.RepoOverlay{
				"team/payments": {
					Patterns: config.PatternConfig{
						// "alpha" overlaps the global entry → must collapse.
						CustomTerms: []string{"alpha", "gamma"},
					},
				},
			},
		}

		merged := mergePatterns(cfg)

		assert.True(t, sort.StringsAreSorted(merged.CustomTerms),
			"CustomTerms must be sorted; got %v", merged.CustomTerms)
		assert.Equal(t, []string{"alpha", "beta", "gamma"}, merged.CustomTerms,
			"CustomTerms must be the sorted+deduped union of global + overlay")
	})

	t.Run("absent custom_terms yields nil", func(t *testing.T) {
		// sortDedup nil-for-empty invariant → an empty term set leaves
		// PatternSet.CustomTerms nil so term-less caches keep working.
		merged := mergePatterns(&config.Config{})
		assert.Nil(t, merged.CustomTerms,
			"absent custom_terms must produce a nil PatternSet.CustomTerms")
	})

	t.Run("fingerprint rotation", func(t *testing.T) {
		secret := []byte("test-secret-for-custom-term-fingerprint")

		// Empty term set must NOT rotate the fingerprint vs. the no-term
		// baseline — PatternSet{} and PatternSet{CustomTerms: nil} are the
		// same byte input to computePatternsFP.
		fpBaseline := computePatternsFP(secret, engine.PatternSet{})
		fpNilTerms := computePatternsFP(secret, engine.PatternSet{CustomTerms: nil})
		require.Equal(t, fpBaseline, fpNilTerms,
			"an empty/nil term set must not rotate the fingerprint (existing caches keep working)")

		// Adding a term MUST rotate the fingerprint → per-upstream cache
		// invalidation forces cached repos to re-anonymize.
		fpWithTerm := computePatternsFP(secret, engine.PatternSet{CustomTerms: []string{"alpha"}})
		assert.NotEqual(t, fpBaseline, fpWithTerm,
			"adding a custom term must rotate the fingerprint (cache invalidation)")
	})
}

// TestComputePatternsFP_DisabledCategoriesRotation proves the Phase-17 D-03 fold:
// an EMPTY DisabledCategories set leaves the fingerprint byte-identical to the
// pre-Phase-17 baseline (existing no-override caches stay warm, Alt B), while
// toggling a category OFF rotates the fingerprint so a per-repo toggle takes
// effect on the NEXT clone (SC#2). The fold is also order/dup-independent so map
// iteration cannot thrash the cache.
func TestComputePatternsFP_DisabledCategoriesRotation(t *testing.T) {
	secret := []byte("test-secret-for-disabled-categories-fp")

	// Empty/nil disabled set must NOT rotate the fingerprint vs. the baseline —
	// this is what keeps every existing no-override cache valid after Phase 17.
	fpBaseline := computePatternsFP(secret, engine.PatternSet{})
	fpEmptyDisabled := computePatternsFP(secret, engine.PatternSet{DisabledCategories: nil})
	require.Equal(t, fpBaseline, fpEmptyDisabled,
		"an empty/nil DisabledCategories must not rotate the fingerprint (no-override caches stay warm)")

	// Disabling a category MUST rotate the fingerprint → the per-repo cache
	// invalidates and re-anonymizes on the next clone.
	fpIPv4Off := computePatternsFP(secret, engine.PatternSet{
		DisabledCategories: []engine.Category{engine.CategoryIPv4},
	})
	assert.NotEqual(t, fpBaseline, fpIPv4Off,
		"disabling a category must rotate the fingerprint (toggle takes effect next clone)")

	// A DIFFERENT disabled category yields a DIFFERENT fingerprint (the fold is
	// content-sensitive, not just presence-sensitive).
	fpFQDNOff := computePatternsFP(secret, engine.PatternSet{
		DisabledCategories: []engine.Category{engine.CategoryFQDN},
	})
	assert.NotEqual(t, fpIPv4Off, fpFQDNOff,
		"disabling different categories must yield different fingerprints")

	// Order- and duplicate-independence: the same set in a different order / with
	// dups must produce the SAME fingerprint (sortDedup tames map iteration).
	fpAB := computePatternsFP(secret, engine.PatternSet{
		DisabledCategories: []engine.Category{engine.CategoryIPv4, engine.CategoryFQDN},
	})
	fpBADup := computePatternsFP(secret, engine.PatternSet{
		DisabledCategories: []engine.Category{engine.CategoryFQDN, engine.CategoryIPv4, engine.CategoryFQDN},
	})
	assert.Equal(t, fpAB, fpBADup,
		"disabled-category fingerprint must be order- and duplicate-independent")
}
