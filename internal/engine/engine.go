// Package engine implements the core anonymization/deanonymization logic.
package engine

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/zkarahacane/lethe/internal/types"
)

// Category is an alias for types.Category — exported from the engine package
// so consumers of engine need not import internal/types directly.
type Category = types.Category

// Entry is an alias for types.Entry — exported from the engine package.
type Entry = types.Entry

// Re-export category constants for consumers of engine.
const (
	CategoryFQDN      = types.CategoryFQDN
	CategoryIPv4      = types.CategoryIPv4
	CategoryNamespace = types.CategoryNamespace
	CategoryHostname  = types.CategoryHostname
	CategoryTerm      = types.CategoryTerm
)

// Store is the mapping persistence interface.
// Defined here in the engine package (the consumer), not in internal/mapping (the producer).
// Per CLAUDE.md: "Interfaces defined by the consumer, not the producer."
// internal/mapping.BoltStore satisfies this interface without importing engine —
// this breaks any potential import cycle: engine → mapping is fine; mapping → engine is forbidden.
type Store interface {
	Get(original string) (fake string, found bool, err error)
	GetReverse(fake string) (original string, found bool, err error)
	Put(original, fake string, category Category) error
	List() ([]Entry, error)
	Export() (map[string]Entry, error)
	Close() error
}

// DefaultMaxInputSize is the default upper bound on the byte length of an
// Anonymize input. Beyond this size Anonymize passes the content through
// UNCHANGED rather than allocating proportional working memory for detection
// (D-01) — the guard is a memory bound, not a viability assumption, and never
// aborts the pipeline.
//
// The largest blob in the kubernetes/kubernetes validation corpus is NOT a
// source file: it is a 64.1 MiB committed binary
// (test/images/sample-device-plugin/sampledeviceplugin), ~32× a typical large
// source file. That binary is caught by the binary gate (it contains NUL bytes)
// before the size check ever runs, so it is skipped regardless of this limit.
// 50 MiB is small enough to keep several concurrent requests within the
// gateway's memory budget while letting all real text blobs through; the rare
// oversized text blob passes through (D-01) rather than erroring.
const DefaultMaxInputSize = 50 * 1024 * 1024

// Engine holds the server secret and wires together the store.
// No global mutable state — all state is on the struct.
//
// MaxInputSize bounds the byte length of inputs accepted by Anonymize.
// Zero means "use DefaultMaxInputSize"; a negative value disables the check
// (intended for tests that deliberately want to feed large inputs through).
//
// fqdnRE / namespaceRE are the per-engine compiled detector regexps (D-05).
// When constructed via New, they reference the package-level defaults
// (reFQDN, reNamespace). When constructed via NewWithPatterns, they hold
// freshly-compiled regexps that fold the operator-supplied PatternSet
// extensions into the default alternations. allowlist is the merged
// (defaults ∪ PatternSet.AllowlistAdditions) list passed to filterAllowlist.
type Engine struct {
	secret       []byte
	store        Store
	MaxInputSize int

	fqdnRE      *regexp.Regexp
	namespaceRE *regexp.Regexp
	allowlist   []string

	// customTermRE is the compiled word-boundary alternation of the operator-
	// supplied PatternSet.CustomTerms (case-insensitive). It is nil when no
	// custom terms are configured, in which case the term detector is skipped.
	customTermRE *regexp.Regexp

	// disabledCategories is the Phase-17 detect-time category gate (D-05),
	// folded into a set at construction from PatternSet.DisabledCategories.
	// detectAllWith skips a disabled category's whole loop so no new
	// substitution is minted for it — both Anonymize and Detect honour it.
	// It is nil when nothing is disabled, leaving the engine byte-identical to
	// one built without the field. It NEVER affects Deanonymize, which is
	// store-driven and ignores the detector entirely (SC#2).
	disabledCategories map[types.Category]bool
}

