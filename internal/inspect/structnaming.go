// Package inspect — structnaming.go
//
// STRUCTURED-NAMING + REPEATED-TOKEN detector (REQ-24-4), reimplemented from the
// scale-validated spike prototype. It surfaces org identifiers that are NOT
// FQDN/IP/namespace-shaped and therefore have no detector arm in the K8s-shaped
// engine path:
//
//	(a) Structured naming — dash-delimited resource-code templates of the
//	    ENV-CODE-ROLE-NN family (e.g. Terraform `P-XYZ-RG-REACT-01`). The org
//	    fingerprint is the short non-dictionary acronym segment(s) (XYZ), which
//	    are decomposed out of the template and surfaced.
//
//	(b) Repeated token — a non-dictionary, non-ecosystem, acronym-shaped token
//	    recurring across ≥ recurrenceThreshold distinct IaC files. A code that
//	    shows up in dozens of resource names (XYZ×53) is almost certainly an org
//	    fingerprint even when it never appears in a structured template.
//
// # AMBIGUOUS, never auto-applied (SPEC constraint, T-24-05)
//
// There is NO "AMBIGUOUS" enum in production. The prototype's AMBIGUOUS band maps
// to: a candidate that IS surfaced (it reaches the Proposal) but flows through the
// SAME aggregate→classify→cluster→name→score pipeline, where its weak signal
// (low frequency / file-spread) resolves to ConfidenceLow + Checked=false. Freeze
// skips unchecked entities unless IncludeLow, so a structured/recurring candidate
// is surfaced for human review but NEVER auto-frozen (suggestion-only preserved).
// These detectors emit candidates ONLY — they never strip, never keep, never
// freeze.
//
// # Dictionary guard (REQ-24-4)
//
// A real dictionary word (curated FR or system EN, or word-shaped when no system
// wordlist exists) is NEVER surfaced as a structured org code: `production` and
// `service` recurring many times stay out of the structured-code surfacing.
//
// # Determinism (CONTEXT risk — the spike hit a map-order bug)
//
// Recurrence counting walks files and per-file token sets in SORTED order, and
// the per-value decomposition preserves left-to-right segment order. No exported
// output depends on map-iteration order, so the detector is stable at -count=N.
//
// # Hard constraints (REQ-24-9)
//
// stdlib regexp/sort/strings only — no AST, no ML, no new dependency. The token
// regex is RE2 (linear-time, no catastrophic backtracking — T-24-06).
package inspect

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/zkarahacane/lethe/internal/engine"
)

// recurrenceThreshold is the minimum number of DISTINCT IaC files a non-dict,
// non-ecosystem, acronym-shaped token must appear in before the repeated-token
// arm surfaces it as an AMBIGUOUS candidate. Documented value (SPEC: "default N,
// executor-documented, e.g. 5"). Five distinct files is a strong recurrence
// signal for an org code while staying well clear of one-off noise; it is also
// the file-spread "high" bar in score.go, so a token at this threshold lands at
// least medium-spread.
const recurrenceThreshold = 5

// reStructuredCode matches an ENV-CODE-ROLE-NN-style dash-delimited resource
// template: a short leading env/prefix segment, then ≥2 dash-delimited code/role
// segments, ending in a numeric (or alphanumeric) index. This is the Terraform /
// cloud resource-naming shape from SPIKE-3 §3 (P-XYZ-RG-REACT-01). The pattern is
// intentionally permissive on the inner segments (the org code lives there) and
// strict on the overall ≥4-segment, index-terminated shape so it does not match
// ordinary kebab-case identifiers like `payment-service-prod`.
//
//	^[A-Za-z0-9]{1,4}      leading env/prefix segment (P, PRD, DEV2, …)
//	(-[A-Za-z0-9]{2,8}){2,} two or more dash-delimited inner segments
//	-[A-Za-z0-9]*\d+$       a trailing index segment containing a digit (01, V2)
var reStructuredCode = regexp.MustCompile(`^[A-Za-z0-9]{1,4}(?:-[A-Za-z0-9]{2,8}){2,}-[A-Za-z0-9]*\d+$`)

