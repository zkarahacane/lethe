package inspect

import "fmt"

// passthroughWhy is the explainability string attached to any suggestion whose
// fake value remained byte-identical to the real value — i.e. no anonymization
// was possible (every label was a convention word or numeric index, so there was
// no substitutable token; requirement A/E). Such suggestions are forced to
// ConfidenceLow and flagged for manual attention so a non-anonymized value is
// never presented as a confident proposal. The string references no raw value
// (T-06.2-18 leak guard).
const passthroughWhy = "no substitutable token — needs manual attention"

// score assigns a confidence tier, an explainability string, and a default
// checked state to an Entity based on its aggregated signals.
//
// # Confidence formula (CONTEXT, RESEARCH §"Confidence + explainability")
//
// Four signals are combined into a simple additive score:
//
//  1. Frequency signal:   total occurrence count (sum across all candidates).
//     High = many occurrences; moderate = a few; rare = once or twice.
//
//  2. File-spread signal: count of distinct files (max across candidates).
//     High = value appears in many files; low = only one or two files.
//     File-spread dominates for the "noise vs real identifier" distinction.
//
//  3. Type-diversity signal: distinct Category values within the family.
//     Multiple categories (namespace + FQDN + hostname) = strong "real infra" signal.
//
//  4. Anchor-IDF signal: IDF of the family's canonical RealRoot token.
//     Provided by the idf map; used as a WEAK secondary signal.
//     SMALL-N CAVEAT (RESEARCH Pattern 4): in a small repo, every identifying
//     token may have df==1 and appear maximally discriminative. IDF is therefore
//     a WEAK signal; frequency + file-spread + type-diversity dominate.
//
// # Thresholds (Claude's discretion, documented)
//
// The scoring system uses the following point table:
//
//	Signal                  Low (0 pts)   Medium (1 pt)   High (2 pts)
//	Frequency (max of cands)  1            2–9             ≥10
//	File-spread (max of cands) 1           2–4             ≥5
//	Type diversity            1 type        —              ≥2 types (1 pt for ≥2)
//	IDF of anchor             0–0.5         —              ≥0.5 (1 pt)
//
// Total score 0–1 → ConfidenceLow; 2–3 → ConfidenceMedium; 4–6 → ConfidenceHigh.
//
// # Default Checked flag (RESEARCH Open Question 2 recommendation)
//
// ConfidenceHigh and ConfidenceMedium → Checked = true  (auto-selected for review)
// ConfidenceLow                       → Checked = false (operator must opt-in)
//
// # Why string (T-06.2-18 leak guard)
//
// The Why string references signal counts and spread, NEVER the raw real root
// value. Entity.RealRoot is json:"-" (server-only); interpolating it into the
// Why string would risk leaking it into the serialized proposal.
func score(e Entity, idf map[string]float64) (Confidence, string, bool) {
	// --- Signal 1: Frequency (maximum across all candidates) ---
	maxFreq := 0
	for _, c := range e.Candidates {
		if c.Frequency > maxFreq {
			maxFreq = c.Frequency
		}
	}
	freqPts := 0
	switch {
	case maxFreq >= 10:
		freqPts = 2
	case maxFreq >= 2:
		freqPts = 1
	}

	// --- Signal 2: File-spread (maximum across all candidates) ---
	maxSpread := 0
	for _, c := range e.Candidates {
		if c.FileSpread > maxSpread {
			maxSpread = c.FileSpread
		}
	}
	spreadPts := 0
	switch {
	case maxSpread >= 5:
		spreadPts = 2
	case maxSpread >= 2:
		spreadPts = 1
	}

	// --- Signal 3: Type diversity (distinct categories in the family) ---
	catSet := make(map[string]struct{})
	for _, c := range e.Candidates {
		catSet[string(c.Category)] = struct{}{}
	}
	typePts := 0
	if len(catSet) >= 2 {
		typePts = 1
	}

	// --- Signal 4: Anchor IDF (WEAK signal — see small-N caveat) ---
	// Look up the IDF of the family's real root if available; fall back to 0.
	anchorIDF := idf[e.RealRoot]
	idfPts := 0
	if anchorIDF >= 0.5 {
		idfPts = 1
	}

	total := freqPts + spreadPts + typePts + idfPts

	// --- Tier assignment ---
	var conf Confidence
	switch {
	case total >= 4:
		conf = ConfidenceHigh
	case total >= 2:
		conf = ConfidenceMedium
	default:
		conf = ConfidenceLow
	}

	// --- Default Checked flag (Open Question 2 recommendation) ---
	checked := conf != ConfidenceLow

	// --- Explainability string (T-06.2-18: counts/spread only, no raw values) ---
	why := buildWhy(maxFreq, maxSpread, len(catSet), anchorIDF)

	return conf, why, checked
}

// buildWhy constructs a human-readable explainability string from signal metrics.
//
// T-06.2-18 compliance: this function only references aggregate counts (frequency,
// file-spread, type count, IDF). It does NOT receive or interpolate any raw
// infrastructure value. The caller (score) must never pass realRoot here.
func buildWhy(freq, fileSpread, typeCount int, anchorIDF float64) string {
	// Base signal: frequency × file-spread
	base := fmt.Sprintf("seen %d× across %d file(s)", freq, fileSpread)

	// Type diversity addendum
	typeNote := ""
	if typeCount >= 2 {
		typeNote = fmt.Sprintf(", %d category type(s)", typeCount)
	}

	// IDF note (weak signal, only mentioned when meaningfully high)
	idfNote := ""
	if anchorIDF >= 1.0 {
		idfNote = ", distinctive root"
	}

	return base + typeNote + idfNote
}