// New constructs an Engine. Returns an error if secret is missing or empty.
// ENG requirement: engine refuses to start without LETHE_SECRET (D-08).
//
// MaxInputSize defaults to DefaultMaxInputSize. Callers that need a different
// limit can set Engine.MaxInputSize directly after construction.
//
// New is the bridge constructor preserved for backward compatibility. It is
// equivalent to NewWithPatterns(secret, store, PatternSet{}) — Phase 3
// configured-pattern engines go through NewWithPatterns directly. Existing
// call sites in internal/cache/ and internal/pipeline/ keep
// working unchanged.
func New(secret []byte, store Store) (*Engine, error) {
	return NewWithPatterns(secret, store, PatternSet{})
}

// NewWithPatterns constructs an Engine whose detector alternations and
// allowlist are extended by the supplied PatternSet (D-05, D-06). The
// PatternSet is treated as additive on top of the package defaults; the
// empty PatternSet{} value behaves identically to New, which lets us keep
// engine.New as a thin wrapper without duplicating validation logic.
//
// Validation (D-06):
//   - secret must not be empty (same gate as New — D-08).
//   - PatternSet.ExtraFQDNTLDs entries must start with '.'.
//   - PatternSet.AllowlistAdditions entries must not be empty.
//
// Compiled regexps are stored on *Engine so applyReplacements remains a
// single-call hot path with no per-Anonymize regexp construction.
func NewWithPatterns(secret []byte, store Store, set PatternSet) (*Engine, error) {
	if len(secret) == 0 {
		return nil, fmt.Errorf("engine: secret must not be empty")
	}
	if err := validatePatternSet(set); err != nil {
		return nil, err
	}

	// Compile per-engine regexps from the merged TLD / suffix lists. When
	// the PatternSet is empty, the merged lists are identical to the
	// defaults and the produced regexp source matches the default form
	// byte-for-byte (modulo deterministic sort order). We could short-
	// circuit to the package-level defaults in that case, but recompiling
	// keeps the code path uniform and the cost is negligible (a one-time
	// allocation at startup).
	fqdn, err := regexp.Compile(buildFQDNPattern(mergedFQDNTLDs(set)))
	if err != nil {
		return nil, fmt.Errorf("engine: compile FQDN regexp: %w", err)
	}
	namespace, err := regexp.Compile(buildNamespacePattern(mergedNamespaceSuffixes(set)))
	if err != nil {
		return nil, fmt.Errorf("engine: compile namespace regexp: %w", err)
	}

	// Compile the custom-term word-boundary alternation. buildCustomTermPattern
	// returns "" when no (non-empty) terms are supplied, in which case the
	// detector is skipped entirely (customTermRE stays nil).
	var termRE *regexp.Regexp
	if src := buildCustomTermPattern(set.CustomTerms); src != "" {
		termRE, err = regexp.Compile(src)
		if err != nil {
			return nil, fmt.Errorf("engine: compile custom-term regexp: %w", err)
		}
	}

	return &Engine{
		secret:             secret,
		store:              store,
		MaxInputSize:       DefaultMaxInputSize,
		fqdnRE:             fqdn,
		namespaceRE:        namespace,
		allowlist:          mergedAllowlist(set),
		customTermRE:       termRE,
		disabledCategories: disabledCategorySet(set.DisabledCategories),
	}, nil
}

// disabledCategorySet folds the PatternSet.DisabledCategories slice into a
// lookup set, returning nil when the slice is empty so an engine with nothing
// disabled carries a nil map (byte-identical to the pre-Phase-17 form). The
// CategoryTerm entry is intentionally accepted-but-inert: detectAllWith never
// gates the term detector on the set, so a stray CategoryTerm here is a no-op.
func disabledCategorySet(cats []types.Category) map[types.Category]bool {
	if len(cats) == 0 {
		return nil
	}
	out := make(map[types.Category]bool, len(cats))
	for _, c := range cats {
		out[c] = true
	}
	return out
}

