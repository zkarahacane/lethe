// Package inspect — freeze.go applies an approved Proposal to the engine.Store
// idempotently (Get-before-Put). This is the bridge from advisory suggestion to
// the deterministic runtime mapping table.
//
// Design (Plan 06.2-06):
//
//   - Freeze is the sole write path from inspect to the Store; all bijection
//     enforcement is delegated to Store.Put (bolt.go:115, postgres.go). Freeze
//     does NOT re-implement a reverse map.
//
//   - Get-before-Put idempotency: if store.Get(value) returns the same fake as
//     the suggestion, the entry is already mapped correctly — skip silently (no
//     error, no duplicate write). This mirrors the getOrGenerate idiom at
//     internal/engine/generator.go:377-401.
//
//   - Conflict: if store.Get(value) returns a DIFFERENT fake, the mapping was
//     set by a prior freeze or the runtime engine and must not be silently
//     overwritten. Freeze returns a conflict error (no raw value in the message —
//     Security V7 / T-06.2-21).
//
//   - Checked flag: entities with Checked=false are skipped unless FreezeOptions
//     carries IncludeLow=true. Low-confidence suggestions default to unchecked in
//     the review UI; operators must explicitly opt in (CONTEXT Open Question 2).
//
//   - Version guard: Freeze validates p.Version == ProposalVersion before any
//     Store mutation (T-06.2-22 / RESEARCH V5 input validation).
package inspect

import (
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/zkarahacane/lethe/internal/engine"
)

// minBareRootRunes is the conservative length floor (in runes) for the D-06
// over-match gate: a root must be at least this long to be emitted as its own
// bare-root Store row by Freeze.
//
// Rationale (D-06 / D-08): the bare-root row makes the generic Phase-26 substring
// sweep substitute the org root everywhere, including inside compounds and
// concatenated forms (OrgcorpBilling, orgcorp_billing, URLs). The flip side is
// that a SHORT root over-matches and corrupts unrelated identifiers (an
// integrity/availability problem, NOT a confidentiality leak). The floor biases
// conservative: a 2-3 char acronym is NOT emitted as a bare row (the accepted,
// documented residual risk D-08 — its root may survive in clear in those rare
// cases, which is preferred over silently corrupting unrelated code). 4 runes is
// the smallest floor that excludes the 2-3 char acronym case while still admitting
// typical org roots (orgcorp, zorg, payment). It is measured in RUNES, not bytes,
// so a multi-byte UTF-8 root is judged by its visible length.
const minBareRootRunes = 4

// FreezeOptions controls which suggestion tiers are applied by Freeze.
type FreezeOptions struct {
	// IncludeLow, when true, also freezes entities whose Checked field is false
	// (low-confidence suggestions that default to unchecked in the review UI).
	// The operator must explicitly set this flag to promote unreviewed suggestions.
	IncludeLow bool
}

// FreezeStats reports the additive freeze accounting surfaced back to the caller
// (Phase-28 / D-04). Refused counts the candidate rows the ecosystem/import-derived
// guard skipped (continue) — a defense-in-depth gate beyond the suggestion-side
// drop, so an ecosystem/framework term or a language keyword can never reach the
// store even if it was Checked. handleFreezeMapping surfaces Refused on the wire
// (the JSON field is added in Plan 02). Frozen is left to the caller's existing
// store-delta accounting (mapping_suggest.go) — this struct only adds the count
// the freeze loop alone can know.
type FreezeStats struct {
	// Refused is the number of Checked candidate rows skipped by the
	// ecosystem/import-derived guard (continue, not return) — the offending row was
	// not written; every legit org token in the same batch was still frozen.
	Refused int
}

