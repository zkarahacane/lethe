// Package inspect — aggregate.go
//
// aggregate deduplicates a flat slice of occurrences by value, computing
// per-value frequency (total occurrence count) and file-spread (distinct file
// count). It returns a deterministically sorted []Candidate.
//
// Design decisions:
//
//   - Keyed by value only: a single value may appear with the same category
//     across files. The key is the Value string; Category is taken from the
//     first occurrence for that value.
//
//   - Deterministic emit (Pitfall 3): map iteration order in Go is
//     intentionally randomised. The output is sorted by (Category, Value)
//     before returning, matching the mapping.go multi-key comparator idiom.
//     Tests run with -count=5 to catch any residual nondeterminism.
//
//   - Suggestion zero-valued: the Suggestion field is not populated here.
//     It is filled by the downstream name/score plans.
//
//   - Pure function, no I/O: aggregate has no side effects and does not
//     call any external process.
package inspect

import (
	"sort"

	"github.com/zkarahacane/lethe/internal/engine"
)

// agg is the internal accumulator used while building the dedup map.
type agg struct {
	value    string
	category engine.Category
	freq     int
	files    map[string]struct{}
}

// aggregate deduplicates occs by value, accumulates frequency and file-spread,
// then returns a []Candidate sorted by (Category, Value) ascending.
//
// CRITICAL (Pitfall 3): map iteration is unordered — sort BEFORE returning
// or downstream golden fixtures flake.
func aggregate(occs []occurrence) []Candidate {
	if len(occs) == 0 {
		return nil
	}

	// Dedup into a map keyed by value.
	m := make(map[string]*agg, len(occs))
	for _, o := range occs {
		a, ok := m[o.Value]
		if !ok {
			a = &agg{
				value:    o.Value,
				category: o.Category,
				files:    make(map[string]struct{}),
			}
			m[o.Value] = a
		}
		a.freq++
		a.files[o.File] = struct{}{}
	}

	// Collect into a slice for sorting.
	out := make([]Candidate, 0, len(m))
	for _, a := range m {
		out = append(out, Candidate{
			Value:      a.value,
			Category:   a.category,
			Frequency:  a.freq,
			FileSpread: len(a.files),
			Suggestion: Suggestion{}, // zero-valued; filled downstream
		})
	}

	// Sort by (Category, Value) — mirroring the mapping.go multi-key comparator
	// (mapping.go:36-41 pattern). Primary key is Category (lexicographic on the
	// string alias), secondary key is Value. This is the sort.Slice idiom for
	// stable golden-fixture emit.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return string(out[i].Category) < string(out[j].Category)
		}
		return out[i].Value < out[j].Value
	})

	return out
}
