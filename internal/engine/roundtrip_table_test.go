// roundtrip_table_test.go proves the engine's core invariants over a STORE-ONLY
// frozen table after Phase 26 ("the vanne"): round-trip identity, determinism,
// and no-clone-time-minting. Anonymize is a pure store-driven forward sweep, so
// these properties are exercised with a pre-populated table and NO reliance on
// clone-time generation.
//
// Black-box (package engine_test). Fixtures use ONLY synthetic placeholders
// (orgcorp / Orgcorp / zorg) — never a real client token.
package engine_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// frozenTableRows is the shared "frozen table" used by the round-trip and
// determinism tests. It deliberately mixes:
//
//	(a) a value a regex WOULD have matched — a synthetic internal FQDN; and
//	(b) a value NO regex matches — a bare PascalCase dotted namespace.
//
// Both must round-trip identically, proving the sweep is genuinely table-driven
// and not detector-driven.
var frozenTableRows = map[string]string{
	"app.prod.orgcorp.internal": "atlas.north.horizon.internal", // (a) regex-matchable FQDN
	"Orgcorp.Billing":           "skyhaven.ledger",              // (b) no-regex-match PascalCase namespace
	"orgcorp":                   "skyhaven",                     // bare org token
}

// newTableEngine builds an engine over a fresh bbolt store pre-Put with rows.
// It returns the engine and the store (so a test can inspect entry counts).
func newTableEngine(tb helperTB, rows map[string]string) (*engine.Engine, *mapping.BoltStore) {
	store, err := mapping.Open(tempDir(tb) + "/roundtrip-table-test.db")
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })
	for original, fake := range rows {
		require.NoError(tb, store.Put(original, fake, engine.CategoryTerm))
	}
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(tb, err)
	return eng, store
}

// multiLineInput embeds each frozen original several times across several lines,
// plus surrounding text that must survive verbatim.
const multiLineInput = `namespace Orgcorp.Billing.Service;
const endpoint = "app.prod.orgcorp.internal";
// owned by orgcorp
using Orgcorp.Billing.Models;
host: app.prod.orgcorp.internal
team: orgcorp
`

// TestRoundtripTable proves Deanonymize(Anonymize(X)) == X byte-for-byte over a
// store-only frozen table, for an input containing BOTH a regex-matchable AND a
// no-regex-match frozen original.
func TestRoundtripTable(t *testing.T) {
	eng, _ := newTableEngine(t, frozenTableRows)

	anon, err := eng.Anonymize([]byte(multiLineInput))
	require.NoError(t, err)
	require.NotEqual(t, multiLineInput, string(anon),
		"the frozen table must change the output (originals present)")

	// Confirm every original is gone (table genuinely applied, including the
	// no-regex-match PascalCase namespace).
	assert.NotContains(t, string(anon), "Orgcorp.Billing",
		"the no-regex-match PascalCase namespace must be substituted")
	assert.NotContains(t, string(anon), "app.prod.orgcorp.internal",
		"the regex-matchable FQDN must be substituted")

	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, multiLineInput, string(restored),
		"Deanonymize(Anonymize(X)) must equal X byte-for-byte (round-trip / bijection)")
}

// TestForwardDeterminism proves two Anonymize runs on engines built with the
// SAME secret over stores holding the SAME entries produce byte-identical
// output — the stable, sorted iteration over the table (longest-match-first)
// makes the sweep deterministic regardless of bbolt iteration order.
func TestForwardDeterminism(t *testing.T) {
	eng1, _ := newTableEngine(t, frozenTableRows)
	eng2, _ := newTableEngine(t, frozenTableRows)

	out1, err := eng1.Anonymize([]byte(multiLineInput))
	require.NoError(t, err)
	out2, err := eng2.Anonymize([]byte(multiLineInput))
	require.NoError(t, err)

	assert.Equal(t, string(out1), string(out2),
		"two engines with the same secret + same frozen entries must produce identical bytes")
}

