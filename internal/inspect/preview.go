// Package inspect — preview.go derives the freeze-shape Store rows for a single
// detected value so the dry-run preview (internal/api/mapping.go) can seed a
// throwaway store with EXACTLY the rows a freeze would write and run the
// store-driven sweep over them.
//
// Why this exists (Phase 27 / D-02 / API-01):
//
// The clone is a pure table-applier (Phase-26 lock): it substitutes every frozen
// original→fake across the blob, including inside compounds and concatenated
// forms. A faithful preview must therefore be driven by the SAME decomposed rows
// a freeze produces — the compound row PLUS the gated bare org-root rows — not by
// a single Detect span. A Detect-span-driven preview would show one single-span
// fake (Orgcorp.river) while the next clone produces the multi-segment
// substitution (skyhaven.ledger); the operator would approve on false
// information (T-27-08). PreviewRows is the single source of truth shared with
// Freeze's emit shape: both derive the compound row + the eligibleBareRoot-gated
// bare rows from the same per-segment decomposition, so preview == next clone by
// construction.
package inspect

import (
	"fmt"
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// PreviewRows returns the freeze-shape Store rows for a single detected value:
// the compound row (value → compound fake) plus one gated bare org-root row per
// org-classified segment (the EXACT row set Freeze would emit for this value).
// The map is keyed on the original (compound value or lowercased bare segment)
// and valued by the inspect namer's deterministic fake.
//
// The fakes are derived from eng's HMAC-SHA256 seeding contract via the same
// heuristicNamer Freeze/Inspect use, so seeding a throwaway store with these
// rows and running engine.Anonymize reproduces the clone byte-for-byte for the
// frozen-compound surface (D-02).
//
// Rows derivation (mirrors inspect.go Stage 3 + Stage 6b + freeze.go bareRows):
//
//   - Tokenize(value, cat) → Shape, then classify each token's IsConvention via
//     the default heuristic classifier (so org-classification matches the scan).
//   - applyFakeRootProbeDecomposed (probe 0, no cluster root) rewrites EVERY
//     org-classified token, returning the compound fake + the per-segment
//     decomposition. A non-substituted value (no org segment, public-SLD host,
//     IPv4 octets, etc.) yields NO rows — the preview leaves it in clear, exactly
//     as the clone would (no freeze, no substitution).
//   - The compound row is emitted iff a substitution occurred.
//   - Each org segment whose lowercased form passes eligibleBareRoot (the D-06
//     over-match gate) is emitted as ONE lowercase-canonical bare row — identical
//     to freeze.go's bareRows. The 2-3 char acronym residual stays deferred (D-08).
//
// PreviewRows performs NO Store I/O and never mints into eng's store; it is pure
// and deterministic given (eng secret, value, cat). The caller seeds a THROWAWAY
// store with the returned rows.
func PreviewRows(eng *engine.Engine, value string, cat engine.Category) (map[string]string, error) {
	if eng == nil {
		return nil, fmt.Errorf("inspect: preview rows (ref=%s): nil engine", inspectOpaqueRef(value))
	}

	namer := heuristicNamer{eng: eng}
	rows := make(map[string]string)

	// IPv4 is structure-preserving and single-token: route through the engine's
	// private-IP generator so the preview shows the same fake IP the clone mints,
	// with no decomposition (no bare rows for an IP).
	if cat == engine.CategoryIPv4 {
		fake := namer.FakeIPv4(value, 0)
		if fake != "" && fake != value {
			rows[value] = fake
		}
		return rows, nil
	}

	// Stage 3 parity: tokenize + classify so org-classification matches the scan.
	sh := Tokenize(value, cat)
	classifier := NewHeuristicClassifier(nil)
	for j, tok := range sh.Tokens {
		ctx := ClassifyContext{Category: cat}
		sh.Tokens[j].IsConvention = classifier.Keep(tok.Text, ctx)
	}

	// Stage 6b parity: rewrite EVERY org-classified token (probe 0). With no
	// cluster root, realRoot/fakeRoot are empty — each org token gets its own
	// deterministic fake keyed on its lowercased text (the non-root branch),
	// which is exactly the bare-segment fake freeze emits.
	compoundFake, substituted, subs := applyFakeRootProbeDecomposed(sh, "", "", namer, 0)
	if !substituted {
		// No org segment was substitutable — the clone would leave this value in
		// clear, so the preview emits no rows for it (matches the no-freeze path).
		return rows, nil
	}

	// Compound row: the full value → its multi-segment fake (longest-match-first
	// cleans the exact-case dotted compound at clone time).
	rows[value] = compoundFake

	// Gated bare rows: the SAME shape freeze.go bareRows produces — one
	// lowercase-canonical row per org segment that passes the over-match gate.
	for _, sm := range subs {
		if sm.Original == "" || sm.Fake == "" {
			continue
		}
		lower := strings.ToLower(sm.Original)
		if !eligibleBareRoot(lower) {
			continue
		}
		// A same-key/different-fake clash collapses to the last write here; the
		// downstream throwaway store.Put (and, for freeze, the reverse-collision
		// guard) is the bijection authority. In practice the per-segment fake is a
		// pure function of the lowercased token, so the same key carries the same
		// fake.
		rows[lower] = sm.Fake
	}

	return rows, nil
}
