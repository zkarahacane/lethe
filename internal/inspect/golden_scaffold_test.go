package inspect

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDTO_LeakGuard is the core-thesis regression test. It verifies that
// Entity.RealRoot is NEVER included in serialized JSON output, regardless of
// how many times the json.Marshal path is exercised or refactored.
//
// The sentinel value "SECRET_REAL_ROOT" must be absent from the marshaled bytes.
// If it ever appears, the json:"-" tag has been removed from Entity.RealRoot —
// a catastrophic leak that would send real infrastructure identifiers to
// any consumer of the proposal JSON (including the LLM, violating the core
// thesis: "the mapping must NEVER touch the machine that talks to the LLM").
func TestDTO_LeakGuard(t *testing.T) {
	const sentinel = "SECRET_REAL_ROOT"

	p := Proposal{
		Version: ProposalVersion,
		Repo:    "test-repo",
		Entities: []Entity{
			{
				ID:         "entity-001",
				RealRoot:   sentinel, // this must NEVER appear in the JSON output
				FakeRoot:   "river",
				Confidence: ConfidenceHigh,
				Why:        "high frequency, wide file-spread",
				Checked:    true,
				Candidates: []Candidate{
					{
						Value:      "payment-service-prod",
						Category:   "namespace",
						Frequency:  42,
						FileSpread: 7,
						Suggestion: Suggestion{
							Fake:       "river-service-prod",
							Confidence: ConfidenceHigh,
							Why:        "high frequency across 7 files",
						},
					},
				},
			},
		},
	}

	jsonBytes, err := json.Marshal(p)
	require.NoError(t, err, "json.Marshal of Proposal must not error")

	// PRIMARY ASSERTION: the sentinel real root must not appear in the output.
	require.NotContains(t, string(jsonBytes), sentinel,
		"LEAK GUARD FAILED: Entity.RealRoot appeared in json.Marshal output. "+
			"The json:\"-\" tag on Entity.RealRoot has been removed or bypassed. "+
			"This is a security violation — real infrastructure values must never "+
			"be serialized into the proposal JSON.")

	// SECONDARY CHECK: verify the fake root IS present (marshal is working).
	require.Contains(t, string(jsonBytes), "river",
		"FakeRoot should be present in serialized JSON")

	// TERTIARY CHECK: version envelope is present.
	require.Contains(t, string(jsonBytes), ProposalVersion,
		"ProposalVersion should be present in serialized JSON")
}
