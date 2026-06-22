package inspect

import "github.com/zkarahacane/lethe/internal/engine"

// ClassifyContext carries lightweight contextual signals alongside the token
// being evaluated by a Classifier. Tier-0 (heuristic) implementations only
// consult the convention vocabulary and ignore IDF. Richer tiers (local LLM,
// NER) may use any or all fields.
//
// NOTE: IDF is provided as an advisory signal for richer Classifier tiers.
// It must NOT be used as the keep/rename gate in any tier. The keep gate is
// convention-vocabulary membership ONLY. Using IDF as the gate would cause a
// ubiquitous company name (e.g. "acme", high document frequency) to be
// misclassified as a convention word and left un-anonymized — a direct leak
// of the core thesis (RESEARCH Pitfall 4).
type ClassifyContext struct {
	// Category is the detected infrastructure category of the candidate value
	// containing this token (fqdn, ipv4, namespace, hostname, term).
	Category engine.Category

	// Frequency is the total occurrence count of the candidate value across
	// all files in the repository.
	Frequency int

	// FileSpread is the number of distinct files in which the candidate value
	// was detected. A high FileSpread is a strong "real identifier" signal.
	FileSpread int

	// IDF (Inverse Document Frequency) for this token across the candidate
	// set. High IDF = rare + discriminative anchor. Low IDF = ubiquitous.
	// For tier-0: IGNORED for the keep gate; used only in clustering and
	// confidence scoring.
	IDF float64
}

// Classifier decides whether a token within a detected infrastructure value
// should be KEPT verbatim (it is a convention word) or treated as a RENAME
// candidate (it carries identity and should be anonymized).
//
// The keep/rename decision is driven EXCLUSIVELY by convention-vocabulary
// membership (env/role/tier/infra nouns: "prod", "staging", "svc", "api",
// "db", "node", etc.). Tokens in the convention vocabulary are kept; everything
// else is a rename candidate regardless of how frequently it appears.
//
// Tier-0 implementation: heuristicClassifier (convention vocabulary lookup).
// Future tiers (local LLM, NER) implement this interface as a drop-in. Because
// classification sees the real token value, it MUST stay local — externalizing
// a Classifier to a cloud backend would expose real infrastructure identifiers
// (see data-minimization split in doc.go).
type Classifier interface {
	Keep(token string, ctx ClassifyContext) bool
}