// reIaCToken extracts lowercase alphanumeric sub-word tokens from text for the
// repeated-token corpus frequency count (mirrors the spike's buildCorpusFreq).
var reIaCToken = regexp.MustCompile(`[a-z0-9]+`)

// reStructuredCandidate extracts dash-delimited resource-code-shaped tokens from
// raw IaC content for arm (a). It matches a whitespace/quote/equals-delimited run
// of alphanumeric+dash characters that contains at least three dashes (the
// ENV-CODE-ROLE-NN minimum) — a cheap pre-filter; reStructuredCode then confirms
// the exact shape in structuredSegments.
var reStructuredCandidate = regexp.MustCompile(`[A-Za-z0-9]+(?:-[A-Za-z0-9]+){3,}`)

// structuredNamingWhy is the manual-review explainability string for a candidate
// surfaced by the structured-naming arm. It references the shape only — never a
// raw value (T-24-07 leak guard).
const structuredNamingWhy = "structured resource-code segment — surfaced for manual review"

// repeatedTokenWhy is the manual-review explainability for a recurrence-surfaced
// candidate. Counts only, no raw value.
const repeatedTokenWhy = "non-dictionary token recurring across many files — surfaced for manual review"

// detectStructuredNaming runs both arms over the IaC corpus and returns the
// AMBIGUOUS candidates to merge into the harvest occurrence stream.
//
// Inputs:
//   - iacValues: the per-file IaC string VALUES already surfaced as candidates by
//     the engine.Detect path (and the harvest), keyed by repo-relative file path.
//     Arm (a) decomposes each value's structured-code shape.
//   - fileContents: the raw text of each IaC-mode file, keyed by path. Arm (b)
//     counts per-token file recurrence across this corpus.
//
// Both maps are keyed by path so the function can iterate them in SORTED key
// order for determinism. The returned candidates are CategoryTerm (so the
// existing tokenizer treats them as bare org tokens) and are deduplicated by
// lowercase value (a code surfaced by BOTH arms appears once).
//
// The function NEVER surfaces a dictionary word, an ecosystem token, a numeric,
// or a non-acronym-shaped token as a structured org code (REQ-24-4 dict guard).
func detectStructuredNaming(iacValues map[string][]string, fileContents map[string]string) []harvestCand {
	seen := map[string]struct{}{}
	var out []harvestCand

	surface := func(tok, why string) {
		lt := strings.ToLower(tok)
		if !isStructuredOrgCode(lt) {
			return
		}
		if _, dup := seen[lt]; dup {
			return
		}
		seen[lt] = struct{}{}
		out = append(out, harvestCand{value: tok, category: engine.CategoryTerm})
		_ = why // why is attached downstream via the AMBIGUOUS confidence path
	}

	// --- Arm (a): structured-naming templates ---------------------------------
	// Walk file paths in sorted order; within each file walk values in order.
	for _, path := range sortedKeys(iacValues) {
		for _, val := range iacValues[path] {
			for _, seg := range structuredSegments(val) {
				surface(seg, structuredNamingWhy)
			}
		}
	}

	// --- Arm (b): repeated-token recurrence -----------------------------------
	freq := buildCorpusFreq(fileContents)
	// Iterate the frequency map in sorted token order (determinism).
	tokens := make([]string, 0, len(freq))
	for t := range freq {
		tokens = append(tokens, t)
	}
	sort.Strings(tokens)
	for _, tok := range tokens {
		if freq[tok] >= recurrenceThreshold {
			surface(tok, repeatedTokenWhy)
		}
	}

	return out
}

// extractStructuredValues pulls dash-delimited resource-code-shaped tokens out of
// raw IaC content for arm (a). Each returned token is a candidate for
// structuredSegments (which confirms the exact ENV-CODE-ROLE-NN shape). Matches
// are returned in left-to-right scan order (determinism). This lets the harvest
// feed arm (a) directly from IaC file contents without depending on the engine's
// pre-extracted occurrence set.
func extractStructuredValues(content string) []string {
	return reStructuredCandidate.FindAllString(content, -1)
}

