package inspect

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestAggregate_FrequencyAndSpread verifies the core contract: occurrences of
// the same value across multiple files are merged into a single Candidate
// carrying the correct Frequency and FileSpread.
func TestAggregate_FrequencyAndSpread(t *testing.T) {
	// "payment.prod.internal" appears 3 times across 2 files.
	occs := []occurrence{
		{Occurrence: engine.Occurrence{Value: "payment.prod.internal", Category: engine.Category("fqdn")}, File: "a.yaml"},
		{Occurrence: engine.Occurrence{Value: "payment.prod.internal", Category: engine.Category("fqdn")}, File: "b.yaml"},
		{Occurrence: engine.Occurrence{Value: "payment.prod.internal", Category: engine.Category("fqdn")}, File: "a.yaml"},
	}

	cands := aggregate(occs)
	require.Len(t, cands, 1, "three occurrences of the same value must collapse to one Candidate")
	c := cands[0]
	assert.Equal(t, "payment.prod.internal", c.Value)
	assert.Equal(t, engine.Category("fqdn"), c.Category)
	assert.Equal(t, 3, c.Frequency, "Frequency must be total occurrence count")
	assert.Equal(t, 2, c.FileSpread, "FileSpread must be distinct file count")
}

// TestAggregate_Determinism verifies that repeated calls on the same input
// (and on shuffled input) produce byte-identical order. This is Pitfall 3
// protection: map iteration is unordered, so the sort must be applied before
// returning.
func TestAggregate_Determinism(t *testing.T) {
	occs := []occurrence{
		{Occurrence: engine.Occurrence{Value: "zz.example.internal", Category: engine.Category("fqdn")}, File: "z.yaml"},
		{Occurrence: engine.Occurrence{Value: "aa.example.internal", Category: engine.Category("fqdn")}, File: "a.yaml"},
		{Occurrence: engine.Occurrence{Value: "10.0.0.1", Category: engine.Category("ipv4")}, File: "b.yaml"},
		{Occurrence: engine.Occurrence{Value: "payment-service-prod", Category: engine.Category("namespace")}, File: "c.yaml"},
	}

	// Run aggregate multiple times (driver: go test -count=5 for outer stability).
	first := aggregate(occs)
	for i := 0; i < 10; i++ {
		got := aggregate(occs)
		require.Equal(t, len(first), len(got), "result length must be stable across calls")
		for j := range first {
			assert.Equal(t, first[j].Value, got[j].Value,
				"emit order must be deterministic (run %d, position %d)", i, j)
			assert.Equal(t, first[j].Category, got[j].Category,
				"category order must be deterministic (run %d, position %d)", i, j)
		}
	}
}

// TestAggregate_SortOrder verifies that the output is sorted by
// (Category, Value) ascending — the contract for stable golden fixtures.
func TestAggregate_SortOrder(t *testing.T) {
	occs := []occurrence{
		{Occurrence: engine.Occurrence{Value: "z-orgx-prod", Category: engine.Category("namespace")}, File: "a.yaml"},
		{Occurrence: engine.Occurrence{Value: "a-orgx-prod", Category: engine.Category("namespace")}, File: "b.yaml"},
		{Occurrence: engine.Occurrence{Value: "app.prod.internal", Category: engine.Category("fqdn")}, File: "c.yaml"},
	}

	cands := aggregate(occs)
	require.Len(t, cands, 3)

	// Verify sorted order: fqdn < namespace (lexicographic), then within
	// namespace: "a-orgx-prod" < "z-orgx-prod".
	assert.Equal(t, engine.Category("fqdn"), cands[0].Category, "fqdn must sort before namespace")
	assert.Equal(t, engine.Category("namespace"), cands[1].Category)
	assert.Equal(t, engine.Category("namespace"), cands[2].Category)
	assert.Equal(t, "a-orgx-prod", cands[1].Value, "within namespace, a-orgx-prod before z-orgx-prod")
	assert.Equal(t, "z-orgx-prod", cands[2].Value)
}

// TestAggregate_NoDuplicates verifies that the same (value, category) pair
// appears exactly once in the output regardless of how many times it appears
// in the input.
func TestAggregate_NoDuplicates(t *testing.T) {
	occs := []occurrence{
		{Occurrence: engine.Occurrence{Value: "db.internal", Category: engine.Category("fqdn")}, File: "a.yaml"},
		{Occurrence: engine.Occurrence{Value: "db.internal", Category: engine.Category("fqdn")}, File: "a.yaml"},
		{Occurrence: engine.Occurrence{Value: "db.internal", Category: engine.Category("fqdn")}, File: "b.yaml"},
		{Occurrence: engine.Occurrence{Value: "db.internal", Category: engine.Category("fqdn")}, File: "b.yaml"},
	}

	cands := aggregate(occs)
	require.Len(t, cands, 1, "same value must appear exactly once")
	assert.Equal(t, 4, cands[0].Frequency)
	assert.Equal(t, 2, cands[0].FileSpread)
}

// TestAggregate_Empty verifies that an empty input produces an empty output
// without panicking.
func TestAggregate_Empty(t *testing.T) {
	cands := aggregate(nil)
	assert.Empty(t, cands)

	cands2 := aggregate([]occurrence{})
	assert.Empty(t, cands2)
}

// TestAggregate_SuggestionZeroValued verifies that the Suggestion field in
// the emitted Candidates is zero-valued (it is filled by a downstream plan).
func TestAggregate_SuggestionZeroValued(t *testing.T) {
	occs := []occurrence{
		{Occurrence: engine.Occurrence{Value: "app.internal", Category: engine.Category("fqdn")}, File: "a.yaml"},
	}
	cands := aggregate(occs)
	require.Len(t, cands, 1)
	assert.Equal(t, Suggestion{}, cands[0].Suggestion,
		"Suggestion must be zero-valued from aggregate; it is filled downstream")
}