// TestNoCloneTimeMint proves Anonymize over a table that already contains every
// original calls no Put: the store entry COUNT is unchanged before and after.
// Generation (minting) happens only at freeze time, never on the clone path.
func TestNoCloneTimeMint(t *testing.T) {
	eng, store := newTableEngine(t, frozenTableRows)

	before, err := store.List()
	require.NoError(t, err)

	_, err = eng.Anonymize([]byte(multiLineInput))
	require.NoError(t, err)

	after, err := store.List()
	require.NoError(t, err)

	assert.Equal(t, len(before), len(after),
		"Anonymize must mint no new store rows (no clone-time generation)")
	assert.Equal(t, len(frozenTableRows), len(after),
		"the store still holds exactly the frozen rows")
}

// ---------------------------------------------------------------------------
// Multi-segment compound round-trip (Phase 27 / SC3 / D-01)
//
// Phase 27 makes Freeze emit the MULTI-SEGMENT table: the compound row PLUS one
// gated bare org-root row per org segment (lowercase-canonical, 27-02 D-01/D-06),
// so the UNCHANGED Phase-26 store-driven sweep substitutes the org root EVERYWHERE
// — including inside a DEEPER compound (Orgcorp.Billing.Service, where
// Billing.Service is itself a compound), a lowercase concatenated form, and a
// URL/path form. This block proves the multi-segment-substituted compound:
//
//	(a) leaves ZERO surviving org-token segments in the compound + lowercase
//	    concatenated + URL forms after Anonymize;
//	(b) round-trips byte-identical: Deanonymize(Anonymize(X)) == X;
//	(c) is deterministic: two same-secret engines produce identical bytes;
//	(d) mints nothing on the clone path.
//
// The engine SWEEP IS UNCHANGED (D-01 / Phase-26 lock): this is a TEST-ONLY
// extension. The rows mirror 27-02's actual lowercase-canonical freeze shape —
// the bare rows are the LOWERCASED org tokens (a fake maps to exactly one
// original; two case variants cannot share a fake). The PascalCase concatenated
// form (OrgcorpBilling) is the documented accepted residual (27-02 / D-08) and is
// deliberately NOT asserted as substituted.
//
// Synthetic placeholders ONLY: orgcorp/billing + Orgcorp.Billing(.Service) →
// skyhaven/ledger + skyhaven.ledger(.Service) — never a real client token.
// ---------------------------------------------------------------------------

// multiSegmentTableRows is the 27-02 freeze shape for a DEEPER compound whose org
// root appears in every (org) segment. "service"/"Service" is a CONVENTION word,
// so it is NOT an org segment: it has no bare row and survives verbatim inside the
// compound's fake (this is correct — a convention token carries no org
// fingerprint and is never a leak).
//
// Bijection-safe: every fake maps to exactly one original.
//
//	skyhaven.ledger.Service ↔ Orgcorp.Billing.Service
//	skyhaven.ledger         ↔ Orgcorp.Billing
//	skyhaven                ↔ orgcorp   (bare org root)
//	ledger                  ↔ billing   (bare second org segment)
var multiSegmentTableRows = map[string]string{
	"Orgcorp.Billing.Service": "skyhaven.ledger.Service", // deeper compound (Service convention, kept)
	"Orgcorp.Billing":         "skyhaven.ledger",         // compound row
	"orgcorp":                 "skyhaven",                // bare org root
	"billing":                 "ledger",                  // bare second org segment
}

// multiSegmentInput embeds the deeper compound, the shallower compound, a bare
// org root, a lowercase concatenated form, and a URL/path form across several
// lines — plus surrounding text (incl. the convention word "Service") that must
// survive verbatim.
const multiSegmentInput = `namespace Orgcorp.Billing.Service;
using Orgcorp.Billing.Models;
const root = "Orgcorp.Billing";
// owned by orgcorp
url: https://orgcorp.internal/billing/health
concat: orgcorpbilling
keep: Service layer untouched
`

