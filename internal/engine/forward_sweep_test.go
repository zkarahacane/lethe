// forward_sweep_test.go proves Anonymize is a PURE store-driven forward sweep
// (Phase 26, APPLY-01). After "the vanne", Anonymize substitutes every frozen
// original→fake row over the blob — including values no regex detector would
// match (a bare PascalCase dotted namespace) — and leaves un-frozen values in
// clear (the locked accepted consequence: nothing is anonymized until frozen).
//
// These are black-box tests (package engine_test, per CLAUDE.md): they build an
// engine over a real bbolt store, pre-Put a frozen table via the Store interface,
// and assert what Anonymize emits.
//
// Fixtures use ONLY synthetic placeholders (Orgcorp / orgcorp / zorg) — never a
// real client token. The diagnostic that motivated this (RUNTIME-INSPECT-
// DIAGNOSIS.md) references a real token and stays gitignored; nothing here does.
package engine_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// newFrozenEngine builds an engine over a fresh bbolt store and pre-Puts the
// given original→fake rows (the "frozen table"). It returns the engine and the
// store so a test can also inspect the store directly (e.g. count entries).
func newFrozenEngine(tb helperTB, rows map[string]string) (*engine.Engine, *mapping.BoltStore) {
	store, err := mapping.Open(tempDir(tb) + "/forward-sweep-test.db")
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })
	for original, fake := range rows {
		require.NoError(tb, store.Put(original, fake, engine.CategoryTerm))
	}
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(tb, err)
	return eng, store
}

// TestForwardSweep_FrozenNoRegexMatchSubstituted is the heart of FRONT 1: a
// frozen original that NO runtime regex detector matches (a bare PascalCase
// dotted namespace) is fully substituted by Anonymize. Under the old detection-
// driven Anonymize this leaked — the store was consulted only inside
// getOrGenerate, once per DETECTED span, and nothing detected a PascalCase
// namespace.
func TestForwardSweep_FrozenNoRegexMatchSubstituted(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"Orgcorp.Billing": "atlas.ridge",
	})

	in := []byte("namespace Orgcorp.Billing.Service;\nusing Orgcorp.Billing.Models;\n")
	out, err := eng.Anonymize(in)
	require.NoError(t, err)

	assert.NotContains(t, string(out), "Orgcorp.Billing",
		"a frozen no-regex-match original must be fully substituted at every occurrence")
	assert.Equal(t, 2, strings.Count(string(out), "atlas.ridge"),
		"the fake must appear at every site the original appeared")
}

// TestForwardSweep_FrozenAtEveryOccurrence proves zero occurrences of a frozen
// original remain regardless of how many times it appears.
func TestForwardSweep_FrozenAtEveryOccurrence(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"Orgcorp": "Skyhaven",
	})

	in := []byte("Orgcorp here, Orgcorp there, and Orgcorp everywhere — Orgcorp.\n")
	out, err := eng.Anonymize(in)
	require.NoError(t, err)

	assert.Equal(t, 0, strings.Count(string(out), "Orgcorp"),
		"no occurrence of a frozen original may remain")
	assert.Equal(t, 4, strings.Count(string(out), "Skyhaven"),
		"each occurrence is replaced by the fake")
}

// TestForwardSweep_UnfrozenPassesThrough is the locked accepted consequence:
// a value ABSENT from the store passes through unchanged. The clone no longer
// auto-anonymizes undetected (or detected-but-unfrozen) values.
func TestForwardSweep_UnfrozenPassesThrough(t *testing.T) {
	// A value that the OLD regex detectors WOULD have flagged (an internal FQDN
	// + a private IP) but that is NOT in the frozen table must now pass through.
	eng, _ := newFrozenEngine(t, map[string]string{
		"Orgcorp": "Skyhaven", // frozen, unrelated to the input below
	})

	in := []byte("connect app.prod.company.internal at 10.42.3.15\n")
	out, err := eng.Anonymize(in)
	require.NoError(t, err)

	assert.Equal(t, in, out,
		"an un-frozen value passes through Anonymize byte-identical (nothing anonymized until frozen)")
}

// TestForwardSweep_EmptyStoreVerbatim proves a freshly-registered repo (empty
// table) clones the input verbatim.
func TestForwardSweep_EmptyStoreVerbatim(t *testing.T) {
	eng, _ := newFrozenEngine(t, nil)

	in := []byte("connect app.prod.company.internal at 10.42.3.15\nOrgcorp.Billing\n")
	out, err := eng.Anonymize(in)
	require.NoError(t, err)

	assert.Equal(t, in, out, "an empty store clones the input verbatim")
}

// TestForwardSweep_BinaryPassthrough proves the binary gate (ENG-05) still fires
// FIRST: NUL-containing content passes through unchanged even when it contains a
// frozen original.
func TestForwardSweep_BinaryPassthrough(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"Orgcorp": "Skyhaven",
	})

	bin := []byte("Orgcorp\x00more Orgcorp")
	out, err := eng.Anonymize(bin)
	require.NoError(t, err)

	assert.Equal(t, bin, out, "binary content (NUL byte) passes through unchanged (ENG-05)")
}

// TestForwardSweep_OversizePassthrough proves the size guard (D-01) still fires:
// content larger than MaxInputSize passes through unchanged even when it contains
// a frozen original.
func TestForwardSweep_OversizePassthrough(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"Orgcorp": "Skyhaven",
	})
	eng.MaxInputSize = 8 // tiny limit so a small input is "oversize"

	in := []byte("Orgcorp Orgcorp Orgcorp Orgcorp")
	require.Greater(t, len(in), eng.MaxInputSize)
	out, err := eng.Anonymize(in)
	require.NoError(t, err)

	assert.Equal(t, in, out, "oversize content passes through unchanged (D-01)")
}

