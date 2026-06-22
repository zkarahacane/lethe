package inspect

import "strings"

// heuristicClassifier is the tier-0 implementation of the Classifier interface.
// It makes keep/rename decisions based exclusively on convention-vocabulary
// membership.
//
// # Leak-prevention invariant (CRITICAL — T-06.2-12, RESEARCH Pitfall 4)
//
// IDF, Frequency, and FileSpread from ClassifyContext are INTENTIONALLY IGNORED
// by this implementation. The keep/rename gate is convention-vocabulary membership
// ONLY.
//
// Why this matters: a ubiquitous company name like "acme" has high document
// frequency (low IDF) and high file-spread. If IDF or frequency were consulted
// as the keep gate, "acme" would appear convention-like (everywhere = "normal")
// and be left un-anonymized. That directly violates the core thesis:
// "the mapping must NEVER touch the machine that talks to the LLM."
//
// The ClassifyContext.IDF field is provided for RICHER FUTURE TIERS (local LLM,
// NER) as an advisory signal — it tells them how discriminative the token is for
// clustering and confidence scoring. Tier-0 ignores it entirely.
//
// The acme regression test (TestClassifier_AcmeLeak) enforces this invariant:
// "acme" must return false regardless of what the context carries.
type heuristicClassifier struct {
	vocab map[string]struct{} // lowercase convention words; never nil after construction
}

// Compile-time assertion: heuristicClassifier must satisfy Classifier.
var _ Classifier = heuristicClassifier{}

// NewHeuristicClassifier constructs a heuristicClassifier using the default
// convention vocabulary merged with any operator-supplied extras.
//
// extra may be nil or empty for a default-only vocab. Non-empty extras are
// additively merged via MergeConvention (lowercased, deduped).
func NewHeuristicClassifier(extra []string) heuristicClassifier {
	return heuristicClassifier{
		vocab: MergeConvention(extra),
	}
}

// Keep reports whether token is a convention word (should be kept verbatim).
//
// The comparison is case-insensitive: "PROD", "Prod", and "prod" all match the
// same entry. This mirrors the engine's envSuffixes matching behaviour where
// namespace suffixes are compared case-insensitively.
//
// NOTE: ctx is accepted for interface compatibility and future tier use ONLY.
// This implementation ignores ALL context signals (document frequency, file
// spread, inverse-document frequency) entirely. Only vocabulary membership
// determines the result.
func (c heuristicClassifier) Keep(token string, _ ClassifyContext) bool {
	_, ok := c.vocab[strings.ToLower(token)]
	return ok
}