// Freeze applies the approved suggestions in p to store. It is the backward-
// compatible wrapper over FreezeWithStats for the existing callers (CLI, gateway
// adapter, tests) that do not consume the refused count; the stats are discarded.
//
// For each Entity in p:
//   - If the entity is not Checked and IncludeLow is false, skip it.
//   - For each Candidate in the entity:
//   - If the candidate is ecosystem/import-derived → skip the row (refused).
//   - store.Get(c.Value): if found and fake matches suggestion → no-op (idempotent).
//   - If found and different → return "inspect: freeze: conflict" (no raw value).
//   - If not found → store.Put(c.Value, c.Suggestion.Fake, c.Category).
//
// Bijection enforcement is fully delegated to Store.Put — Freeze does NOT
// re-implement bijection logic; it relies entirely on the Store's own invariants.
func Freeze(store engine.Store, p *Proposal, opts FreezeOptions) error {
	_, err := FreezeWithStats(store, p, opts)
	return err
}

// FreezeWithStats is Freeze with the additive refused-count surface (Phase-28 /
// D-04). It applies the approved suggestions in p to store and returns the freeze
// accounting (FreezeStats) alongside any error.
//
// SUGG-04 freeze-side guard: before writing a candidate's rows, an
// ecosystem/import-derived predicate (isEcosystemDerivedCandidate — the D-05
// reuse of the existing token union, never a fresh classifier) is evaluated. If it
// fires, the row is SKIPPED (continue) and Refused is incremented — Freeze does NOT
// return, so a bulk approve that contains one ecosystem/framework term or language
// keyword still freezes every legit org token in the same batch. This is a
// defense-in-depth gate on top of the suggestion-side drop (T-28A-01): even a
// hand-edited or mis-approved proposal cannot write a build-breaking ecosystem term
// into the store.
//
// Returns an error if:
//   - p.Version != ProposalVersion (version mismatch — reject before any Put).
//   - A conflict is detected (pre-existing different mapping).
//   - store.Get or store.Put returns an error.
func FreezeWithStats(store engine.Store, p *Proposal, opts FreezeOptions) (FreezeStats, error) {
	var stats FreezeStats
	if p.Version != ProposalVersion {
		return stats, fmt.Errorf("inspect: freeze: unsupported proposal version %q", p.Version)
	}

	for _, ent := range p.Entities {
		// Skip entities that are not checked unless the caller opted in.
		if !ent.Checked && !opts.IncludeLow {
			continue
		}

		for _, c := range ent.Candidates {
			// Per-candidate approval gate (quick-260612-hyz FIX 3): an explicitly-
			// unchecked candidate is skipped SILENTLY — neither written, nor
			// Refused-counted (it sits BEFORE the refusal guard), nor part of the
			// skipped math (countCheckedCandidates in internal/api mirrors this
			// gate). nil = legacy payload = inherit the entity-level decision
			// exactly as before (T-Q12-01 back-compat).
			if c.Checked != nil && !*c.Checked {
				continue
			}

			// Phase-28 SUGG-04 (D-04/D-05): refuse an ecosystem/import-derived row.
			// Skip THIS row (continue) and count it — never return, so every legit
			// org token in a bulk approve is still frozen. The decision is on the
			// candidate value via the reused predicate union (no fresh classifier).
			if isEcosystemDerivedCandidate(c.Value) {
				stats.Refused++
				continue
			}

			// Decomposed emit (Phase 27 / D-01 + the Plan-04 SC2 casing fix +
			// quick-260612-hyz FIX 4): a single approved candidate becomes N Store
			// rows, not one. The compound row (c.Value → c.Suggestion.Fake) is always
			// emitted; in addition, each detected casing of the ENTITY's ORG ROOT
			// (sub-mappings whose Original EqualFolds ent.RealRoot) that passes the
			// over-match gate is emitted as its OWN bare row — the lowercase-canonical
			// row PLUS one case-matched row per detected UPPER/Title casing
			// (orgcorp→skyhaven, Orgcorp→Skyhaven, ORGCORP→SKYHAVEN — distinct
			// originals → distinct fakes, bijection preserved; see bareRows/
			// applyCasing). TAIL segments NEVER get a bare row (FIX 4): a repo-wide
			// case-sensitive substring row for a generic tail ("identity", "billing")
			// corrupts unrelated identifiers (ManagedIdentityCredential — T-Q12-04);
			// the compound row still cleans the full detected identifier. The bare
			// ROOT rows are deliberate ADDITIONAL rows: the unchanged, CASE-SENSITIVE
			// Phase-26 store-driven substring sweep then substitutes the org root
			// everywhere — including inside compounds and concatenated forms
			// (orgcorp_billing, URLs) and in every detected casing (SUBST-02 / SC2).
			// The PascalCase-concatenated form (OrgcorpBilling, a single
			// delimiter-free token) is the documented D-08 accepted residual. The
			// over-match gate (eligibleBareRoot) is the defense against a short/
			// ambiguous bare row corrupting unrelated code (D-06); the
			// very-short-root residual is the accepted-deferred D-08.
			//
			// EVERY emitted row runs the FULL per-row guard chain (UTF-8, Get-before-Put
			// idempotency, empty-fake, reverse-collision) via freezeRow — no guard is
			// bypassed for the bare rows. Store.Put stays the sole bijection authority.
			if err := freezeRow(store, c.Value, c.Suggestion.Fake, c.Category); err != nil {
				return stats, err
			}

			// Deterministic emit order over the bare rows: sort the originals so the
			// Put sequence (and therefore the first-collision error, if any) is
			// stable regardless of map iteration order.
			bare := bareRows(c, ent.RealRoot)
			bareOriginals := make([]string, 0, len(bare))
			for original := range bare {
				bareOriginals = append(bareOriginals, original)
			}
			sort.Strings(bareOriginals)
			for _, bareOriginal := range bareOriginals {
				if err := freezeRow(store, bareOriginal, bare[bareOriginal], c.Category); err != nil {
					return stats, err
				}
			}
		}
	}

	return stats, nil
}

