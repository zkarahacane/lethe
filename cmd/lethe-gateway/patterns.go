// patterns.go — Phase 3 Plan 03-03 startup helpers for the engine pattern
// merge (D-05) and the patterns.fp fingerprint (D-07).
//
// mergePatterns produces a deterministic engine.PatternSet from the merged
// global + per-overlay configuration. computePatternsFP derives an opaque
// hex-encoded SHA-256 fingerprint over the secret + sorted+deduplicated
// merged pattern set. The fingerprint flows into cache.New as the 4th
// argument and is persisted to <MarksDir>/patterns.fp after every
// successful pipeline.Runner.Run; mismatches trigger per-upstream
// invalidation in cache.Cache.Get.
//
// Determinism contract:
//   - mergePatterns sorts each list before returning so Go's map-iteration
//     non-determinism (Config.Overlays is map[string]RepoOverlay) cannot
//     leak into the engine surface. Two runs against the same on-disk
//     config produce byte-identical PatternSets.
//   - computePatternsFP feeds the secret through HMAC-SHA256 with a
//     constant tag ("lethe-patterns-fp-v1") before mixing it into the
//     overall SHA-256 hasher. The HMAC output is the only secret-derived
//     bytes that flow into the fingerprint — the raw secret is never
//     hashed directly, never logged, and never persisted to patterns.fp.
//     Bumping the tag string (e.g. to "-v2") is the explicit
//     invalidate-all-caches lever for future ops.
//   - Each sorted pattern list is appended to the hasher with a NUL-byte
//     separator between entries. The separator prevents ["ab", "cd"] and
//     ["abc", "d"] from hashing to the same value (canonical anti-collision
//     discipline).
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
)

// fingerprintTag is the schema-version marker mixed into the HMAC
// computation. Bumping this constant (e.g. to "lethe-patterns-fp-v2")
// invalidates every operator's on-disk patterns.fp sentinel on the next
// startup — the explicit emergency lever documented in the plan.
const fingerprintTag = "lethe-patterns-fp-v1"

// emptyStoreTag is the fixed store-content tag an EMPTY (or nil) per-tenant
// store contributes to the cache fingerprint (Phase 26 Plan 02, Task 1). It is
// the sha256-hex of the canonical empty entry list — a constant — so that an
// empty mapping table reproduces today's fingerprint byte-for-byte when folded
// LAST by computeFingerprint (append-last discipline, identical to the
// CustomTerms / DisabledCategories backward-compat reasoning above).
//
// It MUST equal computeStoreTag(nil); a test (TestStoreTag_EmptyIsFixed) pins
// the equality, and TestFingerprint_EmptyTagIsBackwardCompatible pins that
// folding it is a no-op vs. the legacy computePatternsFP output.
var emptyStoreTag = computeStoreTag(nil)

// mergePatterns collects Config.Global.Patterns and every
// Config.Overlays[*].Patterns into a single engine.PatternSet, sorting
// and deduplicating each field so the result is deterministic across
// runs (Go map iteration is intentionally randomized; the sort+dedup
// here is what tames that for the fingerprint discipline).
//
// The empty PatternSet (returned by an empty Config) behaves identically
// to engine.New per the engine package contract — adding an empty set
// to the engine is a no-op.
func mergePatterns(cfg *config.Config) engine.PatternSet {
	if cfg == nil {
		return engine.PatternSet{}
	}

	var (
		tlds   []string
		allow  []string
		suffix []string
		terms  []string
	)

	tlds = append(tlds, cfg.Global.Patterns.ExtraFQDNTLDs...)
	allow = append(allow, cfg.Global.Patterns.AllowlistAdditions...)
	suffix = append(suffix, cfg.Global.Patterns.ExtraNamespaceSuffixes...)
	terms = append(terms, cfg.Global.Patterns.CustomTerms...)

	for _, overlay := range cfg.Overlays {
		tlds = append(tlds, overlay.Patterns.ExtraFQDNTLDs...)
		allow = append(allow, overlay.Patterns.AllowlistAdditions...)
		suffix = append(suffix, overlay.Patterns.ExtraNamespaceSuffixes...)
		terms = append(terms, overlay.Patterns.CustomTerms...)
	}

	return engine.PatternSet{
		ExtraFQDNTLDs:          sortDedup(tlds),
		AllowlistAdditions:     sortDedup(allow),
		ExtraNamespaceSuffixes: sortDedup(suffix),
		CustomTerms:            sortDedup(terms),
	}
}

// sortDedup returns a sorted, deduplicated copy of in. The caller-owned
// input slice is not mutated. Returns nil when in is empty so that an
// absent config field round-trips to a nil engine.PatternSet field
// (matches the engine.NewWithPatterns "empty PatternSet is a no-op"
// invariant).
func sortDedup(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	out = slices.Compact(out)
	return out
}

