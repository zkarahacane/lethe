// Package inspect — ranking.go
//
// Occurrence-weighted org-specificity ranking (Phase 24, REQ-24-6). The prior
// review ordering was roughly surface-order, so the real org token was buried
// below RFC-2606 test fixtures (a 3× `gpuNN.example.com` outranked a 60× org
// domain) and FQDNs were surfaced as their truncated leftmost label (`prod3` for
// `logs-prod3.grafana.net`). This file fixes both:
//
//   - orgSpecificity scores a candidate by occurrence × rarity × non-public-
//     domain, so a high-occurrence org token dominates a low-occurrence public-
//     doc-domain token.
//   - rankCandidates orders the surfaced review candidates by that score
//     (descending = most org-specific first), preserving each candidate's FULL
//     dotted Value (no leftmost-label truncation), with deterministic
//     tie-breaking by Value (no map-iteration dependence).
//   - RFC-2606 / public-doc domains (*.example.com, *.example.org,
//     *.example.net, *.test, *.invalid, localhost) and bare public-suffix hosts
//     carrying no org SLD are de-prioritized below non-public domains of equal
//     occurrence.
//
// # Determinism (RESEARCH Pitfall 3)
//
// orgSpecificity is a pure function of (value, freq, fileSpread) + the static
// public-suffix tables already in the package (codeextract.go). rankCandidates
// uses sort.SliceStable with a total order (score desc, then Value asc), so the
// emit order is a stable pure function of its input — the goldens' entities-by-ID
// / candidates-by-(Category,Value) ordering is untouched; this ranking governs
// only the review-surfacing order consumed by the organic-recall harness.
//
// # Scope
//
// This is an ADVISORY ranking over the surfaced (AMBIGUOUS/STRIP) review set. It
// does NOT mutate Candidate values, does NOT change the Proposal JSON schema, and
// keeps ProposalVersion = inspect.v1 (additive only). The Proposal's own emit
// order (entities by opaque ID, candidates by (Category, Value)) is unchanged;
// rankCandidates is a separate pure helper the review/recall layer applies.
package inspect