// isEcosystemDerivedCandidate reports whether a freeze candidate VALUE is an
// ecosystem/import-derived term that the SUGG-04 guard must refuse (Phase-28 /
// D-04 / D-05). It REUSES the existing per-token predicate union — it does NOT
// write a fresh classifier (D-05 anti-divergence: a divergent predicate could
// write a compound row while refusing the bare row, producing an inconsistent
// table). A value is ecosystem/import-derived iff ANY of:
//
//   - it matches the vendor/scope prefix-allowlist (matchesVendorPrefix) — an
//     ecosystem/framework import (microsoft.*/system.*/org.apache.*/@angular/*/
//     django.*); OR
//   - it is a public-infra SLD child (isPublicSLDChild) — a public registry/cloud/
//     foundation host label that carries no org fingerprint; OR
//   - it is a whole-token language keyword/builtin or gazetteer/ecosystem noise
//     (lookupGazetteerSet over the lowercased value — picks up keywordStoplist,
//     codeNoiseRoots, ecosystemAllow, and the Phase-25 sets, all wired in Task 1).
//
// This mirrors how eligibleBareRoot composes its predicates (freeze.go), only
// here it NEGATES org-classification: a row is refused precisely when it is NOT a
// genuine org fingerprint. An org token (orgcorp, zorg) matches none of the three
// and is frozen. Pure and deterministic (membership lookups + a prefix compare).
func isEcosystemDerivedCandidate(value string) bool {
	lv := strings.ToLower(strings.TrimSpace(value))
	if lv == "" {
		// An empty value is not an org fingerprint; let freezeRow's empty-fake /
		// validity guards handle the degenerate row rather than silently counting
		// it as a refusal here.
		return false
	}
	if matchesVendorPrefix(lv) {
		return true
	}
	if isPublicSLDChild(lv) {
		return true
	}
	if keep, _ := lookupGazetteerSet(lv); keep {
		return true
	}
	return false
}