// structuredSegments returns the candidate org-code segments of a value IF the
// value matches the ENV-CODE-ROLE-NN structured-naming shape. For a non-matching
// value it returns nil. The leading env/prefix segment and any trailing numeric
// index are dropped; the inner code/role segments are returned for org-code
// filtering by isStructuredOrgCode (which keeps only the non-dict acronym ones).
//
// Example: "P-XYZ-RG-REACT-01" → ["XYZ", "RG", "REACT"] (P dropped as the
// 1-char prefix, 01 dropped as the numeric index). isStructuredOrgCode then keeps
// XYZ (acronym, non-dict) and drops REACT (ecosystem) AND RG — 1-2 rune tokens
// are never surfaced (the >=3-rune floor, quick-260612-hyz FIX 2b; RG is also a
// CAF abbreviation in the gazetteer). The old contract that surfaced RG for
// manual review is deliberately retired: 1-2 char segments are review noise.
func structuredSegments(value string) []string {
	v := strings.Trim(value, `"'`)
	if !reStructuredCode.MatchString(v) {
		return nil
	}
	parts := strings.Split(v, "-")
	if len(parts) < 4 {
		return nil
	}
	// Drop the leading env/prefix segment and the trailing index segment; the org
	// code lives in the inner segments.
	inner := parts[1 : len(parts)-1]
	out := make([]string, 0, len(inner))
	for _, seg := range inner {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

// isStructuredOrgCode is the org-code gate shared by both arms: a token is a
// structured org-code candidate iff it is at least 3 runes long, acronym-shaped
// (short, low-vowel, or short-with-digit), NOT numeric, NOT a dictionary word,
// and NOT gazetteer noise. This is the dict/gazetteer guard that keeps
// `production`, `service`, `prometheus`, CAF abbreviations, region codes, etc.
// OUT of the structured-org-code surfacing (REQ-24-4).
//
// quick-260612-hyz FIX 2: two hardenings, both strict noise-rejection widenings
// that never narrow recall for unknown org tokens:
//
//   - a hard >=3-rune floor (FIX 2b): single-letter and 2-char tokens (p, d, q,
//     rg) carry too little signal to be a reviewable org code and flooded the
//     Term group in containers — rejected before any other check, covering BOTH
//     arms through this single chokepoint;
//   - the FULL gazetteer union via lookupGazetteerSet (FIX 2d): the old direct
//     ecosystemAllow membership check missed the package/protocol/file-ext/
//     keyword/code-root/CAF sets.
func isStructuredOrgCode(lt string) bool {
	if lt == "" || isNumericOnly(lt) {
		return false
	}
	if utf8.RuneCountInString(lt) < 3 {
		return false
	}
	if noise, _ := lookupGazetteerSet(lt); noise {
		return false
	}
	if isWord, _ := isDictWord(lt); isWord {
		return false
	}
	return isAcronymShaped(lt)
}

// buildCorpusFreq counts, per lowercase alphanumeric sub-word token, the number
// of DISTINCT files it appears in (mirrors the spike's buildCorpusFreq). Walking
// each file's token set deduplicates within a file so the count is a true file
// recurrence, not a raw occurrence count.
//
// Determinism: the returned map is consumed by the caller in sorted key order;
// the per-file `seen` set is iterated only to increment counts (order-independent
// addition), so the final counts are stable regardless of map-iteration order.
//
// T-24-06: a single linear pass per file with a bounded RE2 token regex; the
// Plan-01 router already caps file size at maxFileBytes, so this is bounded.
func buildCorpusFreq(fileContents map[string]string) map[string]int {
	freq := map[string]int{}
	for _, path := range sortedKeys(fileContents) {
		content := fileContents[path]
		seen := map[string]struct{}{}
		for _, t := range reIaCToken.FindAllString(strings.ToLower(content), -1) {
			seen[t] = struct{}{}
		}
		for t := range seen {
			freq[t]++
		}
	}
	return freq
}

// sortedKeys returns the keys of a string-keyed map in ascending order. Used to
// make every iteration over a path-keyed corpus deterministic.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
