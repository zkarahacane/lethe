package inspect

// Clusterer groups a flat list of Candidates into Entities (families) by
// detecting which candidates share a common identifying (non-convention) token.
// Candidates sharing an identifying token belong to the same entity and will
// receive a coherent shared fake root.
//
// The IDF map (token → inverse-document-frequency over the candidate set) is
// provided so implementations can down-weight ubiquitous tokens as clustering
// anchors. A token that appears in a large fraction of all candidates is a
// weak anchor — using it as a union edge would over-merge unrelated entities.
//
// Tier-0 implementation: a ~30-line union-find over "shares an identifying
// token", with anchor down-weighting via an IDF threshold (RESEARCH Pattern 5).
// Future tiers may use embedding-based fuzzy clustering (e.g. "pmt-svc" ↔
// "payment") — the interface is intentionally narrow so those backends slot in
// without signature churn.
//
// Because Clusterer sees real candidate values, it MUST stay local (see the
// data-minimization split in doc.go).
type Clusterer interface {
	Cluster(cands []Candidate, idf map[string]float64) []Entity
}
