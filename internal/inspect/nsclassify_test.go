package inspect

import "testing"

// TestClassifyNamespaceDisposition_KeepKnown asserts allowlisted tool/system and
// ecosystem namespaces classify KEEP (REQ-24-5: recognized → KEEP).
func TestClassifyNamespaceDisposition_KeepKnown(t *testing.T) {
	keep := []string{
		// canonical K8s system namespaces
		"kube-system", "kube-public", "kube-node-lease", "default",
		// ecosystem entities (single token)
		"argocd", "cert-manager", "prometheus", "istio",
		// fully-conventional / ecosystem multi-segment namespaces
		"ingress-nginx", "kube-proxy", "cnpg-system",
		// convention-only namespace (every segment a convention word)
		"monitoring", "api-gateway",
	}
	for _, ns := range keep {
		if got := classifyNamespaceDisposition(ns); got != dispKeep {
			t.Errorf("classifyNamespaceDisposition(%q) = %v, want KEEP", ns, got)
		}
	}
}

// TestClassifyNamespaceDisposition_AmbiguousUnknown asserts an unknown org
// namespace classifies AMBIGUOUS (REQ-24-5: unknown → surfaced, not silently
// KEPT). These are the exact infra-k8s silent-keep cases.
func TestClassifyNamespaceDisposition_AmbiguousUnknown(t *testing.T) {
	ambiguous := []string{
		"portefeuille-prod", // the SPEC acceptance case
		"orgx-prod",
		"backapp-uat",
		"payment-service-prod", // org root "payment" is unknown
		"acme-service-prod",    // acme is the synthetic org sentinel — never KEEP
		"xyz-prod",             // org code root
	}
	for _, ns := range ambiguous {
		if got := classifyNamespaceDisposition(ns); got != dispAmbiguous {
			t.Errorf("classifyNamespaceDisposition(%q) = %v, want AMBIGUOUS", ns, got)
		}
	}
}

// TestClassifyNamespaceDisposition_AcmeSentinel pins the leak-regression
// invariant at the disposition layer: the synthetic org token "acme" must never
// cause a KEEP. This guards against re-adding "acme" to the ecosystem allowlist.
func TestClassifyNamespaceDisposition_AcmeSentinel(t *testing.T) {
	for _, ns := range []string{"acme", "acme-prod", "acme-service-prod"} {
		if got := classifyNamespaceDisposition(ns); got != dispAmbiguous {
			t.Errorf("acme sentinel: classifyNamespaceDisposition(%q) = %v, want AMBIGUOUS "+
				"(acme is the synthetic org fingerprint, never an ecosystem KEEP)", ns, got)
		}
	}
}

// TestClassifyNamespaceDisposition_Edge covers degenerate inputs.
func TestClassifyNamespaceDisposition_Edge(t *testing.T) {
	// empty → KEEP (nothing to surface).
	if got := classifyNamespaceDisposition(""); got != dispKeep {
		t.Errorf("empty namespace = %v, want KEEP", got)
	}
	// whitespace + case-insensitivity: "Kube-System" KEEPs.
	if got := classifyNamespaceDisposition("  Kube-System  "); got != dispKeep {
		t.Errorf("Kube-System (whitespace/case) = %v, want KEEP", got)
	}
}

// TestDisposition_String pins the human-readable names.
func TestDisposition_String(t *testing.T) {
	if dispKeep.String() != "KEEP" {
		t.Errorf("dispKeep.String() = %q, want KEEP", dispKeep.String())
	}
	if dispAmbiguous.String() != "AMBIGUOUS" {
		t.Errorf("dispAmbiguous.String() = %q, want AMBIGUOUS", dispAmbiguous.String())
	}
}