// freezeRow applies a single original→fake mapping to store under the full freeze
// guard chain, idempotently. It is called once per emitted row (the compound row
// and each gated bare-segment row — D-01), so every row independently enforces:
//
//   - UTF-8 validity of both original and fake (D-07 / WR-02);
//   - Get-before-Put idempotency: an identical existing mapping is a silent no-op;
//   - conflict detection: an existing mapping to a different fake is rejected;
//   - empty-fake rejection (an empty fake would delete the original on Anonymize);
//   - pre-flight reverse-collision detection (the fake already claims a different
//     original — a namer vocabulary collision).
//
// All error messages use an opaque ref only — never the raw original or fake
// (Security V7 / T-06.2-21 / T-27-07). Bijection is delegated to Store.Put.
func freezeRow(store engine.Store, original, fake string, cat engine.Category) error {
	// Opaque reference for diagnostics: the raw original must never appear in errors.
	ref := inspectOpaqueRef(original)

	// UTF-8 boundary guard (D-07 / Phase-26 review WR-02): reject malformed
	// original/fake before any Store mutation. Malformed bytes downstream of the
	// store-driven sweep would corrupt the round-trip (strings.Index over invalid
	// UTF-8) and could smuggle non-printable bytes into the table. The error uses
	// the opaque ref only — the raw (malformed) bytes never appear (T-27-06).
	if !utf8.ValidString(original) || !utf8.ValidString(fake) {
		return fmt.Errorf("inspect: freeze (ref=%s): value or fake is not valid UTF-8", ref)
	}

	existing, found, err := store.Get(original)
	if err != nil {
		return fmt.Errorf("inspect: freeze get (ref=%s): %w", ref, err)
	}
	if found {
		if existing == fake {
			// Already mapped to the same fake — idempotent no-op.
			return nil
		}
		// Pre-existing mapping to a DIFFERENT fake: conflict.
		// Do NOT include original or existing in the message (Security V7).
		return fmt.Errorf("inspect: freeze conflict (ref=%s): value already mapped differently", ref)
	}

	// Guard against empty fake values — a hand-edited or truncated proposal, or a
	// future namer sanitization edge case, could produce fake=="". Writing an empty
	// fake to the store would cause Anonymize to silently delete every occurrence
	// of the real value (empty-string replacement).
	if fake == "" {
		return fmt.Errorf("inspect: freeze (ref=%s): empty fake value in proposal — proposal may be corrupted", ref)
	}

	// Pre-flight reverse-collision guard (Security V7 / T-06.2-21): if fake is
	// already mapped to a DIFFERENT original value (vocabulary collision from the
	// namer), report the conflict using opaque refs only — the raw existing
	// original must not appear in the error message.
	existingForFake, reverseFound, reverseErr := store.GetReverse(fake)
	if reverseErr != nil {
		return fmt.Errorf("inspect: freeze reverse-check (ref=%s): %w", ref, reverseErr)
	}
	if reverseFound && existingForFake != original {
		return fmt.Errorf("inspect: freeze collision (ref=%s): proposed fake is already claimed by another value", ref)
	}

	// Original is not yet in the store — persist via Store.Put. Store.Put enforces
	// bijection (bolt.go:115 / postgres.go unique index) as a defence-in-depth
	// layer on top of the Get-before-Put check above. Sanitize the Put error:
	// bijection-violation messages from the store layer may include raw original
	// values; strip them here so only an opaque ref is returned (Security V7).
	if err := store.Put(original, fake, cat); err != nil {
		return fmt.Errorf("inspect: freeze put (ref=%s): store rejected the mapping (bijection violation or I/O error)", ref)
	}
	return nil
}

