package inspect_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
)

// makeCtx builds a ClassifyContext with the given IDF, Frequency, and FileSpread.
// Exported fields are set; Category defaults to namespace.
func makeCtx(idf float64, frequency, fileSpread int) inspect.ClassifyContext {
	return inspect.ClassifyContext{
		Category:   engine.CategoryNamespace,
		Frequency:  frequency,
		FileSpread: fileSpread,
		IDF:        idf,
	}
}

// TestClassifier_ProdKept asserts that a known convention token is kept
// (it is an env suffix, in the default vocab).
func TestClassifier_ProdKept(t *testing.T) {
	c := inspect.NewHeuristicClassifier(nil)
	ctx := makeCtx(0.5, 10, 5)
	assert.True(t, c.Keep("prod", ctx), "prod is a convention token and must be kept")
}

// TestClassifier_StagingKept asserts that "staging" is kept.
func TestClassifier_StagingKept(t *testing.T) {
	c := inspect.NewHeuristicClassifier(nil)
	assert.True(t, c.Keep("staging", makeCtx(0.3, 5, 3)))
}

// TestClassifier_PaymentRenamed asserts that a non-convention company/product
// token is a rename candidate (Keep returns false).
func TestClassifier_PaymentRenamed(t *testing.T) {
	c := inspect.NewHeuristicClassifier(nil)
	assert.False(t, c.Keep("payment", makeCtx(2.0, 10, 5)))
}

// TestClassifier_CaseInsensitive verifies that convention matching is
// case-insensitive ("PROD" == "prod", "Api" == "api").
func TestClassifier_CaseInsensitive(t *testing.T) {
	c := inspect.NewHeuristicClassifier(nil)
	assert.True(t, c.Keep("PROD", makeCtx(0.5, 1, 1)), "PROD (uppercase) must be kept")
	assert.True(t, c.Keep("Prod", makeCtx(0.5, 1, 1)), "Prod (titlecase) must be kept")
	assert.True(t, c.Keep("Api", makeCtx(0.5, 1, 1)), "Api (titlecase) must be kept")
	assert.False(t, c.Keep("PAYMENT", makeCtx(2.0, 1, 1)), "PAYMENT (uppercase) must still be renamed")
}

// TestClassifier_ExtraVocabAdded verifies that operator-supplied extras extend
// the vocab: a word passed to NewHeuristicClassifier is kept.
func TestClassifier_ExtraVocabAdded(t *testing.T) {
	c := inspect.NewHeuristicClassifier([]string{"myorg"})
	assert.True(t, c.Keep("myorg", makeCtx(0.0, 100, 50)),
		"operator-supplied extra 'myorg' must be kept after mergeConvention")
}

// TestClassifier_InterfaceSatisfied is a compile-time-enforced assertion that
// heuristicClassifier satisfies the Classifier interface. The implementation
// in classify_impl.go must contain: var _ Classifier = heuristicClassifier{}.
// This test serves as an additional runtime sanity check.
func TestClassifier_InterfaceSatisfied(t *testing.T) {
	var _ inspect.Classifier = inspect.NewHeuristicClassifier(nil)
}

// =============================================================================
// THE ACME LEAK REGRESSION — MANDATORY (RESEARCH Pitfall 4, T-06.2-12)
//
// A ubiquitous company name like "acme" has high document frequency (low IDF)
// and is present in many files (high FileSpread + high Frequency). If the keep
// gate were IDF-based or frequency-based, "acme" would be misclassified as a
// convention word and left un-anonymized — a direct leak of the core thesis.
//
// The keep gate is VOCABULARY MEMBERSHIP ONLY. "acme" is NOT in the convention
// vocabulary, so it MUST be a rename candidate regardless of any ctx signal.
//
// This test proves the invariant by testing under two extreme ctx configurations:
// 1. A ubiquitous "acme" (IDF≈0, very high frequency + file-spread): still renamed.
// 2. A rare "acme" (IDF=10, frequency=1, file-spread=1): same result.
//
// Both cases must return false (rename candidate) — proving the gate is vocab-only.
// =============================================================================

// TestClassifier_AcmeLeak_UbiquitousContext asserts that "acme" is a rename
// candidate even when it appears in almost every file (near-zero IDF, maximum
// frequency + file-spread). HIGH doc-frequency → rename candidate.
func TestClassifier_AcmeLeak_UbiquitousContext(t *testing.T) {
	c := inspect.NewHeuristicClassifier(nil)
	ctx := inspect.ClassifyContext{
		Category:   engine.CategoryNamespace,
		IDF:        0.0, // near-zero: acme in every candidate
		Frequency:  9999,
		FileSpread: 9999,
	}
	assert.False(t, c.Keep("acme", ctx),
		"acme must be a rename candidate even with IDF≈0 and maximal frequency/file-spread "+
			"(the keep gate is vocab-only; IDF/frequency must not flip it)")
}

// TestClassifier_AcmeLeak_RareContext asserts that "acme" is a rename
// candidate even when it is rare (high IDF, low frequency + file-spread).
// LOW frequency → still rename candidate (it is never in the vocab).
func TestClassifier_AcmeLeak_RareContext(t *testing.T) {
	c := inspect.NewHeuristicClassifier(nil)
	ctx := inspect.ClassifyContext{
		Category:   engine.CategoryNamespace,
		IDF:        10.0, // high: acme in only 1 candidate
		Frequency:  1,
		FileSpread: 1,
	}
	assert.False(t, c.Keep("acme", ctx),
		"acme must be a rename candidate even with high IDF and minimal frequency "+
			"(the gate is vocab-only — same result regardless of ctx)")
}

// TestClassifier_AcmeLeak is the combined regression test referenced by name
// in the plan's acceptance criteria. It runs both scenarios in sequence so a
// single -run TestClassifier_AcmeLeak covers the invariant.
func TestClassifier_AcmeLeak(t *testing.T) {
	c := inspect.NewHeuristicClassifier(nil)

	// Scenario 1: ubiquitous acme (IDF=0, max frequency)
	ctxUbiquitous := inspect.ClassifyContext{
		IDF: 0.0, Frequency: 9999, FileSpread: 9999,
	}
	assert.False(t, c.Keep("acme", ctxUbiquitous),
		"scenario 1: ubiquitous acme must still be renamed (IDF/freq ignored by gate)")

	// Scenario 2: rare acme (IDF=10, frequency=1)
	ctxRare := inspect.ClassifyContext{
		IDF: 10.0, Frequency: 1, FileSpread: 1,
	}
	assert.False(t, c.Keep("acme", ctxRare),
		"scenario 2: rare acme must still be renamed (same keep result regardless of ctx)")
}