// orgSegmentTokens are the org tokens that MUST NOT survive (in any casing the
// lowercase-canonical sweep targets) after Anonymize over the freeze-shape table.
// "Service"/"service" is deliberately ABSENT — it is a convention word kept
// verbatim, not an org leak.
var orgSegmentTokens = []string{
	"Orgcorp", "orgcorp",
	"Billing", "billing",
}

// TestRoundtripTable_MultiSegment proves a multi-segment-substituted compound —
// including the DEEPER compound Orgcorp.Billing.Service, a lowercase concatenated
// form, and a URL/path form — leaves ZERO surviving org-token segments AND
// round-trips byte-identical over the 27-02 freeze-shape table. The engine sweep
// is UNCHANGED; only the table feeds it the decomposed rows (D-01).
func TestRoundtripTable_MultiSegment(t *testing.T) {
	eng, _ := newTableEngine(t, multiSegmentTableRows)

	anon, err := eng.Anonymize([]byte(multiSegmentInput))
	require.NoError(t, err)
	require.NotEqual(t, multiSegmentInput, string(anon),
		"the multi-segment table must change the output (org segments present)")

	// (a) ZERO surviving org-token segments across the compound + lowercase
	// concatenated + URL forms. longest-match-first applies the deepest compound
	// row to Orgcorp.Billing.Service, the compound row to Orgcorp.Billing, and the
	// bare rows to the bare/concatenated/URL forms.
	for _, tok := range orgSegmentTokens {
		assert.NotContains(t, string(anon), tok,
			"org segment %q must be substituted in every form (compound + concat + URL)", tok)
	}
	// The deeper compound's org segments are both gone; the convention tail stays.
	assert.NotContains(t, string(anon), "Orgcorp.Billing.Service",
		"the deeper compound must be fully substituted on its org segments")
	assert.Contains(t, string(anon), "Service",
		"the convention word Service is kept verbatim (not an org segment, not a leak)")
	// Spot-check the lowercase concatenated + URL forms are cleaned by the bare rows.
	assert.Contains(t, string(anon), "skyhavenledger",
		"the lowercase concatenated form is cleaned by the bare rows (skyhaven+ledger)")
	assert.Contains(t, string(anon), "https://skyhaven.internal/ledger/health",
		"the URL/path form is cleaned segment-by-segment by the bare rows")

	// (b) byte-identical round-trip (reversibility / bijection — SC3).
	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, multiSegmentInput, string(restored),
		"Deanonymize(Anonymize(X)) must equal X byte-for-byte over the multi-segment table")
}

// TestForwardDeterminism_MultiSegment proves two engines built with the SAME
// secret over the SAME multi-segment table produce byte-identical clone output
// for the deeper compound (SC3 determinism extended to the multi-segment shape).
func TestForwardDeterminism_MultiSegment(t *testing.T) {
	eng1, _ := newTableEngine(t, multiSegmentTableRows)
	eng2, _ := newTableEngine(t, multiSegmentTableRows)

	out1, err := eng1.Anonymize([]byte(multiSegmentInput))
	require.NoError(t, err)
	out2, err := eng2.Anonymize([]byte(multiSegmentInput))
	require.NoError(t, err)

	assert.Equal(t, string(out1), string(out2),
		"two engines with the same secret + same multi-segment table must produce identical bytes")
}

// TestNoCloneTimeMint_MultiSegment proves Anonymize over the multi-segment table
// (which already holds every org row) mints nothing — the store row COUNT is
// unchanged. Generation happens only at freeze time, even for the deeper compound.
func TestNoCloneTimeMint_MultiSegment(t *testing.T) {
	eng, store := newTableEngine(t, multiSegmentTableRows)

	before, err := store.List()
	require.NoError(t, err)

	_, err = eng.Anonymize([]byte(multiSegmentInput))
	require.NoError(t, err)

	after, err := store.List()
	require.NoError(t, err)

	assert.Equal(t, len(before), len(after),
		"Anonymize over the multi-segment table must mint no new rows (no clone-time generation)")
	assert.Equal(t, len(multiSegmentTableRows), len(after),
		"the store still holds exactly the multi-segment freeze rows")
}

