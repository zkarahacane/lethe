package inspect

import "strings"

// defaultConventionVocab is the seeded convention vocabulary for the keep/rename
// gate. A token in this set is KEPT verbatim by heuristicClassifier; everything
// else is a rename candidate.
//
// # Single-source-of-truth coupling (RESEARCH Pitfall 2)
//
// The env-suffix words are taken directly from the engine's two canonical lists:
//   - internal/engine/detector.go:27  var defaultNamespaceSuffixes
//   - internal/engine/generator.go:48 var envSuffixes
//
// Combined: prod, preprod, staging, stage, dev, qa, uat, test.
// The coupling is documented and enforced by TestConvention_EngineEnvSuffixesPresent,
// which asserts every engine env suffix is present here. If the engine list ever
// changes, that test will fail — update this list to match.
//
// # Operator extension
//
// Use MergeConvention(extra) to add operator-specific convention words
// (e.g. --convention-extra flag values or LETHE_INSPECT_CONVENTION_FILE lines).
// The merge is additive: extras are lowercased and deduped into the default set.
var defaultConventionVocab = buildDefaultVocab()

// buildDefaultVocab constructs the default convention vocabulary map.
// Separated into a function to allow testing via DefaultConventionVocab().
func buildDefaultVocab() map[string]struct{} {
	words := []string{
		// -- Env suffixes (engine coupling: single source of truth) --
		// Derived from defaultNamespaceSuffixes (detector.go:27) and
		// envSuffixes (generator.go:48). Combined + deduped:
		"prod", "preprod", "staging", "stage", "dev", "qa", "uat", "test",

		// -- Role / tier nouns --
		"svc", "service", "api", "gateway", "db", "cache", "queue", "worker",
		"node", "master", "primary", "replica", "leader", "follower",
		"frontend", "backend", "web", "app", "job", "cron", "batch",

		// -- Infra nouns --
		"internal", "local", "corp", "lan", "priv", "cluster", "ns", "namespace",
		"zone", "region", "dc", "infra", "ingress", "egress", "proxy", "lb",

		// -- Common regions (extensible via MergeConvention) --
		"eu", "us", "apac", "north", "south", "east", "west", "central",
	}

	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[w] = struct{}{}
	}
	return m
}

// DefaultConventionVocab returns a copy of the default convention vocabulary
// map. Exported for testing the no-drift coupling with the engine env-suffix
// lists. Callers that only need to check membership should use heuristicClassifier
// (which holds its own internal copy from mergeConvention).
func DefaultConventionVocab() map[string]struct{} {
	out := make(map[string]struct{}, len(defaultConventionVocab))
	for k, v := range defaultConventionVocab {
		out[k] = v
	}
	return out
}

// MergeConvention additively merges operator-supplied extra words into the
// default convention vocabulary and returns the combined map. The extras are
// lowercased and deduped before insertion — operator config may arrive as
// mixed-case strings.
//
// This mirrors the mergedNamespaceSuffixes pattern from detector.go:234-245.
// The default vocab is never mutated; the returned map is a fresh copy with
// the extras applied.
//
// Typical callers:
//   - CLI flag --convention-extra word1,word2
//   - LETHE_INSPECT_CONVENTION_FILE (newline-delimited word list)
func MergeConvention(extra []string) map[string]struct{} {
	merged := make(map[string]struct{}, len(defaultConventionVocab)+len(extra))
	for k, v := range defaultConventionVocab {
		merged[k] = v
	}
	for _, w := range extra {
		lower := strings.ToLower(w)
		if lower != "" {
			merged[lower] = struct{}{}
		}
	}
	return merged
}
