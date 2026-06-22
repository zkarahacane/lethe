// Package engine_test — black-box round-trip test for the custom-term masker
// (CategoryTerm, D-06/SC-4). This file lives in package engine_test so it can
// reuse the newTestStore/testSecret harness (engine_test.go) while exercising
// the public Anonymize/Deanonymize surface and NewWithPatterns.
//
// The single load-bearing assertion is Pitfall 4: a CategoryTerm entry is
// written to a bbolt bucket created on demand by Put, but the reverse pass only
// reads the categories enumerated in mapping.allCategories. If CategoryTerm is
// not registered there, anonymize would succeed but deanonymize would silently
// leave the fake in place — TestCustomTerm_Roundtrip locks against that
// regression by asserting Deanonymize∘Anonymize == original byte-for-byte.
package engine_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestCustomTerm_Roundtrip proves that a custom term, once FROZEN into the store
// (the channel an operator-supplied term reaches the clone via scan→freeze),
// round-trips byte-identical through the store-driven Anonymize/Deanonymize
// passes, across case variants. The store key is the EXACT case-preserved
// substring, so each variant is a distinct row.
//
// Phase 26 ("the vanne"): Anonymize no longer runs the custom-term regex (that
// detector lives in Detect for scan-time use — see customTermRE / Detect). The
// round-trip is therefore exercised over a seeded table. The Pitfall-4 lock
// (CategoryTerm must be in mapping.allCategories so Deanonymize reads it back)
// still holds: a CategoryTerm row written by Put must deanonymize.
func TestCustomTerm_Roundtrip(t *testing.T) {
	// newFrozenTermEngine builds an engine over a store pre-seeded with the
	// given case-preserved custom-term rows under CategoryTerm.
	newFrozenTermEngine := func(t *testing.T, rows map[string]string) *engine.Engine {
		t.Helper()
		store := newTestStore(t)
		for original, fake := range rows {
			require.NoError(t, store.Put(original, fake, engine.CategoryTerm))
		}
		eng, err := engine.New([]byte(testSecret), store)
		require.NoError(t, err, "engine: construct term engine")
		return eng
	}

	t.Run("bare term is masked then restored byte-for-byte", func(t *testing.T) {
		eng := newFrozenTermEngine(t, map[string]string{"prometheus": "thanos-fake"})
		input := []byte("scrape job prometheus exporter")

		anon, err := eng.Anonymize(input)
		require.NoError(t, err)
		assert.NotContains(t, string(anon), "prometheus",
			"the frozen custom term must be replaced in the anonymized output")

		deanon, err := eng.Deanonymize(anon)
		require.NoError(t, err)
		require.Equal(t, input, deanon,
			"Deanonymize∘Anonymize must restore the original byte-for-byte (Pitfall 4: allCategories registration)")
	})

	t.Run("case variants each round-trip byte-identical", func(t *testing.T) {
		for i, variant := range []string{"prometheus", "Prometheus", "PROMETHEUS"} {
			variant := variant
			i := i
			t.Run(variant, func(t *testing.T) {
				// Each case variant is its own frozen row (case-preserved key).
				// The fake shares no substring with the variant so NotContains is
				// meaningful.
				eng := newFrozenTermEngine(t, map[string]string{variant: fmt.Sprintf("REDACTED-%d", i)})
				input := []byte("metric " + variant + " label")

				anon, err := eng.Anonymize(input)
				require.NoError(t, err)
				assert.NotContains(t, string(anon), variant,
					"the frozen case variant %q must be replaced", variant)

				deanon, err := eng.Deanonymize(anon)
				require.NoError(t, err)
				require.Equal(t, input, deanon,
					"case variant %q must round-trip byte-identical", variant)
			})
		}
	})

	t.Run("a frozen term substring is substituted (clone is a literal applier)", func(t *testing.T) {
		// Phase 26: the clone is a pure table-applier with no word-boundary
		// awareness — a frozen "prometheus" IS substituted inside a larger word.
		// Word-boundary discipline now lives at scan/freeze time (the custom-term
		// regex in Detect is \b-bounded so the operator is never offered a
		// glued-in substring to freeze). This documents the locked consequence.
		eng := newFrozenTermEngine(t, map[string]string{"prometheus": "thanos-fake"})
		input := []byte("call prometheusHandler now")

		anon, err := eng.Anonymize(input)
		require.NoError(t, err)
		assert.NotContains(t, string(anon), "prometheus",
			"a frozen term is applied literally by the store-driven sweep, even inside a larger word")

		deanon, err := eng.Deanonymize(anon)
		require.NoError(t, err)
		require.Equal(t, input, deanon,
			"the substitution still round-trips byte-identical")
	})

	t.Run("custom-term regex is \\b-bounded at DETECTION time", func(t *testing.T) {
		// The word-boundary guarantee is a scan-time property: Detect (which runs
		// the customTermRE) must NOT flag the term glued inside a larger word.
		eng, err := engine.NewWithPatterns(
			[]byte(testSecret),
			newTestStore(t),
			engine.PatternSet{CustomTerms: []string{"prometheus"}},
		)
		require.NoError(t, err)

		occ, err := eng.Detect([]byte("call prometheusHandler now"))
		require.NoError(t, err)
		for _, o := range occ {
			assert.NotEqual(t, "prometheus", o.Value,
				"the custom-term detector must not flag a glued-in substring (word-boundary)")
		}
	})
}