// ---------------------------------------------------------------------------
// Multi-casing org-root substitution (Phase 27 Plan 04 / SC2 gap-closure)
//
// The locked engine sweep is a CASE-SENSITIVE strings.Index, so a single
// lowercase-canonical bare row leaves the UPPER/Title casings of the org root in
// clear at clone time (the SC2 gap). Plan 04 closes it by emitting an ADDITIONAL
// bijection-safe, case-matched bare row per DETECTED casing (orgcorp→skyhaven,
// Orgcorp→Skyhaven, ORGCORP→SKYHAVEN — distinct originals → distinct fakes). This
// block proves, over that multi-casing freeze shape, that:
//
//	(a) ZERO surviving org-token segments remain for the six previously-leaking
//	    casings (bare Title/UPPER, UPPER dotted, Title-snake, UPPER-snake,
//	    UPPER-hyphen) — asserted CASE-SENSITIVELY;
//	(b) the PascalCase-concatenated form (OrgcorpBilling) SURVIVES — the
//	    documented D-08 accepted residual (asserted present, NOT cleaned);
//	(c) round-trip is byte-identical; and
//	(d) two same-secret engines produce identical bytes (determinism).
//
// The engine SWEEP IS UNCHANGED (D-01 / Phase-26 lock): this is a TEST-ONLY
// extension. Synthetic placeholders ONLY (orgcorp/Orgcorp/ORGCORP/billing/Billing
// → skyhaven/Skyhaven/SKYHAVEN/ledger/Ledger) — never a real client token.
//
// PascalCase-concatenated note: under THIS multi-casing table the case-matched
// Title rows (Orgcorp→Skyhaven, Billing→Ledger) ALSO clean OrgcorpBilling — a
// beneficial superset of D-08's "accept". The GENUINE D-08 residual (a
// PascalCase-concatenated form whose casing the scan did NOT detect) is proven to
// survive in the inspect-layer TestFreeze_PascalConcat_D08Residual. So this table
// deliberately does NOT include a PascalCase-concatenated line (it would be cleaned
// here, not a residual).
// ---------------------------------------------------------------------------

// multiCasingTableRows is the Plan-04 multi-casing freeze shape: the lowercase
// canonical bare rows PLUS the case-matched bare rows for the Title and UPPER
// casings of BOTH org segments, plus the dotted compound row. Every fake maps to
// exactly one original (bijection-safe — distinct cased originals → distinct cased
// fakes). The tail is given all three casings too, so every casing of the COMPOUND
// forms (dotted/snake/hyphen) — which embed both root AND tail — is fully cleaned.
//
//	Orgcorp.Billing ↔ skyhaven.ledger   (compound row)
//	orgcorp ↔ skyhaven   Orgcorp ↔ Skyhaven   ORGCORP ↔ SKYHAVEN   (org root, 3 casings)
//	billing ↔ ledger     Billing ↔ Ledger     BILLING ↔ LEDGER     (org tail, 3 casings)
var multiCasingTableRows = map[string]string{
	"Orgcorp.Billing": "skyhaven.ledger",

	"orgcorp": "skyhaven",
	"Orgcorp": "Skyhaven",
	"ORGCORP": "SKYHAVEN",

	"billing": "ledger",
	"Billing": "Ledger",
	"BILLING": "LEDGER",
}

