// Package inspect — nsclassify.go
//
// NAMESPACE DISPOSITION (REQ-24-5), reimplemented from the scale-validated spike
// prototype. It replaces the engine path's implicit blanket-KEEP-unless-anonymized
// default with a surface-unless-known policy for Kubernetes namespaces:
//
//	allowlisted tool/system namespace  → KEEP   (kube-system, default, …)
//	recognized ecosystem entity        → KEEP   (argocd, cert-manager, …)
//	everything else                    → AMBIGUOUS (surfaced for human review)
//
// # Why (the infra-k8s silent-keep)
//
// The phase-06.2 classifier KEPT anything it could not confidently rename, so a
// real org namespace (`portefeuille-prod`, `orgx-prod`, `backapp-uat`) that
// the K8s-shaped detector could not decompose was silently left in place — a
// recall hole. REQ-24-5 inverts the default: an unknown namespace is surfaced for
// review (AMBIGUOUS), NOT silently kept.
//
// # AMBIGUOUS is suggestion-only (T-24-05)
//
// There is NO AMBIGUOUS enum in production. classifyNamespaceDisposition returns
// a disposition that inspect.go maps onto the existing review mechanism: an
// AMBIGUOUS namespace's entity is forced to ConfidenceLow + Checked=false, so it
// IS surfaced in the Proposal but Freeze skips it unless IncludeLow. The operator
// must opt in; nothing about an unknown namespace is auto-applied. A KEEP
// namespace is left exactly as the pipeline scored it (it is not downgraded).
//
// # Hard constraints (REQ-24-9)
//
// stdlib strings only; the allowlist/ecosystem sets are the shared read-only
// lexicon (lexicon.go / convention.go). No AST, no ML, no new dependency,
// deterministic (pure membership lookups).
package inspect

import "strings"

// namespaceAmbiguousWhy is the manual-review explainability for an entity
// surfaced because it carries an unknown (non-allowlisted, non-ecosystem,
// non-conventional) namespace. It references the disposition only — never a raw
// value (T-24-07 leak guard).
const namespaceAmbiguousWhy = "unknown namespace — surfaced for manual review (not auto-applied)"

// disposition is the namespace classification outcome. It is internal to the
// inspect layer (the public DTO has no AMBIGUOUS enum — see package doc).
type disposition int

const (
	// dispKeep — the namespace is a recognized tool/system/ecosystem entity and
	// is left as the pipeline scored it (no AMBIGUOUS downgrade).
	dispKeep disposition = iota
	// dispAmbiguous — the namespace is unknown; surface it for human review
	// (ConfidenceLow + Checked=false), never auto-apply.
	dispAmbiguous
)

// String returns the stable disposition name (used in tests / any future
// per-namespace reporting).
func (d disposition) String() string {
	switch d {
	case dispKeep:
		return "KEEP"
	default:
		return "AMBIGUOUS"
	}
}

// k8sStructuralNamespaces is the hard-coded set of Kubernetes system namespaces
// that are present on every cluster and carry no org fingerprint. These always
// KEEP regardless of the ecosystem/convention lexicon (a belt-and-braces
// allowlist so the four canonical system namespaces are never surfaced).
var k8sStructuralNamespaces = lexiconSet([]string{
	"kube-system", "kube-public", "kube-node-lease", "default",
})

// classifyNamespaceDisposition decides whether a namespace value should KEEP
// (recognized) or be surfaced AMBIGUOUS (unknown). The decision is a pure
// membership test against three read-only sets, checked in order:
//
//  1. k8sStructuralNamespaces — the four canonical K8s system namespaces.
//  2. ecosystemAllow          — CNCF/cloud/K8s well-known entities + region codes.
//  3. defaultConventionVocab  — the keep vocabulary (env/role/tier/infra nouns).
//
// A match on the WHOLE value OR on every dash-delimited segment being a known
// convention/ecosystem token → KEEP. Otherwise → AMBIGUOUS.
//
// The segment rule lets a fully-conventional namespace (e.g. "ingress-nginx",
// "kube-proxy") KEEP while an org namespace carrying a non-convention root
// ("portefeuille-prod" → "portefeuille" is neither convention nor ecosystem)
// surfaces for review. This mirrors the spike's dominant-class logic without the
// scored band: if ANY segment is an unknown org token, the namespace is AMBIGUOUS.
func classifyNamespaceDisposition(ns string) disposition {
	v := strings.ToLower(strings.TrimSpace(ns))
	if v == "" {
		return dispKeep // empty/degenerate: nothing to surface.
	}

	// 1. Whole-value matches against the known sets → KEEP.
	if isKnownNamespaceToken(v) {
		return dispKeep
	}

	// 2. Segment rule: KEEP only if EVERY dash-delimited segment is a known
	//    convention/ecosystem/structural token or a numeric index. A single
	//    unknown org segment makes the whole namespace AMBIGUOUS.
	segs := strings.Split(v, "-")
	for _, seg := range segs {
		if seg == "" || isNumericOnly(seg) {
			continue
		}
		if !isKnownNamespaceToken(seg) {
			return dispAmbiguous
		}
	}
	return dispKeep
}

// isKnownNamespaceToken reports whether tok (already lowercased) is a recognized
// tool/system namespace, ecosystem entity, or convention word — the union of the
// three KEEP sources. Pure membership; deterministic.
func isKnownNamespaceToken(tok string) bool {
	if _, ok := k8sStructuralNamespaces[tok]; ok {
		return true
	}
	if _, ok := ecosystemAllow[tok]; ok {
		return true
	}
	if _, ok := defaultConventionVocab[tok]; ok {
		return true
	}
	return false
}