// bareRows derives the deliberate ADDITIONAL bare-segment rows to emit for a
// candidate (D-01 + the Plan-04 SC2 casing fix + quick-260612-hyz FIX 4), from
// the Plan-01 per-segment decomposition (c.Suggestion.SubMappings).
//
// FIX 4 — ROOT-ONLY emission: rows are emitted ONLY for sub-mappings whose
// Original matches the entity's clustered org anchor (realRoot)
// CASE-INSENSITIVELY (strings.EqualFold) — every detected casing of the ROOT
// keeps its own row (orgcorp/Orgcorp/ORGCORP each have their own SubMapping and
// all EqualFold the lowercase RealRoot, preserving the 27-04 multi-casing
// contract exactly), while TAIL segments never get a bare row. A repo-wide
// case-sensitive substring row for a generic tail ("identity"→"dollar") would
// corrupt unrelated identifiers (ManagedIdentityCredential → ManagedDollar…,
// T-Q12-04); the compound row still cleans the full detected identifier.
//
// LIBRARY-CONTRACT note (pre-traced): Entity.RealRoot is json:"-", so on the
// REST freeze path the decoded proposal carries realRoot == "" — bare rows
// already never fire there today (SubMapping.Original is json:"-" too) and the
// explicit realRoot == "" guard keeps that behavior byte-identical. The fix is
// real for in-process callers (tests, single-tenant CLI freeze, any future
// rehydration path) where the full Entity DTO reaches Freeze.
//
// For each ROOT-matching segment that passes the over-match gate
// (eligibleBareRoot) it emits:
//
//   - the LOWERCASE-CANONICAL row (UNCHANGED) keyed on strings.ToLower(sm.Original)
//     mapping to the segment's lowercase fake. This cleans bare lowercase
//     occurrences and lowercase concatenated/URL forms (orgcorp_billing,
//     orgcorpbilling, orgcorp.internal); AND
//
//   - when the DETECTED original is a non-lowercase UPPER/Title casing, an
//     ADDITIONAL row keyed on the EXACT-DETECTED-CASE original (e.g. "ORGCORP",
//     "Orgcorp") mapping to its CASE-MATCHED fake (the same fake WORD with the
//     detected casing PATTERN re-applied — "SKYHAVEN", "Skyhaven").
//
// Why both: the locked engine sweep is a CASE-SENSITIVE strings.Index, so a single
// lowercase-canonical row leaves an UPPER/Title occurrence of the org root in clear
// at clone time (the SC2 gap closed here — WR-01 fix #2). Emitting one extra row
// per detected casing closes that leak WITHOUT breaking bijection: the detected
// "ORGCORP", "Orgcorp", "orgcorp" are DISTINCT originals mapping to DISTINCT fakes
// ("SKYHAVEN", "Skyhaven", "skyhaven"), so no fake claims two originals and the
// per-row reverse-collision guard never fires for legitimate rows. The case-matched
// fake is derived by a pure casing transform of the canonical lowercase fake WORD
// (applyCasing) — never a fresh namer call — so the fake-word identity and the
// per-org coherence are preserved.
//
// Only the casings the scan ACTUALLY detected (present in SubMappings) get an extra
// row — casings are NOT fabricated combinatorially. A mixed/other casing
// (camelCase, internal caps) returns ok=false from applyCasing and falls back to
// the lowercase-canonical row only: the PascalCase-concatenated form (OrgcorpBilling,
// a single token with no delimiter) is NOT a separately-detected org-root casing and
// stays the documented D-08 accepted residual.
//
// Eligibility is judged on the LOWERCASED form (the D-06 over-match defense applied
// once), so a short (2-3 char) root emits ZERO rows in any casing (deferred D-08).
// Segments with an empty fake are skipped (the per-row empty-fake guard would also
// reject them). When two SubMappings collapse to the same key with the same fake the
// map dedupes them; a same-key/different-fake clash is left for the per-row
// reverse-collision guard to surface as an opaque-ref error. bareRows performs NO
// Store I/O; it is pure and deterministic.
func bareRows(c Candidate, realRoot string) map[string]string {
	rows := make(map[string]string)
	// REST-path guard (FIX 4): without the server-side RealRoot (json:"-" strips
	// it on the wire) no bare row can be attributed to the org root — emit none,
	// matching today's REST behavior exactly.
	if realRoot == "" {
		return rows
	}
	for _, sm := range c.Suggestion.SubMappings {
		if sm.Original == "" || sm.Fake == "" {
			continue
		}
		// ROOT-ONLY (FIX 4): only the entity's org root gets bare rows — every
		// detected casing EqualFolds the lowercase RealRoot (27-04 preserved);
		// tail segments are dropped (T-Q12-04 integrity).
		if !strings.EqualFold(sm.Original, realRoot) {
			continue
		}
		lower := strings.ToLower(sm.Original)
		if !eligibleBareRoot(lower) {
			continue
		}
		// (a) the lowercase-canonical row — UNCHANGED.
		rows[lower] = sm.Fake
		// (b) an ADDITIONAL case-matched row for a detected UPPER/Title casing.
		// applyCasing returns ok=false for the all-lower and mixed/other cases, so
		// only a genuinely-detected UPPER or Title casing adds a distinct row
		// (distinct original → distinct fake; bijection preserved).
		if sm.Original != lower {
			if caseMatched, ok := applyCasing(sm.Fake, sm.Original); ok {
				rows[sm.Original] = caseMatched
			}
		}
	}
	return rows
}

