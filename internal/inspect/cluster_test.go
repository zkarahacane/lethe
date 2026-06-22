package inspect

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/engine"
)

// TestCluster_PaymentFamily verifies the CONTEXT worked example: payment-service-prod,
// payment.prod.internal, and payment-db-03 all share the identifying token "payment"
// and must cluster into ONE entity with RealRoot "payment".
func TestCluster_PaymentFamily(t *testing.T) {
	cands := []Candidate{
		{Value: "payment-service-prod", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "payment.prod.internal", Category: engine.CategoryFQDN, Frequency: 8, FileSpread: 4},
		{Value: "payment-db-03", Category: engine.CategoryHostname, Frequency: 3, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	require.Len(t, entities, 1, "payment-* candidates must form a single entity")
	assert.Equal(t, "payment", entities[0].RealRoot, "RealRoot must be the highest-IDF identifying token 'payment'")
	assert.Len(t, entities[0].Candidates, 3, "all three candidates must be members")
}

// TestCluster_TwoFamilies verifies that two unrelated entities produce two distinct families.
func TestCluster_TwoFamilies(t *testing.T) {
	cands := []Candidate{
		{Value: "payment-service-prod", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "billing-api-staging", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	require.Len(t, entities, 2, "payment-* and billing-* must form two distinct entities")
	roots := make(map[string]bool)
	for _, e := range entities {
		roots[e.RealRoot] = true
	}
	assert.True(t, roots["payment"], "payment family must be present")
	assert.True(t, roots["billing"], "billing family must be present")
}

// TestCluster_OverMergeGuard verifies that a ubiquitous non-convention token (present in
// all candidates) does NOT force all candidates into one giant family. Each candidate
// should cluster on its OTHER identifying token instead.
func TestCluster_OverMergeGuard(t *testing.T) {
	// "acme" appears in all candidates — its IDF is near 0 (ubiquitous).
	// "payment" and "billing" each appear in a subset and are strong anchors.
	cands := []Candidate{
		{Value: "acme-payment-prod", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "acme-payment-internal", Category: engine.CategoryFQDN, Frequency: 3, FileSpread: 2},
		{Value: "acme-billing-staging", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	// "acme" is in all 3 (df=3/N=3 = 100%) → excluded as anchor.
	// "payment" is in 2/3 → may or may not anchor, but should NOT collapse billing.
	// "billing" is in 1/3 → strong anchor.
	// Result: at least 2 families (payment and billing); must NOT be 1 giant family.
	assert.GreaterOrEqual(t, len(entities), 2, "ubiquitous 'acme' must not over-merge into one family; expected at least payment + billing families")
}

// TestCluster_Determinism verifies that repeated calls with the same inputs produce
// the same ordered output (Pitfall 3 guard).
func TestCluster_Determinism(t *testing.T) {
	cands := []Candidate{
		{Value: "payment-service-prod", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "payment.prod.internal", Category: engine.CategoryFQDN, Frequency: 8, FileSpread: 4},
		{Value: "billing-api-staging", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	r1 := clusterer.Cluster(cands, idfMap)
	r2 := clusterer.Cluster(cands, idfMap)

	require.Equal(t, len(r1), len(r2), "entity count must be stable")
	for i := range r1 {
		assert.Equal(t, r1[i].RealRoot, r2[i].RealRoot, "entity order must be deterministic at index %d", i)
	}
}

// TestCluster_OrgRootAnchor verifies D-05: a family whose members all share a
// ubiquitous org root anchors RealRoot ON that org root (the shared, low-IDF org
// token), NOT on the rarer high-IDF tail. The org root is the cross-occurrence
// signal ("ubiquitous-but-non-convention = org root") that must win over raw
// highest-IDF.
func TestCluster_OrgRootAnchor(t *testing.T) {
	// All three candidates share the org root "orgcorp" with distinct tails.
	// orgcorp: df=3 (ubiquitous, low IDF). billing/payments/service: df=1 each
	// (rare, high IDF). The legacy bestIDF pick would choose a rare tail; D-05
	// must anchor on "orgcorp".
	cands := []Candidate{
		{Value: "orgcorp-billing", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "orgcorp-payments", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
		{Value: "orgcorp-service", Category: engine.CategoryNamespace, Frequency: 3, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	require.Len(t, entities, 1, "candidates sharing the org root must form a single family")
	assert.Equal(t, "orgcorp", entities[0].RealRoot,
		"RealRoot must anchor on the shared org root, not a rare high-IDF tail")
	assert.Len(t, entities[0].Candidates, 3, "all three org-rooted candidates must be members")
}

// TestCluster_OrgRootBeatsHigherIDFTail verifies that org-classification wins
// over raw highest-IDF even when a tail token has strictly higher IDF than the
// org root — the org-classified token is preferred as RealRoot.
func TestCluster_OrgRootBeatsHigherIDFTail(t *testing.T) {
	cands := []Candidate{
		{Value: "orgcorp-billing", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "orgcorp-payments", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}
	// Sanity: a tail token has strictly higher IDF than the shared org root.
	require.Greater(t, idfMap["billing"], idfMap["orgcorp"],
		"test premise: a rare tail must out-rank the org root on raw IDF")

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	require.Len(t, entities, 1)
	assert.Equal(t, "orgcorp", entities[0].RealRoot,
		"org-classification must beat raw highest-IDF for RealRoot selection")
}

// TestCluster_ConventionNeverRoot verifies that a structural/ecosystem/convention
// token (e.g. "service", "svc") is NEVER picked as RealRoot — only an
// org-classified token anchors the family.
func TestCluster_ConventionNeverRoot(t *testing.T) {
	cands := []Candidate{
		{Value: "orgcorp-svc-prod", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "orgcorp-svc-staging", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	require.Len(t, entities, 1)
	assert.Equal(t, "orgcorp", entities[0].RealRoot, "the org root, not a convention token, must anchor")
	assert.NotEqual(t, "svc", entities[0].RealRoot, "a convention token must never be RealRoot")
	assert.NotEqual(t, "prod", entities[0].RealRoot)
	assert.NotEqual(t, "staging", entities[0].RealRoot)
}

// TestCluster_CamelCaseAnchorsOnOrgRoot verifies WR-04 / D-05 completeness: a
// camelCase compound candidate ("OrgcorpBilling") clusters with a delimited sibling
// sharing the org root ("orgcorp-payments") into ONE family whose RealRoot is the
// org root "orgcorp" — proving the camelCase token now decomposes (via the
// camelCase-aware tokenTexts/Tokenize) and anchors on its org segment rather than
// the un-split whole token ("orgcorpbilling").
func TestCluster_CamelCaseAnchorsOnOrgRoot(t *testing.T) {
	cands := []Candidate{
		// camelCase compound: decomposes to ["orgcorp","billing"] via Tokenize.
		{Value: "OrgcorpBilling", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		// delimited sibling sharing the org root.
		{Value: "orgcorp-payments", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	require.Len(t, entities, 1,
		"a camelCase compound must cluster with its delimited org-root sibling into one family")
	assert.Equal(t, "orgcorp", entities[0].RealRoot,
		"the camelCase compound must anchor on its split org root 'orgcorp', not the un-split 'orgcorpbilling'")
	assert.NotEqual(t, "orgcorpbilling", entities[0].RealRoot,
		"the un-split whole token must NOT be the family root (WR-04)")
	assert.Len(t, entities[0].Candidates, 2, "both candidates must be members of the org-root family")
}

// TestCluster_GazetteerTokenNeverAnchors (quick-260612-hyz FIX 3): a token the
// gazetteer knows (e.g. "azure" — ecosystemAllow) must NEVER anchor the primary
// union, even when its document frequency is under the spread threshold. Two
// candidates sharing ONLY "azure" land in SEPARATE families; the org family
// (orgcorp) still clusters normally. Pre-fix, df(azure)=2 <= maxDF=2 let
// "azure" anchor and merge the two unrelated candidates.
func TestCluster_GazetteerTokenNeverAnchors(t *testing.T) {
	cands := []Candidate{
		{Value: "azure-zfrontend", Category: engine.CategoryNamespace, Frequency: 5, FileSpread: 3},
		{Value: "azure-qbackend", Category: engine.CategoryNamespace, Frequency: 4, FileSpread: 2},
		{Value: "orgcorp-billing", Category: engine.CategoryNamespace, Frequency: 3, FileSpread: 2},
		{Value: "orgcorp-payments", Category: engine.CategoryNamespace, Frequency: 2, FileSpread: 1},
	}

	df := DocFreq(cands)
	n := len(cands)
	idfMap := make(map[string]float64)
	for tok := range df {
		idfMap[tok] = IDF(tok, df, n)
	}

	clusterer := unionFindClusterer{anchorMaxSpread: 0.5}
	entities := clusterer.Cluster(cands, idfMap)

	// orgcorp family (2 members) + the two azure-* candidates as SEPARATE
	// singletons = 3 entities.
	require.Len(t, entities, 3,
		"the public token 'azure' must not merge unrelated candidates into one family")

	// No family may anchor on the public token.
	for _, e := range entities {
		assert.NotEqual(t, "azure", e.RealRoot,
			"a gazetteer-known public token must never be a family RealRoot")
	}

	// The two azure-* candidates are in DIFFERENT entities.
	entityOf := map[string]int{}
	for i, e := range entities {
		for _, c := range e.Candidates {
			entityOf[c.Value] = i
		}
	}
	assert.NotEqual(t, entityOf["azure-zfrontend"], entityOf["azure-qbackend"],
		"two candidates sharing only 'azure' must land in separate families")
}

// TestCluster_CompileTimeInterface verifies the var _ Clusterer assertion compiles.
func TestCluster_CompileTimeInterface(t *testing.T) {
	var _ Clusterer = unionFindClusterer{}
}