// maxInputSize resolves the effective limit, honouring the zero-means-default
// and negative-means-unlimited conventions documented on the field.
func (e *Engine) maxInputSize() int {
	if e.MaxInputSize == 0 {
		return DefaultMaxInputSize
	}
	return e.MaxInputSize
}

// isBinary reports whether content contains a NUL byte.
// Binary files are passed through unchanged — no regexp work performed (ENG-05).
func isBinary(content []byte) bool {
	return bytes.IndexByte(content, 0) >= 0
}

// Anonymize applies the frozen mapping table to content by substituting every
// stored original→fake row over the blob — a PURE store-driven forward sweep
// (APPLY-01, "the vanne"). Returns content unchanged when binary (ENG-05).
// Errors from sub-calls are wrapped with the "engine:" package prefix per
// CLAUDE.md.
//
// As of Phase 26 the clone path no longer runs the 4 runtime regex detectors
// (engine.Detect): the human-curated table built by inspect scan → review →
// freeze is the SOLE source of anonymization. The forward sweep is the symmetric
// image of applyReverseReplacements (the push/Deanonymize pass) — it reads
// store.List() and splices the Fake for every occurrence of each Original,
// longest-match-first with deterministic ordering.
//
// ACCEPTED CONSEQUENCE (T-26.1-02, locked design — APPLY-01, ROADMAP SC#2):
// nothing is anonymized until it is in the table. A value ABSENT from the store
// passes through Anonymize IN CLEAR — including a value the old regex detectors
// would have flagged (an FQDN/IP/namespace). This is a conscious residual risk,
// not a silent gap: the mitigation is the scan→curate→freeze workflow delivered
// downstream, and the unfrozen-passthrough behaviour is pinned by a test.
//
// Pipeline:
//  1. Binary gate: NUL-byte → passthrough (ENG-05). Runs FIRST so a giant
//     committed binary is skipped regardless of size and never hits the size
//     guard (D-01: the 64.1 MiB k8s device-plugin binary must not abort a clone).
//  2. Size guard: oversize → passthrough (D-01). An input larger than
//     MaxInputSize is returned unchanged rather than erroring — the guard is a
//     memory bound, not a fatal rejection. Pass-through is bijection-safe (it
//     mints no mappings, so Deanonymize returns it verbatim too) and
//     framing-safe (len out == len in).
//  3. applyForwardReplacements → store-driven longest-match-first substitution
//     of every frozen original by its fake (no detection, no minting).
func (e *Engine) Anonymize(content []byte) ([]byte, error) {
	if isBinary(content) {
		return content, nil
	}
	if limit := e.maxInputSize(); limit > 0 && len(content) > limit {
		// D-01: oversized text passes through unmodified instead of erroring.
		// A single giant text blob has no infrastructure identifiers worth the
		// proportional working-memory cost and must never abort the pipeline.
		// The skipped-oversize event is logged one layer up by the pipeline
		// Transform callback (the engine stays logger-free); any such log uses
		// opaque refs/counts, never blob bytes (T-06.1-01-ID).
		return content, nil
	}
	result, _, err := e.applyForwardReplacements(string(content))
	if err != nil {
		return nil, fmt.Errorf("engine: forward sweep: %w", err)
	}
	return []byte(result), nil
}