// applyCasing re-cases the lowercase canonical fake WORD to match the casing CLASS
// of the detected original, returning (caseMatchedFake, true) for the UPPER and
// Title classes and ("", false) for every other class (all-lower, mixed/internal
// caps, empty). It is the pure, deterministic, ASCII-rune-simple transform behind
// the per-detected-casing bare rows in bareRows (the SC2 gap-closure).
//
// Casing classes (ASCII letters only; non-letter runes ignored for the class
// decision but PRESERVE the detected pattern is not attempted — only the three
// canonical classes are recognised):
//
//   - all-upper  ("ORGCORP")  → strings.ToUpper(fakeLower)  → "SKYHAVEN"  (ok=true)
//   - title      ("Orgcorp")  → first rune upper, rest lower → "Skyhaven"  (ok=true)
//     (leading capital followed by all-lowercase letters)
//   - all-lower  ("orgcorp")  → no extra row needed          → ("", false)
//   - other      ("OrgCorp", "orgCorp", "")                  → ("", false)
//
// CRITICAL: applyCasing re-cases the CANONICAL fake WORD (the one already chosen by
// the namer for the lowercase org token) — it NEVER mints a fresh fake. This keeps
// the fake-word identity coherent across casings (orgcorp/Orgcorp/ORGCORP all share
// the "skyhaven" word, just re-cased) and keeps the three rows bijection-safe
// (distinct cased originals → distinct cased fakes). The "other" classes
// deliberately fall back to the lowercase-canonical row only (no fabricated row):
// the PascalCase-concatenated form is the documented D-08 accepted residual.
//
// fakeLower is expected to be the lowercase fake word (sanitizeLabel always
// lowercases, generator.go:55), so the transform is a one-directional re-casing.
func applyCasing(fakeLower, detectedOriginal string) (string, bool) {
	if detectedOriginal == "" || fakeLower == "" {
		return "", false
	}

	hasUpper := false
	hasLower := false
	hasLetter := false
	for i := 0; i < len(detectedOriginal); i++ {
		b := detectedOriginal[i]
		switch {
		case b >= 'A' && b <= 'Z':
			hasUpper = true
			hasLetter = true
		case b >= 'a' && b <= 'z':
			hasLower = true
			hasLetter = true
		}
	}
	if !hasLetter {
		return "", false
	}

	// all-upper: every letter is uppercase, none lowercase.
	if hasUpper && !hasLower {
		return strings.ToUpper(fakeLower), true
	}

	// title: leading letter uppercase, every subsequent letter lowercase. We scan
	// the letters in order — the first letter must be upper, all following letters
	// must be lower. Non-letter runes do not affect the class decision.
	if hasUpper && hasLower {
		firstLetterSeen := false
		isTitle := true
		for i := 0; i < len(detectedOriginal); i++ {
			b := detectedOriginal[i]
			isUp := b >= 'A' && b <= 'Z'
			isLo := b >= 'a' && b <= 'z'
			if !isUp && !isLo {
				continue
			}
			if !firstLetterSeen {
				// First letter must be uppercase for the title class.
				if !isUp {
					isTitle = false
					break
				}
				firstLetterSeen = true
				continue
			}
			// Every subsequent letter must be lowercase.
			if !isLo {
				isTitle = false
				break
			}
		}
		if isTitle {
			return titleCase(fakeLower), true
		}
		// Mixed/internal-caps (OrgCorp, orgCorp): no extra row (D-08 fall-back).
		return "", false
	}

	// all-lower (hasLower && !hasUpper): the lowercase-canonical row already covers
	// it — no additional row.
	return "", false
}