import (
	"math"
	"sort"
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// rfc2606Suffixes are the reserved documentation/test domains (RFC 2606 + the
// RFC 6761 special-use names) plus the conventional `*.example.*` family. A
// candidate ending in one of these is a public DOCUMENTATION decoy, never an org
// identifier, and is de-prioritized below non-public domains of equal occurrence.
//
// Each entry is matched as a full trailing-label run (host == s OR host ends in
// "."+s), so `gpu01.example.com` and bare `example.com` both match `example.com`,
// and `localhost` matches exactly.
var rfc2606Suffixes = []string{
	"example.com", "example.org", "example.net", "example.edu",
	"example", // bare RFC-2606 reserved SLD-as-TLD convention (org.example)
	"test", "invalid", "localhost",
}

// stripPublicSuffix returns (suffix, rest-without-suffix) for a dotted host using
// the package public-suffix list (codeextract.go), or ("", host) if no public
// suffix matches. The longest (two-label) suffixes are tried first. The returned
// suffix does NOT include its leading dot; rest is the host minus ".<suffix>".
//
// Ported from the validated spike prototype. It is the package's single
// public-suffix split helper, consumed by the org-specificity ranking to find a
// host's org SLD (the label left of the public suffix). publicSuffixes is the
// SAME static table isHostish uses (codeextract.go), so host detection and SLD
// extraction stay consistent (no duplicate suffix list).
func stripPublicSuffix(host string) (suffix, rest string) {
	lh := strings.ToLower(strings.TrimSuffix(host, "."))
	for _, ps := range publicSuffixes {
		if lh == ps {
			return ps, ""
		}
		if strings.HasSuffix(lh, "."+ps) {
			return ps, host[:len(host)-len(ps)-1]
		}
	}
	return "", host
}

// isPublicDocDomain reports whether host is an RFC-2606 / RFC-6761 reserved
// documentation or test domain (or localhost). These rank below real domains.
func isPublicDocDomain(host string) bool {
	lh := strings.ToLower(strings.TrimSuffix(host, "."))
	for _, s := range rfc2606Suffixes {
		if lh == s || strings.HasSuffix(lh, "."+s) {
			return true
		}
	}
	return false
}

// isBarePublicSuffixHost reports whether host is a dotted name whose ONLY labels
// beyond the public suffix are themselves public-suffix / common tokens — i.e. a
// public host carrying no org-specific SLD (e.g. a two-label `service.io` with no
// org root). A host with a real org SLD (logs-prod3.orgmetrics.net → "orgmetrics"
// SLD) is NOT bare and keeps full org-specificity.
func isBarePublicSuffixHost(host string) bool {
	if !strings.Contains(host, ".") {
		return false
	}
	suffix, rest := stripPublicSuffix(host)
	if suffix == "" || rest == "" {
		return false
	}
	// The SLD is the last label of rest (the label immediately left of the public
	// suffix). If that SLD is itself a public-suffix token or a noise root, the
	// host carries no org fingerprint.
	labels := strings.Split(strings.ToLower(rest), ".")
	sld := labels[len(labels)-1]
	if isPublicSuffixLabel(sld) {
		return true
	}
	if _, noise := codeNoiseRoots[sld]; noise {
		return true
	}
	return false
}

// orgSpecificity scores how org-specific a candidate value is. A HIGHER score
// means the value is more likely a real organization identifier and should rank
// EARLIER in the human review queue. The score is the product of three factors
// (REQ-24-6):
//
//	occurrence  — log-scaled frequency. A 60× token dominates a 3× token, but the
//	              log keeps a single very-frequent boilerplate token from utterly
//	              swamping a moderately-frequent org token.
//	rarity      — a mild reward for org-shaped values (acronym-shaped or non-
//	              dictionary roots) and a discount for ubiquitous dictionary
//	              boilerplate. Occurrence dominates; rarity only breaks near-ties.
//	nonPublic   — a multiplicative PENALTY (<1) for RFC-2606 / public-doc domains
//	              and bare public-suffix hosts; 1.0 for everything else.
//
// orgSpecificity is a pure function (no globals mutated, static tables only) so
// rankCandidates is deterministic.
func orgSpecificity(value string, freq, fileSpread int) float64 {
	// --- occurrence factor (log-scaled) ---
	// Clamp freq to >=1 so log2 is well-defined; occurrence = 1 + log2(freq).
	f := freq
	if f < 1 {
		f = 1
	}
	occ := 1.0 + math.Log2(float64(f))

	// File-spread is a secondary occurrence signal: a token in many files is a
	// stronger "real identifier" signal than a one-off. Add a small spread bonus.
	sp := fileSpread
	if sp < 1 {
		sp = 1
	}
	occ += 0.25 * math.Log2(float64(sp))

	// --- rarity factor ---
	// Reward org-shaped roots; discount dictionary boilerplate. Computed over the
	// most-org-specific label of the value (the org SLD for a host, else the value
	// itself, decomposed on dash/dot).
	rarity := rarityFactor(value)

	// --- non-public-domain factor ---
	nonPublic := 1.0
	if isPublicDocDomain(value) {
		// Strong de-prioritization: a documentation/test domain must rank below a
		// non-public domain of EQUAL occurrence.
		nonPublic = 0.15
	} else if isBarePublicSuffixHost(value) {
		// A public host with no org SLD is weakly org-specific.
		nonPublic = 0.5
	}

	return occ * rarity * nonPublic
}

// rarityFactor returns a multiplier in roughly [0.6, 1.6] expressing how
// org-shaped the most-identifying label of value is. Acronym-shaped, non-
// dictionary roots (xyz, zorg, orgmetrics, orgcorp) are rewarded; pure dictionary
// words are discounted (they are likely English/French boilerplate, not org
// codes). The factor is bounded so occurrence remains the dominant signal.
func rarityFactor(value string) float64 {
	root := identifyingLabel(value)
	if root == "" {
		return 1.0
	}
	lt := strings.ToLower(root)

	// Ecosystem / structural tokens carry no org signal.
	if _, ok := ecosystemAllow[lt]; ok {
		return 0.7
	}
	// A dictionary word (EN/FR or word-shape fallback) is likely boilerplate.
	if isWord, _ := isDictWord(lt); isWord {
		return 0.85
	}
	// Acronym-shaped, non-dictionary → strong org signal.
	if isAcronymShaped(lt) {
		return 1.6
	}
	// Non-dictionary, non-ecosystem identifier → moderate org signal.
	return 1.25
}

// identifyingLabel returns the single most org-specific label of a candidate
// value. For a dotted host it is the SLD (the label left of the public suffix,
// e.g. orgmetrics for logs-prod3.orgmetrics.net); for an internal-TLD or svc FQDN
// it is the first non-noise label; for a dashed term it is the first non-
// ecosystem, non-dictionary, non-numeric segment (else the first segment).
func identifyingLabel(value string) string {
	v := strings.TrimSuffix(value, ".")
	if v == "" {
		return ""
	}

	// Dotted host: prefer the SLD beyond a public suffix.
	if strings.Contains(v, ".") {
		if suffix, rest := stripPublicSuffix(v); suffix != "" && rest != "" {
			labels := strings.Split(rest, ".")
			return labels[len(labels)-1] // the SLD
		}
		// internal-TLD / svc FQDN / no public suffix: walk labels, return the first
		// org-shaped (non-noise, non-structural) one; else the first label.
		labels := strings.Split(v, ".")
		for _, l := range labels {
			ll := strings.ToLower(l)
			if ll == "" || isNumericOnly(ll) {
				continue
			}
			if _, ok := ecosystemAllow[ll]; ok {
				continue
			}
			if _, ok := codeNoiseRoots[ll]; ok {
				continue
			}
			return l
		}
		return labels[0]
	}

	// Dashed/underscored term: first non-ecosystem, non-dict, non-numeric segment.
	segs := strings.FieldsFunc(v, func(r rune) bool { return r == '-' || r == '_' })
	if len(segs) == 0 {
		return v
	}
	for _, s := range segs {
		ls := strings.ToLower(s)
		if ls == "" || isNumericOnly(ls) {
			continue
		}
		if _, ok := ecosystemAllow[ls]; ok {
			continue
		}
		if isWord, _ := isDictWord(ls); isWord {
			continue
		}
		return s
	}
	return segs[0]
}

// rankCandidates orders the surfaced review candidates by org-specificity,
// descending (most org-specific first). It preserves each candidate's FULL Value
// (no truncation — REQ-24-6 full-FQDN surfacing) and breaks ties deterministically
// by Value ascending (then Category, for total ordering). The input slice is not
// mutated; a sorted copy is returned.
//
// Determinism: sort.SliceStable over a total order — for any two inputs the
// ordering is a pure function of (score, Value, Category). No map iteration, no
// wall clock, stable across -count=N.
func rankCandidates(cands []Candidate) []Candidate {
	out := make([]Candidate, len(cands))
	copy(out, cands)

	// Precompute scores once (avoid recomputing inside the comparator).
	score := make(map[string]float64, len(out))
	for _, c := range out {
		if _, ok := score[c.Value]; !ok {
			score[c.Value] = orgSpecificity(c.Value, c.Frequency, c.FileSpread)
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		si, sj := score[out[i].Value], score[out[j].Value]
		if si != sj {
			return si > sj // higher org-specificity first
		}
		if out[i].Value != out[j].Value {
			return out[i].Value < out[j].Value // tie-break by Value ascending
		}
		return string(out[i].Category) < string(out[j].Category)
	})
	return out
}

// ensure engine import is used even if a future refactor drops the only
// reference; Candidate.Category is engine.Category, so this is load-bearing.
var _ = engine.CategoryFQDN