// applyForwardReplacements walks the entire mapping store, finds every
// occurrence of each frozen Original inside the input, picks the longest-match-
// first non-overlapping set, and emits the Fakes. It is the forward (real→fake)
// symmetric image of applyReverseReplacements (the fake→real push pass) and
// reuses the identical ordering and overlap arbitration so round-trip and
// determinism hold.
//
// Algorithm (mirrors applyReverseReplacements):
//  1. Load all (original → fake) pairs via store.List().
//  2. Sort entries by Original length descending so a longer original wins the
//     overlap arbitration (with an Original-asc stable tiebreak for determinism).
//  3. For each entry, scan the input with strings.Index and record every hit.
//  4. Greedy overlap removal: walk hits in (length desc, start asc, original
//     asc, fake asc) order — the exact tiebreak of the reverse pass — and accept
//     a hit only if it does not intersect an accepted span.
//  5. Sort accepted hits by start ascending and splice the Fakes in one pass.
//
// It returns the rewritten string AND the count of accepted (applied)
// substitutions per category, so CountingEngine can tally exactly what the
// sweep rewrote without a second pass or reintroducing engine.Detect.
//
// Complexity is O(F · N) where F is the frozen table size and N is the input
// length — bounded the same way the reverse sweep is (binary gate + size guard
// cap N). Aho-Corasick is the documented upgrade path if F grows (T-26.1-04).
func (e *Engine) applyForwardReplacements(input string) (string, map[Category]int, error) {
	entries, err := e.store.List()
	if err != nil {
		return "", nil, fmt.Errorf("engine: store list: %w", err)
	}
	if len(entries) == 0 || input == "" {
		return input, nil, nil
	}

	// Sort entries by original length descending — longer originals are
	// prioritised in the overlap arbitration below so an original that contains
	// a shorter original as a substring wins (no partial-token corruption).
	sort.SliceStable(entries, func(i, j int) bool {
		if len(entries[i].Original) != len(entries[j].Original) {
			return len(entries[i].Original) > len(entries[j].Original)
		}
		// Stable tiebreak for determinism.
		return entries[i].Original < entries[j].Original
	})

	type hit struct {
		start    int
		end      int
		fake     string
		original string
		category Category
	}
	var hits []hit
	for _, ent := range entries {
		if ent.Original == "" {
			// Defensive: an empty original would cause an infinite loop in
			// strings.Index. Skip silently — Put does not produce empty originals.
			continue
		}
		from := 0
		for {
			idx := strings.Index(input[from:], ent.Original)
			if idx < 0 {
				break
			}
			absStart := from + idx
			hits = append(hits, hit{
				start:    absStart,
				end:      absStart + len(ent.Original),
				fake:     ent.Fake,
				original: ent.Original,
				category: ent.Category,
			})
			from = absStart + len(ent.Original)
		}
	}
	if len(hits) == 0 {
		return input, nil, nil
	}

	// Sort hits longest-first, then earliest start, then by original (and finally
	// by fake) for determinism. This is the EXACT mirror of the reverse pass,
	// which tiebreaks on original (applyReverseReplacements). Arbitrating on a
	// stable property of the *original* — not the fake — is what makes the two
	// passes true symmetric images: two semantically-equivalent frozen tables
	// minted in a different order can never splice different bytes for the same
	// contested span, so round-trip identity holds (CR-01).
	sort.SliceStable(hits, func(i, j int) bool {
		li := hits[i].end - hits[i].start
		lj := hits[j].end - hits[j].start
		if li != lj {
			return li > lj
		}
		if hits[i].start != hits[j].start {
			return hits[i].start < hits[j].start
		}
		if hits[i].original != hits[j].original {
			return hits[i].original < hits[j].original
		}
		return hits[i].fake < hits[j].fake
	})

	// Greedy interval merge: accept hits in priority order, skipping any that
	// overlap an already-accepted span. Two half-open intervals [a, b) and
	// [c, d) overlap iff a < d && c < b.
	accepted := make([]hit, 0, len(hits))
	for _, h := range hits {
		overlap := false
		for _, a := range accepted {
			if h.start < a.end && a.start < h.end {
				overlap = true
				break
			}
		}
		if !overlap {
			accepted = append(accepted, h)
		}
	}

	// Re-sort accepted hits by start position ascending so we can stream the
	// output in a single pass.
	sort.Slice(accepted, func(i, j int) bool {
		return accepted[i].start < accepted[j].start
	})

	counts := make(map[Category]int, len(accepted))
	var b strings.Builder
	b.Grow(len(input))
	pos := 0
	for _, h := range accepted {
		if h.start < pos {
			// Should be impossible after overlap removal — guard anyway.
			return "", nil, fmt.Errorf("engine: applyForwardReplacements: overlap detected at offset %d (pos=%d)", h.start, pos)
		}
		b.WriteString(input[pos:h.start])
		b.WriteString(h.fake)
		counts[h.category]++
		pos = h.end
	}
	b.WriteString(input[pos:])
	return b.String(), counts, nil
}

