package inspect

import (
	"math"
	"strings"
)

// IDF (Inverse Document Frequency) is used in the inspect pipeline for:
//
//   - Cluster anchor strength: high-IDF (rare) tokens are strong cluster anchors;
//     low-IDF (ubiquitous) tokens are down-weighted to prevent over-merging.
//   - Confidence scoring: a candidate's confidence tier is partially derived from
//     the discriminativeness of its identifying token.
//
// # CRITICAL: IDF must NEVER gate the keep/rename decision.
//
// The keep gate is convention-vocabulary membership ONLY (see heuristicClassifier).
// Using IDF as a keep gate would cause a ubiquitous company name like "acme" — which
// has high document frequency and therefore low IDF — to be misclassified as a
// convention word and left un-anonymized. That is a direct violation of the core
// thesis ("the mapping must NEVER touch the machine that talks to the LLM").
//
// All functions in this file are advisory signal sources. They are consumed by
// the Clusterer (anchor weighting) and the scorer (confidence). They are NEVER
// consumed by the Classifier's keep gate.

// DocFreq counts, for each token, how many DISTINCT Candidate VALUES contain it.
//
// "Distinct value" means: if token "acme" appears twice within the same value
// string (unlikely for infra identifiers), the candidate still contributes a
// count of 1 to df["acme"]. The document is the candidate value, not the
// individual occurrence.
//
// The token extraction is simple: split each candidate value on '.', '-', '_'
// (the same delimiter set as Tokenize). This is intentionally re-implemented
// here as a simple inline split to avoid a circular dependency between idf.go
// and tokenize.go at package init time — both packages are in the same Go
// package, but keeping idf.go self-contained avoids ordering concerns.
func DocFreq(cands []Candidate) map[string]int {
	df := make(map[string]int)
	if len(cands) == 0 {
		return df
	}
	for _, c := range cands {
		// Extract tokens from this candidate value and count each once.
		seen := make(map[string]struct{})
		for _, tok := range extractTokens(c.Value) {
			if tok == "" {
				continue
			}
			if _, ok := seen[tok]; !ok {
				seen[tok] = struct{}{}
				df[tok]++
			}
		}
	}
	return df
}

// IDF returns the inverse document frequency of token with additive (Laplace)
// smoothing. The formula is:
//
//	idf(token) = log( (n+1) / (df[token]+1) )
//
// Where n is the total number of candidates and df[token] is the number of
// distinct candidates containing token.
//
// Additive smoothing properties:
//   - df==0 (unseen token): log((n+1)/1) = log(n+1) > 0  — well-defined
//   - df==n (in every candidate): log((n+1)/(n+1)) = log(1) = 0 — not NaN/Inf
//   - Result is always finite, >= 0, and never NaN — safe for small repos
//
// Small-N caveat: in a tiny repo every non-ubiquitous token may have df==1
// and appear maximally discriminative. IDF confidence is a WEAK signal in
// small repos; frequency and file-spread dominate (see score.go).
func IDF(token string, df map[string]int, n int) float64 {
	return math.Log(float64(n+1) / float64(df[token]+1))
}

// extractTokens splits a value on '.', '-', '_' and returns the lowercase
// sub-tokens. This is a lightweight inline implementation for docFreq only —
// it does NOT produce a Shape and does NOT split on digit boundaries (we want
// the structural tokens, not sub-tokens, for IDF computation).
func extractTokens(value string) []string {
	var tokens []string
	start := 0
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == '.' || b == '-' || b == '_' {
			if i > start {
				tokens = append(tokens, strings.ToLower(value[start:i]))
			}
			start = i + 1
		}
	}
	if start < len(value) {
		tokens = append(tokens, strings.ToLower(value[start:]))
	}
	return tokens
}