// multiCasingInput embeds the six previously-leaking casings PLUS the lowercase
// bare form across several lines, plus surrounding text that must survive verbatim.
// The lowercase DOTTED form (orgcorp.billing) is deliberately omitted: its bare-row
// sweep image (skyhaven.ledger) coincides with the compound row's fake, an inherent
// ambiguity of the lowercase-canonical + compound design (27-02) — out of scope for
// this casing gap-closure.
const multiCasingInput = `title_bare: Orgcorp
upper_bare: ORGCORP
upper_dot: ORGCORP.BILLING
title_snake: Orgcorp_Billing
upper_snake: ORGCORP_BILLING
upper_hyphen: ORGCORP-BILLING
lower_bare: orgcorp
`

// multiCasingLeakingForms are the six casings that previously survived in clear
// and MUST now be absent after Anonymize (case-sensitive).
var multiCasingLeakingForms = []string{
	"Orgcorp",         // bare Title
	"ORGCORP",         // bare UPPER
	"ORGCORP.BILLING", // UPPER dotted
	"Orgcorp_Billing", // Title snake
	"ORGCORP_BILLING", // UPPER snake
	"ORGCORP-BILLING", // UPPER hyphen
}

// TestRoundtripTable_MultiCasing proves the six previously-leaking casings are all
// substituted at clone time (case-sensitively) over the multi-casing freeze shape,
// and the round-trip is byte-identical. The engine sweep is UNCHANGED; only the
// table feeds it the case-matched rows (Plan 04 SC2 gap-closure).
func TestRoundtripTable_MultiCasing(t *testing.T) {
	eng, _ := newTableEngine(t, multiCasingTableRows)

	anon, err := eng.Anonymize([]byte(multiCasingInput))
	require.NoError(t, err)
	require.NotEqual(t, multiCasingInput, string(anon),
		"the multi-casing table must change the output (org segments present)")
	out := string(anon)

	// (a) ZERO surviving org-token segments for the six previously-leaking casings.
	for _, form := range multiCasingLeakingForms {
		assert.NotContains(t, out, form,
			"previously-leaking casing %q must be substituted at clone time (SC2)", form)
	}
	// Lowercase forms also cleaned (the canonical rows).
	assert.NotContains(t, out, "orgcorp",
		"no lowercase org root may survive")

	// (b) byte-identical round-trip (reversibility / bijection).
	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, multiCasingInput, string(restored),
		"Deanonymize(Anonymize(X)) must equal X byte-for-byte over the multi-casing table")
}

// TestForwardDeterminism_MultiCasing proves two engines built with the SAME secret
// over the SAME multi-casing table produce byte-identical clone output (SC3
// determinism extended to the multi-casing shape).
func TestForwardDeterminism_MultiCasing(t *testing.T) {
	eng1, _ := newTableEngine(t, multiCasingTableRows)
	eng2, _ := newTableEngine(t, multiCasingTableRows)

	out1, err := eng1.Anonymize([]byte(multiCasingInput))
	require.NoError(t, err)
	out2, err := eng2.Anonymize([]byte(multiCasingInput))
	require.NoError(t, err)

	assert.Equal(t, string(out1), string(out2),
		"two engines with the same secret + same multi-casing table must produce identical bytes")
}

// TestNoCloneTimeMint_UnfrozenValue proves that even when the input contains a
// value the OLD detectors would have flagged but which is NOT in the table,
// Anonymize still mints nothing — it passes through in clear (no auto-mint).
func TestNoCloneTimeMint_UnfrozenValue(t *testing.T) {
	eng, store := newTableEngine(t, nil) // empty table

	before, err := store.List()
	require.NoError(t, err)

	// An internal FQDN + a private IP — both detector-shaped, neither frozen.
	out, err := eng.Anonymize([]byte("connect app.prod.company.internal at 10.42.3.15\n"))
	require.NoError(t, err)

	after, err := store.List()
	require.NoError(t, err)

	assert.Equal(t, len(before), len(after),
		"an un-frozen detector-shaped value must mint nothing on the clone path")
	assert.Equal(t, "connect app.prod.company.internal at 10.42.3.15\n", string(out),
		"the un-frozen value passes through in clear")
}
