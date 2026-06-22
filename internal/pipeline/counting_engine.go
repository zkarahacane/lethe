// counting_engine.go productionizes the test-only countingEngine seam
// (counting_engine_test.go) into a real per-git-operation substitution counter
// (Phase 17, D-06). It wraps an *engine.Engine, delegates Anonymize, and
// accumulates per-category substitution counts under sync/atomic so the gateway
// can write the mapping_stats row ONCE per git operation from the accumulated
// delta — never a COUNT(*) over the mappings bijection (which has no repo
// dimension and would over-count, D-06).
//
// Count source (Phase 26 — "the vanne"): the per-call count is the set of STORE
// substitutions the forward sweep ACTUALLY applies, obtained from
// engine.AnonymizeCounted (which runs the same applyForwardReplacements as
// Anonymize and tallies accepted hits per the store entry's Category). This
// REPLACES the previous engine.Detect pre-pass: after the clone became a pure
// store-driven table-applier, Detect (the old 4 regex detectors) no longer
// reflects what Anonymize substitutes, so counting Detect spans would be wrong.
// AnonymizeCounted returns the rewritten bytes AND the count in one pass, so
// counting is byte-aligned with substitution by construction (no second pass,
// no risk of drift).
//
// SECURITY: the counter never sees or stores any original/fake value — only
// category names and integer tallies. It cannot delete a mapping (bijection stays
// append-only, the Phase-17 thesis).
package pipeline

import (
	"sync/atomic"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/types"
)

// countedCategories is the fixed set of engine categories the wrapper tallies. It
// mirrors the structured categories plus the custom-term category, so a category
// with no frozen rows simply contributes zero. Declared as a slice so the
// snapshot map has a stable, complete key set even for categories with a zero
// count in a given op.
var countedCategories = []types.Category{
	types.CategoryFQDN,
	types.CategoryIPv4,
	types.CategoryNamespace,
	types.CategoryHostname,
	types.CategoryTerm,
}

// CountingEngine wraps an *engine.Engine and accumulates per-category
// substitution counts across every Anonymize call in one git operation. It is
// safe under -race: the per-category counters are int64 mutated only via
// sync/atomic, so the pipeline's io.Pipe fan-out (concurrent Anonymize calls) is
// race-free.
type CountingEngine struct {
	eng *engine.Engine

	// counts holds one atomic int64 per category in countedCategories, indexed by
	// the category string. The map itself is never mutated after construction
	// (keys are fixed), so concurrent reads of the *int64 values are safe; only the
	// pointed-to int64 is touched, always atomically.
	counts map[types.Category]*int64
}

// NewCountingEngine wraps eng. Panics on a nil engine — a nil engine is a
// programmer error at construction time (mirrors pipeline.NewRunner).
func NewCountingEngine(eng *engine.Engine) *CountingEngine {
	if eng == nil {
		panic("pipeline: nil engine for CountingEngine")
	}
	counts := make(map[types.Category]*int64, len(countedCategories))
	for _, c := range countedCategories {
		var n int64
		counts[c] = &n
	}
	return &CountingEngine{eng: eng, counts: counts}
}

// Anonymize substitutes the frozen store table over data AND counts exactly the
// per-category substitutions the forward sweep applied, in a single pass, via
// engine.AnonymizeCounted. The count is folded into the atomic per-category
// accumulators. The returned bytes are byte-identical to engine.Anonymize.
//
// Error handling — AnonymizeCounted has TWO error sources, NOT one:
//
//  1. store.List() — a store-level failure. Re-running the sweep would re-issue
//     the same List() and fail identically; it cannot recover.
//  2. the applyForwardReplacements overlap-guard ("overlap detected at offset
//     …") — an UNRECOVERABLE invariant violation. It is fully deterministic, so
//     re-running the identical sweep just re-fires the identical guard.
//
// The previous implementation fell back to c.eng.Anonymize(data) on ANY error,
// claiming "the only error source is store.List()". That comment was false and
// the fallback was futile: Anonymize runs the SAME applyForwardReplacements, so
// neither error is recoverable by a second pass — the fallback merely re-did an
// O(F·N) sweep and surfaced the same error (a silent doubling of work), and on
// the overlap guard a divergence between the two calls (e.g. a concurrent store
// mutation) could return bytes that differ from what was counted, breaking the
// "byte-aligned with substitution by construction" guarantee.
//
// We therefore return the error directly and let the runner own the fail-open
// decision (runner.go: a stats-SINK error is swallowed so a stats-write failure
// never aborts the op; a Transform error aborts the op — the correct outcome for
// an unrecoverable invariant violation). On success the returned bytes are
// exactly AnonymizeCounted's, so counting stays byte-aligned with substitution.
// The binary + oversize gates inside AnonymizeCounted match Anonymize, so a
// skipped blob returns unchanged and contributes zero.
func (c *CountingEngine) Anonymize(data []byte) ([]byte, error) {
	out, counts, err := c.eng.AnonymizeCounted(data)
	if err != nil {
		// Do NOT re-run the sweep: it is deterministic, so a second pass would
		// re-fire the same overlap guard / re-issue the same failing
		// store.List(). The overlap-guard error in particular is an
		// unrecoverable invariant violation that MUST surface (not be masked)
		// so the git op aborts at the runner. No stats are recorded for this
		// call (the accumulators are untouched on the error path).
		return nil, err
	}
	for cat, n := range counts {
		if p, ok := c.counts[cat]; ok {
			atomic.AddInt64(p, int64(n))
		}
	}
	return out, nil
}

// Snapshot returns the accumulated (total, per-category) counts since the last
// Reset. The per-category map carries every counted category (zero-valued ones
// included) so the persisted mapping_stats.counts has a stable shape. Safe to
// call concurrently with Anonymize.
func (c *CountingEngine) Snapshot() (total int64, counts map[string]int64) {
	out := make(map[string]int64, len(c.counts))
	for cat, p := range c.counts {
		v := atomic.LoadInt64(p)
		out[string(cat)] = v
		total += v
	}
	return total, out
}

// Reset zeroes every per-category accumulator. Called by the Runner after the
// once-per-op sink write so the next git operation starts from zero. Safe under
// -race.
func (c *CountingEngine) Reset() {
	for _, p := range c.counts {
		atomic.StoreInt64(p, 0)
	}
}