// AnonymizeCounted runs the SAME store-driven forward sweep as Anonymize and
// additionally returns the per-category count of substitutions actually applied.
// It is the count source for the pipeline CountingEngine (Phase 26): the stats
// reflect what the sweep truly rewrote, not what an out-of-band regex Detect
// pass would have flagged. The returned bytes are byte-identical to Anonymize's.
//
// The binary and oversize gates match Anonymize exactly, so a skipped blob
// returns its content unchanged with a nil count map (it contributes zero).
func (e *Engine) AnonymizeCounted(content []byte) ([]byte, map[Category]int, error) {
	if isBinary(content) {
		return content, nil, nil
	}
	if limit := e.maxInputSize(); limit > 0 && len(content) > limit {
		return content, nil, nil
	}
	result, counts, err := e.applyForwardReplacements(string(content))
	if err != nil {
		return nil, nil, fmt.Errorf("engine: forward sweep: %w", err)
	}
	return []byte(result), counts, nil
}

// applyReplacements rebuilds the input string by splicing fake values in place of
// each match. Matches must be non-overlapping and sorted by start position
// ascending — guaranteed by deduplicateMatches.
//
// The output is constructed with a single strings.Builder pass: non-matched
// segments are copied verbatim and each match span is replaced by the fake
// returned by getOrGenerate (which handles store lookup, bijection retry, and
// persistence).
func (e *Engine) applyReplacements(input string, matches []match) (string, error) {
	if len(matches) == 0 {
		return input, nil
	}
	var b strings.Builder
	// Pre-grow: the output is at least as long as the input minus the matched
	// spans plus the average fake length. We do not know fake lengths ahead of
	// time, so we settle for the input length as a conservative lower bound.
	b.Grow(len(input))
	pos := 0
	for _, m := range matches {
		// Defensive guard: deduplicateMatches sorts ascending and removes
		// overlaps, so m.start must be >= pos. If not, the invariant has been
		// broken by an upstream change — fail loudly rather than corrupt the
		// output.
		if m.start < pos {
			return "", fmt.Errorf("engine: applyReplacements: overlap detected at offset %d (pos=%d)", m.start, pos)
		}
		b.WriteString(input[pos:m.start])
		fake, err := e.getOrGenerate(m.original, m.category)
		if err != nil {
			// Do NOT leak the original infrastructure value into the error
			// message — logs are routinely shipped off-host. Use an opaque
			// hash prefix for diagnostic correlation instead (T-01-14).
			return "", fmt.Errorf("engine: replacement for value <%s> category %s: %w", opaqueRef(m.original), m.category, err)
		}
		b.WriteString(fake)
		pos = m.end
	}
	b.WriteString(input[pos:])
	return b.String(), nil
}

// Deanonymize reverses anonymization by substituting every known fake value
// with its original counterpart drawn from the mapping store. Returns content
// unchanged when binary (ENG-05).
//
// Deanonymization is purely store-driven — no regexp matching is performed:
// the store is the authoritative inventory of fakes that this engine has
// produced. This makes the operation symmetric with Anonymize and avoids any
// risk of the reverse pass mis-identifying a substring that happens to look
// like a fake.
func (e *Engine) Deanonymize(content []byte) ([]byte, error) {
	if isBinary(content) {
		return content, nil
	}
	result, err := e.applyReverseReplacements(string(content))
	if err != nil {
		return nil, fmt.Errorf("engine: deanonymize: %w", err)
	}
	return []byte(result), nil
}