// TestForwardSweep_LongestMatchFirst proves overlap arbitration: when two frozen
// originals overlap at a site, the longer original wins (no partial-token
// corruption), mirroring the reverse sweep.
func TestForwardSweep_LongestMatchFirst(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"Orgcorp":         "Skyhaven",    // shorter
		"Orgcorp.Billing": "atlas.ridge", // longer — must win at the overlap
	})

	in := []byte("Orgcorp.Billing and a bare Orgcorp\n")
	out, err := eng.Anonymize(in)
	require.NoError(t, err)

	// The longer original is substituted as a whole; the bare Orgcorp elsewhere
	// is also substituted. Crucially "Orgcorp.Billing" must NOT become
	// "Skyhaven.Billing" (partial-token corruption).
	assert.Contains(t, string(out), "atlas.ridge", "the longer overlapping original wins")
	assert.NotContains(t, string(out), "Skyhaven.Billing",
		"the longer match must not be corrupted by the shorter one")
	assert.Contains(t, string(out), "Skyhaven", "the standalone shorter original is still substituted")
	assert.NotContains(t, string(out), "Orgcorp", "no original survives")
}

// TestForwardSweep_EqualLengthOverlapArbitrationSymmetric is the CR-01
// regression: two DISTINCT, EQUAL-LENGTH frozen originals whose occurrences
// OVERLAP at the same span in the input must be arbitrated deterministically by
// the *original* (ascending) — the EXACT tiebreak the reverse pass uses — NOT
// by the fake. Before the fix the forward sort tiebroke on `fake` while the
// reverse sort tiebroke on `original`, so the two passes were not true symmetric
// images and a pathological equal-length table could splice different bytes than
// it could restore, breaking round-trip identity.
//
// Construction: "Orgcorp" (7) and "rgcorpZ" (7) both occur in "xOrgcorpZy".
// "Orgcorp" matches at [1,8); "rgcorpZ" matches at [2,9). They overlap. Equal
// length, distinct originals — exactly the contested case. The greedy arbiter
// must pick the same winner every run, and (by start-asc within equal length)
// "Orgcorp" at [1,8) wins; the loser "rgcorpZ" is dropped because its span
// intersects the accepted one.
func TestForwardSweep_EqualLengthOverlapArbitrationSymmetric(t *testing.T) {
	// Two distinct, equal-length originals (7 bytes each) with overlapping
	// occurrences. Fakes are also equal length so the splice cannot be told
	// apart by length alone — only the original tiebreak decides.
	rows := map[string]string{
		"Orgcorp": "Skyhavn", // wins the contested span (start-asc within equal len)
		"rgcorpZ": "Maplelf", // loser — its hit overlaps the accepted span
	}

	in := []byte("xOrgcorpZy and a lone Orgcorp\n")

	// Determinism: a fresh engine on the same table must produce identical bytes
	// across independent runs (no dependence on bbolt iteration order or on the
	// removed fake-based tiebreak).
	var first string
	for i := 0; i < 8; i++ {
		eng, _ := newFrozenEngine(t, rows)
		out, err := eng.Anonymize(in)
		require.NoError(t, err)
		if i == 0 {
			first = string(out)
			continue
		}
		assert.Equal(t, first, string(out),
			"equal-length overlap arbitration must be deterministic across runs")
	}

	// The contested span resolves to the start-earliest, original-ascending
	// winner ("Orgcorp" → "Skyhavn"), consistent with the reverse pass tiebreak.
	assert.Contains(t, first, "Skyhavn",
		"the start-earliest equal-length original wins the contested span")
	assert.NotContains(t, first, "Orgcorp",
		"no occurrence of the winning original survives")
	// Both the contested and the lone standalone occurrence are substituted.
	assert.Equal(t, 2, strings.Count(first, "Skyhavn"),
		"both the contested and the standalone occurrence of the winner are substituted")
}

// TestForwardSweep_EqualLengthRoundTripSymmetric is the strongest CR-01 proof:
// a pathological table of distinct, equal-length originals (and equal-length
// fakes) over an input that exercises the overlap must round-trip
// byte-for-byte. This can only hold if the forward arbiter and the reverse
// arbiter are true symmetric images — i.e. they tiebreak on the same property
// (original), which is precisely what the fix establishes.
func TestForwardSweep_EqualLengthRoundTripSymmetric(t *testing.T) {
	rows := map[string]string{
		"Orgcorp": "Skyhavn",
		"rgcorpZ": "Maplelf",
		// A third, independent equal-length pair that does NOT overlap, to prove
		// the un-contested rows still apply alongside the contested ones.
		"Zorgish": "Cloudly",
	}
	eng, _ := newFrozenEngine(t, rows)

	in := []byte("xOrgcorpZy, a lone Orgcorp, and Zorgish over here\n")
	anon, err := eng.Anonymize(in)
	require.NoError(t, err)
	require.NotEqual(t, string(in), string(anon),
		"the frozen table must change the output (originals present)")

	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, string(in), string(restored),
		"Deanonymize(Anonymize(X)) must equal X byte-for-byte on a pathological "+
			"equal-length overlapping table (forward/reverse arbiters are symmetric)")
}
