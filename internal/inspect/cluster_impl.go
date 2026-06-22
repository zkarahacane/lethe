package inspect

import (
	"math"
	"sort"
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// unionFindClusterer implements the Clusterer interface using a union-find
// (disjoint-set) algorithm with IDF-based anchor down-weighting (RESEARCH Pattern 5).
//
// # Algorithm
//
// For each non-convention token in the candidate set, union all candidates that
// contain it — BUT ONLY if the token is a strong anchor (its IDF is above the
// minimum anchor threshold). A token with IDF == 0 (present in every candidate)
// is considered maximally ubiquitous and excluded as a union edge, preventing
// over-merge (the "acme everywhere" failure mode).
//
// The IDF threshold is derived from anchorMaxSpread: a token is excluded as
// an anchor when df(token) / N > anchorMaxSpread (i.e. the token appears in more
// than anchorMaxSpread fraction of all candidates). Because IDF = log((N+1)/(df+1)),
// this is equivalent to excluding tokens whose IDF is below a computed minimum.
// Tokens shared across ALL N candidates (IDF → 0) are always excluded.
//
// After union, each disjoint family is collected into an Entity. The family's
// canonical RealRoot is the highest-IDF identifying token found in the family.
// Emitting is sorted by (RealRoot, FamilyID) for deterministic output (Pitfall 3).
//
// # Parameters
//
// anchorMaxSpread is the maximum fraction of candidates a token may appear in
// before it is excluded as a clustering anchor. Default/recommended: 0.5
// (tokens in >50% of candidates are down-weighted). A value of 0.0 disables
// all clustering; 1.0 allows all tokens to anchor (no down-weighting).
type unionFindClusterer struct {
	// anchorMaxSpread is the fraction threshold above which a token is too
	// ubiquitous to serve as a clustering anchor. 0.5 = tokens in >50% of
	// candidates are excluded from anchoring.
	anchorMaxSpread float64
	// vocab is the merged convention vocabulary (default + operator extras).
	// Tokens found in this set are excluded as clustering anchors — they are
	// too ubiquitous or operator-designated as non-identifying.
	// Never nil after construction via applyDefaults.
	vocab map[string]struct{}
}

// Compile-time assertion: unionFindClusterer must satisfy Clusterer.
var _ Clusterer = unionFindClusterer{}

// Cluster groups cands into Entity families by shared identifying tokens.
// Identifying tokens are non-convention tokens extracted from each candidate value.
// The idf map (token → IDF value) is used to down-weight ubiquitous tokens
// as clustering anchors.
//
// The returned []Entity is sorted by RealRoot for deterministic output.
// Each entity's Candidates slice is sorted by (Category, Value).
// Entity.FakeRoot, Confidence, Why, and Checked are not set here — they are
// filled by the Namer and scorer in later pipeline stages.
func (u unionFindClusterer) Cluster(cands []Candidate, idf map[string]float64) []Entity {
	if len(cands) == 0 {
		return nil
	}

	n := len(cands)

	// Compute document frequency for anchor threshold checks.
	df := DocFreq(cands)

	// Resolve the effective convention vocabulary once — use u.vocab (merged
	// default + ConventionExtra) when set; fall back to defaultConventionVocab
	// for zero-value construction (e.g. tests predating the vocab field).
	vocab := u.vocab
	if vocab == nil {
		vocab = defaultConventionVocab
	}

	// Build a per-candidate set of identifying (non-convention) tokens.
	// These are the tokens eligible to serve as clustering anchors.
	//
	// We use the camelCase-aware tokenTexts (wrapping Tokenize) so a camelCase
	// compound anchors on its org-root SEGMENT, not on the un-split whole token
	// (WR-04 / D-05 completeness): tokenTexts("OrgcorpBilling") = ["orgcorp",
	// "billing"], so isOrgClassifiedToken sees the split org root and the family
	// can anchor on it. The output is lowercased to match the prior extractTokens
	// contract that the rest of the clusterer and the idf map keys assume.
	candTokens := make([][]string, n)
	for i, c := range cands {
		var identifying []string
		for _, tok := range tokenTexts(c.Value, c.Category) {
			if tok == "" {
				continue
			}
			// Convention tokens (prod, staging, svc, operator extras, etc.) are
			// not anchors — they are kept verbatim and must not force unrelated
			// candidates into the same family.
			if _, isConvention := vocab[tok]; isConvention {
				continue
			}
			// Numeric-only tokens (e.g. "03", "42") are positional indices and
			// must never anchor a family.
			if isNumericOnly(tok) {
				continue
			}
			// Gazetteer/ecosystem-known PUBLIC tokens (e.g. "azure") must never
			// anchor a family (quick-260612-hyz FIX 3): two candidates sharing
			// ONLY a public ecosystem token are unrelated, and merging them
			// over-broadens the approval unit. The D-05 second pass and
			// pickFamilyRoot already exclude these via isOrgClassifiedToken —
			// this aligns the PRIMARY union (which only skipped convention +
			// numeric) with that contract.
			if noise, _ := lookupGazetteerSet(tok); noise {
				continue
			}
			identifying = append(identifying, tok)
		}
		candTokens[i] = identifying
	}

	// Build the union-find structure.
	uf := newUnionFind(n)

	// Build a token→candidate-index multimap so we can union all candidates
	// sharing an anchor token in one pass.
	// Compute the maximum document-frequency a token may have to qualify as an anchor.
	// A token present in more than anchorMaxSpread fraction of ALL candidates is
	// excluded — it is too ubiquitous to distinguish between unrelated families.
	// Special case: if all candidates share a token (df == N), that token is
	// always excluded when N > 1 and there are OTHER identifying tokens available
	// with lower df.  When every candidate has identical tokens (single-family
	// scenario with one shared root and nothing else), the "all in N" token IS
	// the root and must be allowed.  We resolve this by checking whether any
	// candidate has an alternative identifying token below the threshold; if not,
	// we permit the globally-shared token as a last resort.
	maxDF := int(u.anchorMaxSpread * float64(n))
	if maxDF < 1 {
		maxDF = 1
	}
	// Build token→candidate index multimap, applying the spread filter.
	tokenToCands := make(map[string][]int)
	for i, tokens := range candTokens {
		for _, tok := range tokens {
			// Exclude tokens present in more than anchorMaxSpread of candidates.
			// IDF-equivalent: df/N > anchorMaxSpread → low IDF → weak anchor.
			// However, tokens in ALL candidates (df == N) are always excluded first;
			// those shared across a strict majority are excluded second.
			// Exception: if this token is the ONLY identifying token for this candidate,
			// allow it regardless of spread — otherwise the candidate would be orphaned
			// with no family membership at all.
			if df[tok] > maxDF && len(tokens) > 1 {
				continue
			}
			tokenToCands[tok] = append(tokenToCands[tok], i)
		}
	}

	// Union candidates that share a qualifying anchor token.
	// Iterate tokens in sorted order so the union sequence (and thus the chosen
	// representatives) is deterministic regardless of map iteration order.
	primaryTokens := make([]string, 0, len(tokenToCands))
	for tok := range tokenToCands {
		primaryTokens = append(primaryTokens, tok)
	}
	sort.Strings(primaryTokens)
	for _, tok := range primaryTokens {
		indices := tokenToCands[tok]
		for k := 1; k < len(indices); k++ {
			uf.union(indices[0], indices[k])
		}
	}

	// --- D-05: shared-org-root second pass ---
	// The spread filter above excludes a ubiquitous org root (e.g. "orgcorp" in
	// every candidate, df==N) from anchoring — correct over-merge protection
	// when each candidate ALSO has a distinct anchor that already grouped it.
	// But a family whose members share ONLY the org root (distinct, rare tails
	// that union nothing) would never cluster at all, so the org root leaks as a
	// per-candidate RealRoot. Relax just enough: union candidates that share an
	// org-classified token AND are STILL singletons after the primary union.
	// Members already grouped by a distinct anchor (the acme-payment/acme-billing
	// over-merge case) are skipped, so this never collapses genuinely-distinct
	// families. Deterministic: tokens are visited in sorted order.
	orgSharedTokens := make([]string, 0)
	orgTokenToCands := make(map[string][]int)
	for i, tokens := range candTokens {
		for _, tok := range tokens {
			// Only ubiquitous tokens (df > maxDF) are the second-pass concern —
			// a token at or below the spread threshold already anchored normally
			// in the primary union. Note we do NOT apply the per-candidate
			// `len(tokens) <= 1` exception here: a candidate whose ONLY
			// identifying token is the shared org root must still join the family
			// anchored on that root (e.g. "orgcorp-service" where "service" is a
			// convention word and "orgcorp" is the sole identifying token).
			if df[tok] <= maxDF {
				continue
			}
			if !isOrgClassifiedToken(tok, vocab) {
				continue // convention/ecosystem/known/numeric — never an org root
			}
			if _, seen := orgTokenToCands[tok]; !seen {
				orgSharedTokens = append(orgSharedTokens, tok)
			}
			orgTokenToCands[tok] = append(orgTokenToCands[tok], i)
		}
	}
	// Process spread-excluded org tokens MOST-SPECIFIC-FIRST (ascending df), ties
	// by token text. A more specific shared token (lower df, e.g. "payment" in
	// 2/3 candidates) groups its sub-family BEFORE the most ubiquitous global org
	// token (e.g. "acme" in 3/3), so the global token only ever unions candidates
	// that no more-specific anchor already grouped — preserving the over-merge
	// guard while still anchoring a family that shares ONLY the global org root.
	sort.Slice(orgSharedTokens, func(i, j int) bool {
		ti, tj := orgSharedTokens[i], orgSharedTokens[j]
		if df[ti] != df[tj] {
			return df[ti] < df[tj]
		}
		return ti < tj
	})
	for _, tok := range orgSharedTokens {
		// Restrict to candidates that are still singletons in the union-find:
		// their family has exactly one member (themselves). Grouping these by
		// the shared org root anchors the family without over-merging members
		// that a distinct anchor already clustered.
		var singletons []int
		for _, idx := range orgTokenToCands[tok] {
			if unionFindFamilySize(uf, n, uf.find(idx)) == 1 {
				singletons = append(singletons, idx)
			}
		}
		for k := 1; k < len(singletons); k++ {
			uf.union(singletons[0], singletons[k])
		}
	}

	// Collect candidates into family buckets keyed by their root representative.
	familyMap := make(map[int][]int) // root representative → candidate indices
	for i := 0; i < n; i++ {
		root := uf.find(i)
		familyMap[root] = append(familyMap[root], i)
	}

	// Convert each family into an Entity.
	entities := make([]Entity, 0, len(familyMap))
	for _, members := range familyMap {
		// Pick the highest-IDF identifying token in the family as the canonical RealRoot.
		// This is the most discriminative token — it best names the family.
		realRoot := pickFamilyRoot(members, candTokens, idf, cands, vocab)

		// Collect the member Candidates, sorted by (Category, Value) for determinism.
		memberCands := make([]Candidate, len(members))
		for k, idx := range members {
			memberCands[k] = cands[idx]
		}
		sort.Slice(memberCands, func(i, j int) bool {
			if memberCands[i].Category != memberCands[j].Category {
				return string(memberCands[i].Category) < string(memberCands[j].Category)
			}
			return memberCands[i].Value < memberCands[j].Value
		})

		entities = append(entities, Entity{
			RealRoot:   realRoot,
			Candidates: memberCands,
			// FakeRoot, Confidence, Why, Checked, ID are filled by later stages.
		})
	}

	// Sort entities by RealRoot for deterministic, stable golden-fixture output (Pitfall 3).
	sort.SliceStable(entities, func(i, j int) bool {
		return entities[i].RealRoot < entities[j].RealRoot
	})

	return entities
}

// pickFamilyRoot selects the canonical RealRoot for a family of candidates.
// It chooses the highest-IDF identifying token found across all family members —
// the most discriminative token that best represents the family's identity.
//
// # Fallback ladder (requirement D)
//
// When no identifying (non-convention, non-numeric) token was collected by the
// clusterer (candTokens is empty for every member), naively returning the first
// candidate's raw VALUE poisons applyFakeRoot: that whole-value root never
// EqualFolds any single token in any shape, so every member passes through
// unchanged (a primary cause of the 81% k8s passthrough). Instead we walk the
// first candidate's tokens and prefer the first SUBSTITUTABLE token present
// (non-convention, non-numeric, non-empty) as the root. A root that is a real
// token of at least one member gives applyFakeRoot something to replace.
//
// Only when even that yields nothing (every label of every member is a
// convention word or numeric index — e.g. "test.cluster.local") do we fall back
// to the raw value. This preserves the CR-02 protection against an empty
// RealRoot (which would cause duplicate entity IDs and empty-text substitution
// bugs) while eliminating the common passthrough case.
func pickFamilyRoot(memberIndices []int, candTokens [][]string, idf map[string]float64, cands []Candidate, vocab map[string]struct{}) string {
	// --- D-05: prefer the org root over the raw highest-IDF tail ---
	// First select org-classified candidates (NOT convention, NOT ecosystem /
	// gazetteer noise, NOT a known namespace token, NOT numeric). Among THOSE,
	// prefer the MOST ubiquitous one (lowest IDF / highest document frequency) —
	// the cross-occurrence signal that a shared, non-convention token is the org
	// root, consistent with the keep-gate ignoring IDF (classify_impl.go). Ties
	// break by token text ascending for determinism (mirrors the sort discipline).
	orgBest := ""
	orgBestIDF := 0.0
	for _, idx := range memberIndices {
		for _, tok := range candTokens[idx] {
			if !isOrgClassifiedToken(tok, vocab) {
				continue
			}
			v, ok := idf[tok]
			if !ok {
				// The token is not in the idf map. Since the idf signal is computed
				// by the delimiter-split DocFreq (extractTokens), a camelCase-SPLIT
				// segment (e.g. "billing" out of "OrgcorpBilling") can be present in
				// candTokens (which now uses the camelCase-aware tokenTexts, WR-04)
				// yet absent from idf. Treat such a token as MAXIMALLY RARE (a large
				// IDF), NOT maximally ubiquitous: a token the document-frequency signal
				// never saw must not falsely win the "most ubiquitous = org root"
				// selection over a token that IS attested in the idf map. This keeps
				// the org-root preference metric unchanged for delimiter-split tokens
				// (the established behaviour) while making the camelCase alignment
				// coherent — the ubiquitous, idf-attested org root still wins.
				v = math.MaxFloat64
			}
			switch {
			case orgBest == "":
				orgBest, orgBestIDF = tok, v
			case v < orgBestIDF:
				// More ubiquitous (lower IDF) → stronger org-root signal.
				orgBest, orgBestIDF = tok, v
			case v == orgBestIDF && tok < orgBest:
				orgBest = tok
			}
		}
	}
	if orgBest != "" {
		return orgBest
	}

	// Fallback: no org-classified token present (every identifying token is a
	// convention/ecosystem/known token). Keep the legacy highest-IDF pick so
	// existing behaviour (and the over-merge/determinism goldens) is preserved.
	best := ""
	bestIDF := -1.0

	for _, idx := range memberIndices {
		for _, tok := range candTokens[idx] {
			v, ok := idf[tok]
			if !ok {
				// Token not in idf map; treat as 0.
				v = 0
			}
			if best == "" || v > bestIDF {
				best = tok
				bestIDF = v
			}
		}
	}

	if best != "" || len(memberIndices) == 0 {
		return best
	}

	// Fallback 1: no identifying token was collected by the clusterer. Walk the
	// camelCase-aware tokens of family members and prefer the first SUBSTITUTABLE
	// token — one that is present in the value, non-convention, and non-numeric.
	// This keeps the root replaceable by applyFakeRoot (avoids whole-value
	// passthrough) AND, via tokenTexts, anchors a camelCase compound on its org
	// segment rather than the un-split whole token (WR-04).
	for _, idx := range memberIndices {
		for _, tok := range tokenTexts(cands[idx].Value, cands[idx].Category) {
			if tok == "" {
				continue
			}
			if _, isConvention := vocab[tok]; isConvention {
				continue
			}
			if isNumericOnly(tok) {
				continue
			}
			return tok
		}
	}

	// Fallback 2 (CR-02): every label of every member is a convention word or a
	// numeric index. There is no substitutable token. Use the first candidate's
	// raw value so RealRoot is never empty. applyFakeRoot will report no
	// substitution and the orchestrator will mark these low-confidence-manual.
	return cands[memberIndices[0]].Value
}

// tokenTexts returns the lowercased token texts of value using the camelCase-aware
// Tokenize (WR-04). It aligns the clusterer's identifying-token extraction with the
// namer's camelCase decomposition (applyFakeRootProbeDecomposed): a camelCase
// compound ("OrgcorpBilling") decomposes into its org segments (["orgcorp",
// "billing"]) so the clusterer/pickFamilyRoot can anchor a family on the split org
// root rather than the un-split whole token (which would never EqualFold any real
// token and would leak the root). Numeric-only tokens (positional indices) are
// dropped, mirroring the downstream filtering the call sites apply.
//
// The output is LOWERCASED so it matches the prior extractTokens contract that the
// rest of the clusterer and the idf map keys assume. Note: idf.go's extractTokens
// is deliberately left unchanged — it is still used for IDF document-frequency
// computation; only the clusterer's identifying-token extraction switches to the
// camelCase-aware split (WR-04 scope: clusterer coherence only).
//
// Pure and deterministic (no I/O); a thin wrapper over Tokenize.
func tokenTexts(value string, cat engine.Category) []string {
	shape := Tokenize(value, cat)
	out := make([]string, 0, len(shape.Tokens))
	for _, tok := range shape.Tokens {
		if tok.Text == "" || tok.IsNumeric {
			continue
		}
		out = append(out, strings.ToLower(tok.Text))
	}
	return out
}

// isOrgClassifiedToken reports whether tok (a delimiter-split, lowercased
// identifying token) is an ORG root candidate — a token carrying an org
// fingerprint, as opposed to a generic convention/ecosystem/structural word.
//
// It is the union of the per-token KEEP predicates already established in the
// inspect layer (D-05 reuses, does NOT re-derive):
//
//   - NOT convention: not in the supplied vocab (defaultConventionVocab merged
//     with operator extras) — classify_impl.go's IDF-blind keep gate.
//   - NOT ecosystem / gazetteer noise: not a package/protocol/file-ext root
//     (lookupGazetteerSet, noisekeep.go).
//   - NOT a known namespace token: not k8sStructural ∪ ecosystemAllow ∪
//     convention (isKnownNamespaceToken, nsclassify.go).
//   - NOT numeric: a positional index ("03","42") never anchors a family.
//
// Pure membership; deterministic. tok is assumed already lowercased (extractTokens
// lowercases), but we lowercase defensively for callers that pass raw text.
func isOrgClassifiedToken(tok string, vocab map[string]struct{}) bool {
	lt := strings.ToLower(tok)
	if lt == "" || isNumericOnly(lt) {
		return false
	}
	if _, isConvention := vocab[lt]; isConvention {
		return false
	}
	if isNoise, _ := lookupGazetteerSet(lt); isNoise {
		return false
	}
	if isKnownNamespaceToken(lt) {
		return false
	}
	return true
}

// unionFindFamilySize returns the number of members in the family whose root
// representative is root. n is the total candidate count. Used by the D-05
// second pass to restrict the org-root union to still-singleton candidates.
func unionFindFamilySize(uf *unionFind, n, root int) int {
	size := 0
	for i := 0; i < n; i++ {
		if uf.find(i) == root {
			size++
		}
	}
	return size
}

// unionFind is a minimal disjoint-set structure with path compression and
// union by rank. ~30 lines of stdlib.
type unionFind struct {
	parent []int
	rank   []int
}

func newUnionFind(n int) *unionFind {
	parent := make([]int, n)
	rank := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	return &unionFind{parent: parent, rank: rank}
}

// find returns the root representative of the set containing x, with path compression.
func (u *unionFind) find(x int) int {
	if u.parent[x] != x {
		u.parent[x] = u.find(u.parent[x]) // path compression
	}
	return u.parent[x]
}

// union merges the sets containing a and b using union by rank.
func (u *unionFind) union(a, b int) {
	ra, rb := u.find(a), u.find(b)
	if ra == rb {
		return
	}
	switch {
	case u.rank[ra] < u.rank[rb]:
		u.parent[ra] = rb
	case u.rank[ra] > u.rank[rb]:
		u.parent[rb] = ra
	default:
		u.parent[rb] = ra
		u.rank[ra]++
	}
}