// applyReverseReplacements walks the entire mapping store, finds every
// occurrence of each fake value inside the input, picks the longest-match-first
// non-overlapping set, and emits the originals.
//
// Algorithm (mirrors Anonymize's longest-match-first invariant):
//  1. Load all (fake → original) pairs via store.List().
//  2. Sort fakes by length descending so longer fakes win the overlap arbitration.
//  3. For each fake, scan the input with strings.Index and record every hit.
//  4. Greedy overlap removal: walk hits in (length desc, start asc) order and
//     accept a hit only if it does not intersect any already-accepted span.
//  5. Sort accepted hits by start position ascending and splice the originals.
//
// The complexity is O(F · N) where F is the number of distinct fakes in the
// store and N is the length of input. For a single engine session F stays
// small (one entry per detected pattern across all processed files), so this
// remains practical. If F ever becomes large enough to matter, an Aho-Corasick
// matcher built from the fakes is the natural upgrade — same algorithmic shape,
// O(N) per scan.
func (e *Engine) applyReverseReplacements(input string) (string, error) {
	entries, err := e.store.List()
	if err != nil {
		return "", fmt.Errorf("engine: store list: %w", err)
	}
	if len(entries) == 0 || input == "" {
		return input, nil
	}

	// Sort entries by fake length descending — longer fakes are prioritised
	// in the overlap arbitration below so a fake that contains a shorter
	// fake as a substring wins.
	sort.SliceStable(entries, func(i, j int) bool {
		if len(entries[i].Fake) != len(entries[j].Fake) {
			return len(entries[i].Fake) > len(entries[j].Fake)
		}
		// Stable tiebreak for determinism.
		return entries[i].Fake < entries[j].Fake
	})

	// Collect all hits across all fakes. We preserve the entry's fake length
	// implicitly via the hit's (end - start) span.
	type hit struct {
		start    int
		end      int
		original string
	}
	var hits []hit
	for _, ent := range entries {
		if ent.Fake == "" {
			// Defensive: a corrupted store entry with an empty fake would
			// cause an infinite loop in strings.Index. Skip silently — the
			// inserter (Put) does not produce empty fakes.
			continue
		}
		from := 0
		for {
			idx := strings.Index(input[from:], ent.Fake)
			if idx < 0 {
				break
			}
			absStart := from + idx
			hits = append(hits, hit{
				start:    absStart,
				end:      absStart + len(ent.Fake),
				original: ent.Original,
			})
			from = absStart + len(ent.Fake)
		}
	}
	if len(hits) == 0 {
		return input, nil
	}

	// Sort hits longest-first, then earliest start, then by original for
	// determinism. The longest-match-first ordering ensures the same overlap
	// arbitration semantics as the forward pass (DET-06).
	sort.SliceStable(hits, func(i, j int) bool {
		li := hits[i].end - hits[i].start
		lj := hits[j].end - hits[j].start
		if li != lj {
			return li > lj
		}
		if hits[i].start != hits[j].start {
			return hits[i].start < hits[j].start
		}
		return hits[i].original < hits[j].original
	})

	// Greedy interval merge: accept hits in priority order, skipping any
	// that overlap an already-accepted span. Two half-open intervals
	// [a, b) and [c, d) overlap iff a < d && c < b.
	accepted := make([]hit, 0, len(hits))
	for _, h := range hits {
		overlap := false
		for _, a := range accepted {
			if h.start < a.end && a.start < h.end {
				overlap = true
				break
			}
		}
		if !overlap {
			accepted = append(accepted, h)
		}
	}

	// Re-sort accepted hits by start position ascending so we can stream the
	// output in a single pass.
	sort.Slice(accepted, func(i, j int) bool {
		return accepted[i].start < accepted[j].start
	})

	var b strings.Builder
	b.Grow(len(input))
	pos := 0
	for _, h := range accepted {
		if h.start < pos {
			// Should be impossible after overlap removal — guard anyway.
			return "", fmt.Errorf("engine: applyReverseReplacements: overlap detected at offset %d (pos=%d)", h.start, pos)
		}
		b.WriteString(input[pos:h.start])
		b.WriteString(h.original)
		pos = h.end
	}
	b.WriteString(input[pos:])
	return b.String(), nil
}
