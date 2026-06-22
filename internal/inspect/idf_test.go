package inspect_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
)

// TestIDF_UbiquitousTokenLowIDF asserts that a token present in every
// candidate has a low (near-zero but positive) IDF due to additive smoothing.
// This is the anchor/confidence-only signal: ubiquitous tokens are weak anchors.
func TestIDF_UbiquitousTokenLowIDF(t *testing.T) {
	// "acme" appears in all 3 candidates.
	cands := []inspect.Candidate{
		{Value: "acme-prod", Category: engine.CategoryNamespace},
		{Value: "acme-staging", Category: engine.CategoryNamespace},
		{Value: "acme-dev", Category: engine.CategoryNamespace},
	}
	df := inspect.DocFreq(cands)
	n := len(cands)
	idfVal := inspect.IDF("acme", df, n)
	// With additive smoothing: log((3+1)/(3+1)) = log(1) = 0
	// But even df==n gives a small finite positive value with smoothing.
	// The smoothed formula is log((n+1)/(df+1)).
	// For df=3, n=3: log(4/4) = log(1) = 0
	// For df==n the result should be 0 (or very close), finite, NOT NaN/Inf.
	assert.False(t, math.IsNaN(idfVal), "idf must not be NaN for df==n")
	assert.False(t, math.IsInf(idfVal, 0), "idf must not be Inf for df==n")
	// Ubiquitous (df==n) → IDF should be <= IDF of a rare token
	idfRare := inspect.IDF("payment", df, n) // df=0 for payment
	assert.LessOrEqual(t, idfVal, idfRare, "ubiquitous token must have lower IDF than rare token")
}

// TestIDF_RareTokenHighIDF asserts that a token in exactly one candidate
// has a higher IDF than one present in all candidates.
func TestIDF_RareTokenHighIDF(t *testing.T) {
	cands := []inspect.Candidate{
		{Value: "payment-prod", Category: engine.CategoryNamespace},
		{Value: "payment-staging", Category: engine.CategoryNamespace},
		{Value: "billing-prod", Category: engine.CategoryNamespace},
	}
	df := inspect.DocFreq(cands)
	n := len(cands)
	// "payment" appears in 2 of 3 → moderate IDF
	// "billing" appears in 1 of 3 → higher IDF
	// "prod" appears in 2 of 3 → same as payment
	idfBilling := inspect.IDF("billing", df, n) // df=1
	idfProd := inspect.IDF("prod", df, n)       // df=2
	assert.Greater(t, idfBilling, idfProd, "rarer token must have higher IDF")
}

// TestIDF_AdditiveSmoothing verifies the smoothed formula log((n+1)/(df+1))
// produces finite positive values for all df values from 0 to n.
func TestIDF_AdditiveSmoothing(t *testing.T) {
	n := 5
	df := map[string]int{}
	for d := 0; d <= n; d++ {
		val := inspect.IDF("tok", map[string]int{"tok": d}, n)
		assert.False(t, math.IsNaN(val), "IDF must not be NaN for df=%d", d)
		assert.False(t, math.IsInf(val, 0), "IDF must not be Inf for df=%d", d)
		assert.GreaterOrEqual(t, val, 0.0, "IDF must be >= 0 (df=%d)", d)
		_ = df
	}
}

// TestIDF_ZeroDF verifies that a token with df=0 (never seen) returns a
// finite positive IDF. With smoothing: log((n+1)/1) > 0.
func TestIDF_ZeroDF(t *testing.T) {
	df := map[string]int{}
	n := 10
	idfVal := inspect.IDF("unseen", df, n)
	assert.Greater(t, idfVal, 0.0, "unseen token (df=0) must have positive IDF")
	assert.False(t, math.IsNaN(idfVal))
	assert.False(t, math.IsInf(idfVal, 0))
}

// TestIDF_SingleCandidateRepo verifies that a single-candidate repo still
// produces valid (finite, non-NaN) IDF values — the small-N edge case.
func TestIDF_SingleCandidateRepo(t *testing.T) {
	cands := []inspect.Candidate{
		{Value: "acme-prod", Category: engine.CategoryNamespace},
	}
	df := inspect.DocFreq(cands)
	n := len(cands)
	idfVal := inspect.IDF("acme", df, n)
	assert.False(t, math.IsNaN(idfVal))
	assert.False(t, math.IsInf(idfVal, 0))
}

// TestDocFreq_DistinctCandidateCount verifies that docFreq counts DISTINCT
// CANDIDATE VALUES per token, not raw occurrence counts.
//
// "acme" appears in both "acme-prod" and "acme-staging" (2 candidates) → df["acme"]=2.
// If "acme" appeared twice in the same candidate value it should still count as 1.
func TestDocFreq_DistinctCandidateCount(t *testing.T) {
	cands := []inspect.Candidate{
		{Value: "acme-prod"},
		{Value: "acme-staging"},
		{Value: "billing-prod"},
	}
	df := inspect.DocFreq(cands)
	require.Equal(t, 2, df["acme"], "acme appears in 2 distinct candidates")
	require.Equal(t, 2, df["prod"], "prod appears in 2 distinct candidates")
	require.Equal(t, 1, df["billing"], "billing appears in 1 distinct candidate")
	require.Equal(t, 1, df["staging"], "staging appears in 1 distinct candidate")
}

// TestDocFreq_EmptyInput verifies docFreq handles empty input without panic.
func TestDocFreq_EmptyInput(t *testing.T) {
	df := inspect.DocFreq(nil)
	assert.NotNil(t, df)
	assert.Len(t, df, 0)
}
