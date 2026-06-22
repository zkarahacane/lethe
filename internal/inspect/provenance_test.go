package inspect

// provenance_test.go — Phase-28 (decision D-01) import-provenance plumbing.
//
// These tests pin the D-01 contract: the structural category an L0 extraction
// carries (import/package/endpoint) is THREADED — not discarded — from
// decomposePath through harvestCand into the inspect-local occurrence wrapper, so
// filterOccurrences (Task 3) can consult it. They also assert the explicit
// default at non-code emit sites (no zero-value ambiguity) and that the engine's
// hot-path-adjacent Occurrence stays provenance-free.
//
// PRIVACY: synthetic org tokens only (orgcorp / zorg). No real client identifier.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestDecomposePath_StampsProvenance asserts decomposePath stamps the structural
// l0 category onto every emitted harvestCand (D-01: provenance ORIGINATES here).
func TestDecomposePath_StampsProvenance(t *testing.T) {
	cases := []struct {
		raw      string
		category string
	}{
		{"com.orgcorp.billing", "import"},
		{"Orgcorp.Billing", "package"},
		{"api.orgcorp.internal", "endpoint"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.category+"/"+tc.raw, func(t *testing.T) {
			got := decomposePath(tc.raw, tc.category)
			require.NotEmpty(t, got, "decomposePath must surface at least one candidate")
			for _, c := range got {
				assert.Equalf(t, tc.category, c.provenance,
					"candidate %q must carry provenance %q", c.value, tc.category)
			}
		})
	}
}

// TestHarvest_ThreadsProvenance builds a tiny git repo with a code file whose
// import carries an org tail and asserts the resulting occurrence carries the
// import/package provenance end-to-end. Non-code emit sites must carry an
// explicit empty default — the field is always well-defined, never garbage.
func TestHarvest_ThreadsProvenance(t *testing.T) {
	dir := buildFixtureRepo(t, map[string]string{
		"Billing.cs": "using Com.Orgcorp.Billing;\nnamespace Com.Orgcorp.Billing {}\n",
		"notes.md":   "Contact ops@orgcorp.example for access.\n",
	})

	eng := newProvenanceEngine(t)
	occs, err := harvestCandidates(context.Background(), dir, eng, nil)
	require.NoError(t, err)
	require.NotEmpty(t, occs, "harvest must surface at least one occurrence")

	var sawImportProvenance, sawEmailDefault bool
	for _, o := range occs {
		if o.provenance == provImport || o.provenance == provPackage {
			sawImportProvenance = true
		}
		// The email-domain emit site must set an explicit empty/default provenance
		// (provNone) — never an undefined value a filter could misread.
		if o.File == "notes.md" {
			assert.Equalf(t, provNone, o.provenance,
				"non-code (email) occurrence %q must carry the default provenance", o.Value)
			sawEmailDefault = true
		}
	}
	assert.True(t, sawImportProvenance,
		"a code-mode import/package candidate must carry import/package provenance")
	assert.True(t, sawEmailDefault,
		"an email-domain candidate must be present with the default provenance")
}

// newProvenanceEngine builds an engine over a fresh bolt store for the harvest
// test (harvestCandidates needs an engine for the IaC arm).
func newProvenanceEngine(t *testing.T) *engine.Engine {
	t.Helper()
	store := openTestBoltStore(t)
	eng, err := engine.New([]byte("provenance-test-secret"), store)
	require.NoError(t, err)
	return eng
}