// computePatternsFP derives an opaque hex-encoded SHA-256 fingerprint
// from the secret and the merged pattern set. The fingerprint flows into
// cache.New verbatim and is persisted by cache.Cache.Get after every
// successful refresh. A change in either input produces a different
// fingerprint — the cache then invalidates the affected per-upstream
// directory on the next Get.
//
// Algorithm (T-03-03-05 mitigation — secret is HMAC'd, never hashed directly):
//
//  1. mac := HMAC-SHA256(secret, fingerprintTag)
//  2. h := SHA-256.New()
//  3. h.Write(mac)
//  4. for each sorted list: for each entry: h.Write(entry); h.Write(0x00)
//  5. fingerprint := hex(h.Sum(nil))
//
// Caller is responsible for passing a sorted+deduplicated PatternSet
// (mergePatterns does this) — computePatternsFP does NOT re-sort, since
// the deterministic ordering is part of the cache.New contract and must
// match what gets persisted to disk byte-for-byte.
func computePatternsFP(secret []byte, set engine.PatternSet) string {
	return computeFingerprint(secret, set, emptyStoreTag)
}

// computeFingerprint is computePatternsFP with the per-tenant store-content tag
// folded in (Phase 26 Plan 02, Task 1). The cache fingerprint must rotate when a
// freeze writes new original→fake rows into the per-tenant store — otherwise the
// on-disk patterns.fp sentinel stays equal, the cache is NOT rebuilt, and the
// frozen table never reaches the clone (FRONT 1 of RUNTIME-INSPECT-DIAGNOSIS.md).
//
// The storeTag is appended LAST, AFTER DisabledCategories, for the EXACT same
// reason CustomTerms / DisabledCategories were appended last: an EMPTY store
// contributes the fixed emptyStoreTag, which is folded as a NO-OP so an empty
// mapping table reproduces today's fingerprint byte-for-byte and every existing
// table-less cache stays warm. A freeze rotates the tag → rotates the
// fingerprint → the sentinel mismatch → os.RemoveAll → rebuild re-anonymizes on
// the next clone (APPLY-01 SC#1/SC#6, API-01).
//
// The storeTag is itself a one-way sha256 hex digest (computeStoreTag); no raw
// entry value ever flows into the fingerprint or the patterns.fp sentinel
// (T-26.2-01). The HMAC-over-secret discipline is unchanged.
func computeFingerprint(secret []byte, set engine.PatternSet, storeTag string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(fingerprintTag))
	hashedSecret := mac.Sum(nil)

	h := sha256.New()
	h.Write(hashedSecret)
	writeNullSepList(h, set.ExtraFQDNTLDs)
	writeNullSepList(h, set.AllowlistAdditions)
	writeNullSepList(h, set.ExtraNamespaceSuffixes)
	// CustomTerms is appended AFTER the three original lists — never reordered.
	// The list order is part of the cache.New byte-for-byte fingerprint contract;
	// appending keeps an empty term set producing today's fingerprint (existing
	// term-less caches keep working) while a term change rotates it (D-06,
	// RESEARCH Pitfall 2/4 cache invalidation).
	writeNullSepList(h, set.CustomTerms)
	// DisabledCategories is appended LAST among the PatternSet lists (Phase 17,
	// D-03), AFTER CustomTerms, for the exact same reason CustomTerms was appended
	// last: an EMPTY disabled set (the overwhelming majority — no per-repo override)
	// writes nothing here, so every existing no-override cache keeps producing
	// today's fingerprint and stays warm (Alt B). A per-repo category toggle adds a
	// category name and ROTATES the fingerprint, so the existing patterns.fp
	// sentinel mismatch -> os.RemoveAll -> rebuild path re-anonymizes on the next
	// clone (SC#2). The list is sorted+deduped by disabledCategoryStrings so
	// map-iteration order cannot thrash the cache.
	writeNullSepList(h, disabledCategoryStrings(set.DisabledCategories))
	// The store-content tag is folded LAST OF ALL (Phase 26 Plan 02, Task 1). The
	// fixed emptyStoreTag is a NO-OP (writes nothing) so an empty table reproduces
	// the legacy computePatternsFP output byte-for-byte; a non-empty tag is written
	// NUL-terminated so it composes with the same anti-collision discipline as the
	// lists above.
	if storeTag != "" && storeTag != emptyStoreTag {
		_, _ = h.Write([]byte(storeTag))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// computeStoreTag derives a deterministic, order-independent sha256-hex tag over
// the per-tenant store contents (Phase 26 Plan 02, Task 1). It is folded into the
// cache fingerprint by computeFingerprint so a freeze (which appends original→fake
// rows to the store) ROTATES the fingerprint and forces a rebuild on the next
// clone.
//
// Determinism + order-independence: the bijection store gives NO ordering
// guarantee for List(), so the entries are sorted by (Original, Fake, Category)
// ascending BEFORE hashing — two stores holding the same entries in different
// iteration orders produce the same tag (a warm cache must not thrash on
// iteration order). Each entry's three fields are written NUL-separated (the same
// canonical anti-collision discipline writeNullSepList uses), with a record
// terminator between entries so ["a","",""],["", "a", ""] cannot collide.
//
// An empty (or nil) slice returns the FIXED tag of the canonical empty hasher —
// captured once as emptyStoreTag — so an empty table folds as a no-op into the
// fingerprint (backward-compat). The output is a one-way digest: no raw Original
// / Fake value is ever recoverable from it (T-26.2-01), so it is safe to persist
// inside the patterns.fp sentinel on disk.
func computeStoreTag(entries []engine.Entry) string {
	sorted := append([]engine.Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Original != sorted[j].Original {
			return sorted[i].Original < sorted[j].Original
		}
		if sorted[i].Fake != sorted[j].Fake {
			return sorted[i].Fake < sorted[j].Fake
		}
		return sorted[i].Category < sorted[j].Category
	})

	h := sha256.New()
	for _, e := range sorted {
		h.Write([]byte(e.Original))
		h.Write([]byte{0})
		h.Write([]byte(e.Fake))
		h.Write([]byte{0})
		h.Write([]byte(string(e.Category)))
		h.Write([]byte{0})
		// Record terminator (a second NUL) so adjacent entries' field runs cannot
		// be re-parsed into a different entry boundary — canonical anti-collision.
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// mergeRepoPatternSet folds the per-repo resolved config (repo) ON TOP of the
// gateway's global merged pattern set (global), producing the EFFECTIVE
// engine.PatternSet the per-repo engine + fingerprint use (Phase 17, D-03/D-04).
//
// The list fields (ExtraFQDNTLDs / AllowlistAdditions / ExtraNamespaceSuffixes /
// CustomTerms) are UNIONED then sorted+deduped so the global operator extensions
// AND the per-repo additions both take effect, deterministically. CustomTerms has
// no per-repo dimension (the mapcfg config does not carry custom terms), so it is
// carried verbatim from the global set. DisabledCategories comes ONLY from the
// resolved per-repo config (the global set never disables a category).
//
// Determinism contract: an EMPTY resolved config (a no-override repo) yields a
// result byte-identical to `global` — same sorted lists, nil DisabledCategories —
// so its computePatternsFP equals the tenant default (Alt B cache stays warm). A
// per-repo toggle adds a disabled category and rotates the fingerprint.
func mergeRepoPatternSet(global, repo engine.PatternSet) engine.PatternSet {
	return engine.PatternSet{
		ExtraFQDNTLDs:          sortDedup(concat(global.ExtraFQDNTLDs, repo.ExtraFQDNTLDs)),
		AllowlistAdditions:     sortDedup(concat(global.AllowlistAdditions, repo.AllowlistAdditions)),
		ExtraNamespaceSuffixes: sortDedup(concat(global.ExtraNamespaceSuffixes, repo.ExtraNamespaceSuffixes)),
		// CustomTerms is global-only (no per-repo custom terms in mapcfg config).
		CustomTerms: sortDedup(concat(global.CustomTerms, repo.CustomTerms)),
		// DisabledCategories is per-repo only — the global merged set never disables.
		DisabledCategories: repo.DisabledCategories,
	}
}

// concat returns a new slice with all elements of a then b (neither input is
// mutated). nil inputs are tolerated.
func concat(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make([]string, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return out
}

// disabledCategoryStrings converts a PatternSet.DisabledCategories slice into a
// sorted, deduplicated list of category-name strings for the fingerprint fold.
// Returns nil for an empty/nil input so an unconfigured repo writes nothing into
// computePatternsFP (Alt B byte-identical no-override fingerprint). Sorting is the
// same determinism discipline mergePatterns applies to every other list.
func disabledCategoryStrings(cats []engine.Category) []string {
	if len(cats) == 0 {
		return nil
	}
	out := make([]string, 0, len(cats))
	for _, c := range cats {
		out = append(out, string(c))
	}
	return sortDedup(out)
}

// writeNullSepList writes each string in items to h followed by a NUL
// byte. The NUL separator is the canonical anti-collision discipline —
// prevents ["ab", "cd"] from hashing to the same value as ["abc", "d"].
func writeNullSepList(h interface {
	Write([]byte) (int, error)
}, items []string) {
	for _, v := range items {
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
}