// titleCase upper-cases the first rune of s and lower-cases the rest. s is expected
// to be a lowercase ASCII fake word; the transform is byte-simple and deterministic.
func titleCase(s string) string {
	if s == "" {
		return s
	}
	b := []byte(s)
	if b[0] >= 'a' && b[0] <= 'z' {
		b[0] -= 'a' - 'A'
	}
	return string(b)
}

// eligibleBareRoot reports whether root may be emitted as its OWN bare Store row
// by Freeze (the D-06 over-match gate). It is consumed by the decomposition emit
// (Task 2): the bare org-root row is written ONLY when this returns true.
//
// A root is eligible iff BOTH hold:
//
//   - it is ORG-CLASSIFIED — it carries an org fingerprint, i.e. it is NOT a
//     convention word, NOT gazetteer/ecosystem noise, NOT a known-namespace token,
//     NOT a public-infra SLD child, and NOT numeric. This reuses the established
//     per-token predicates (isOrgClassifiedToken ∪ isPublicSLDChild), never
//     re-derived. A non-org root has no leak-prevention value as a bare row, so a
//     bare row would only risk over-matching unrelated code.
//
//   - it is at least minBareRootRunes long (the conservative length floor). A
//     short/ambiguous root over-matches and corrupts unrelated identifiers
//     (integrity/availability, NOT a leak). The 2-3 char acronym case is the
//     accepted-deferred residual D-08.
//
// The gate is pure and deterministic (membership lookups + a rune count): the same
// root always yields the same decision. It does NOT change the clone sweep — the
// sweep stays a generic substring sweep that still catches concatenated forms; the
// gate only decides whether the bare-root row is present in the table (D-06).
func eligibleBareRoot(root string) bool {
	// Length floor first (cheap, and the conservative bias of D-06/D-08).
	if utf8.RuneCountInString(root) < minBareRootRunes {
		return false
	}
	// Org-classification: the canonical per-token union (NOT convention, NOT
	// gazetteer noise, NOT known namespace, NOT numeric)...
	if !isOrgClassifiedToken(root, defaultConventionVocab) {
		return false
	}
	// ...plus the public-infra SLD guard (a public registry/cloud/foundation host
	// label carries no org fingerprint — never emit it as a bare row).
	if isPublicSLDChild(root) {
		return false
	}
	return true
}

// inspectOpaqueRef returns a non-reversible hash prefix of s for use in error
// messages and log entries. Mirrors the same contract as engine/generator.go:39
// (opaqueRef) without importing internal/engine for this diagnostic helper.
//
// The first 8 bytes of SHA-256 are base32-encoded for a compact, case-insensitive
// opaque correlation token suitable for log grep.
func inspectOpaqueRef(s string) string {
	h := sha256.Sum256([]byte(s))
	return base32.StdEncoding.EncodeToString(h[:8])
}
