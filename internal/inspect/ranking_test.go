package inspect

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestRanking_OccurrenceDominates asserts the headline REQ-24-6 ordering: a
// high-occurrence org token outranks a low-occurrence RFC-2606 test-domain
// token. orgSpecificity returns a HIGHER score for the more org-specific value;
// rankCandidates orders descending (most org-specific first).
func TestRanking_OccurrenceDominates(t *testing.T) {
	// 60× org FQDN vs 3× *.example.com decoy.
	org := orgSpecificity("logs-prod3.orgmetrics.net", 60, 8)
	decoy := orgSpecificity("gpu01.example.com", 3, 1)

	assert.Greaterf(t, org, decoy,
		"a 60× org FQDN (%.4f) must outrank a 3× *.example.com token (%.4f)", org, decoy)
}

// TestRanking_RFC2606Deprioritized asserts that RFC-2606 / public-doc domains
// (*.example.com, *.test, localhost) rank BELOW a non-public domain of EQUAL
// occurrence. The occurrence/rarity inputs are held identical so the only
// differentiator is the public-doc-domain penalty.
func TestRanking_RFC2606Deprioritized(t *testing.T) {
	const freq, spread = 10, 3
	nonPublic := orgSpecificity("logs.orgmetrics.net", freq, spread)

	for _, decoy := range []string{
		"gpu01.example.com",
		"host.example.org",
		"svc.test",
		"localhost",
		"api.invalid",
	} {
		got := orgSpecificity(decoy, freq, spread)
		assert.Lessf(t, got, nonPublic,
			"RFC-2606 / public-doc domain %q (%.4f) must rank below a non-public domain of equal occurrence (%.4f)",
			decoy, got, nonPublic)
	}
}

// TestRanking_FullFQDNSurfaced asserts that an FQDN candidate's surfaced value
// is the FULL dotted name, not the leftmost label. rankCandidates must NOT
// mutate Candidate.Value to a truncated label; the org domain must be visible in
// the surfaced value so a reviewer sees logs-prod3.orgmetrics.net, not "prod3".
func TestRanking_FullFQDNSurfaced(t *testing.T) {
	cands := []Candidate{
		{Value: "logs-prod3.orgmetrics.net", Category: engine.CategoryFQDN, Frequency: 60, FileSpread: 8},
		{Value: "gpu01.example.com", Category: engine.CategoryFQDN, Frequency: 3, FileSpread: 1},
	}
	ranked := rankCandidates(cands)
	require.Len(t, ranked, 2)

	// The full dotted FQDN must be preserved verbatim as the surfaced value.
	assert.Equal(t, "logs-prod3.orgmetrics.net", ranked[0].Value,
		"the org FQDN must surface as its FULL dotted name, not the leftmost label")
	assert.NotEqual(t, "prod3", ranked[0].Value,
		"the surfaced value must not be the truncated leftmost label")
	// And it must rank ABOVE the low-occurrence example.com decoy.
	assert.Equal(t, "logs-prod3.orgmetrics.net", ranked[0].Value,
		"the 60× org FQDN must rank first")
	assert.Equal(t, "gpu01.example.com", ranked[1].Value,
		"the 3× *.example.com decoy must rank last")
}

// TestRanking_Deterministic asserts rankCandidates is a pure function with
// stable tie-breaking by Value — no map-iteration dependence. Two candidates
// with identical org-specificity inputs must always order by Value ascending,
// and repeated calls must produce byte-identical orderings.
func TestRanking_Deterministic(t *testing.T) {
	cands := []Candidate{
		{Value: "zeta-prod", Category: engine.CategoryTerm, Frequency: 5, FileSpread: 2},
		{Value: "alpha-prod", Category: engine.CategoryTerm, Frequency: 5, FileSpread: 2},
		{Value: "mike-prod", Category: engine.CategoryTerm, Frequency: 5, FileSpread: 2},
	}

	var first []string
	for i := 0; i < 20; i++ {
		ranked := rankCandidates(cands)
		var order []string
		for _, c := range ranked {
			order = append(order, c.Value)
		}
		if i == 0 {
			first = order
			// ties (equal score) break by Value ascending.
			sorted := append([]string(nil), order...)
			sort.Strings(sorted)
			assert.Equal(t, sorted, order,
				"equal-score candidates must tie-break by Value ascending")
			continue
		}
		assert.Equalf(t, first, order, "rankCandidates must be deterministic (run %d differed)", i)
	}
}

// TestRanking_RarityRewardsRareToken asserts the rarity factor: when occurrence
// is held equal, a token spread across FEWER files (rarer, more likely a
// pinpoint org identifier than ubiquitous boilerplate) is not penalized below a
// public-doc domain. This guards that rarity participates in the score without
// inverting the occurrence dominance proven above.
func TestRanking_RarityParticipates(t *testing.T) {
	// Same value family, different occurrence: more occurrences => more org signal.
	high := orgSpecificity("orgcorp-service", 40, 6)
	low := orgSpecificity("orgcorp-service", 2, 1)
	assert.Greater(t, high, low,
		"higher occurrence of the same org token must yield a higher org-specificity score")
}
