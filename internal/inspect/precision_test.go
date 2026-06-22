package inspect

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// =============================================================================
// Task 2 — `-dev`/`-test` namespace heuristic tightening (PRECISION)
// =============================================================================

// otelDemoAptArtifacts are the Dockerfile/apt false positives surfaced by the
// otel/demo stress test that must NOT be auto-approved as K8s namespaces.
var otelDemoAptArtifacts = []string{
	"libc6-dev",
	"libprotobuf-dev",
	"grpc-dev",
	"musl-dev",
	"build-test",
	"safe-regex-test",
	"0-dev",
}

// knownGoodNamespaces are real namespaces that MUST keep classifying as
// namespaces (the conservative boundary — Task 2 must not regress these).
var knownGoodNamespaces = []string{
	"payment-service-prod",
	"acme-staging",
	"microservices-demo-staging",
	"ext-dns-test",
}

// TestPrecision_AptArtifactsDemoted asserts the predicate flags every otel/demo
// apt/Dockerfile artifact for demotion.
func TestPrecision_AptArtifactsDemoted(t *testing.T) {
	for _, v := range otelDemoAptArtifacts {
		assert.Truef(t, namespaceLooksLikeBuildArtifact(v),
			"%q is an apt/Dockerfile artifact and must be demoted (not a namespace)", v)
	}
}

// TestPrecision_KnownGoodNamespaces is the guard test: real namespaces must NOT
// be demoted by the build-artifact heuristic.
func TestPrecision_KnownGoodNamespaces(t *testing.T) {
	for _, v := range knownGoodNamespaces {
		assert.Falsef(t, namespaceLooksLikeBuildArtifact(v),
			"%q is a real namespace and must NOT be demoted", v)
	}
}

// TestPrecision_AptArtifactsNotAutoApproved is the end-to-end regression: across
// an otel/demo-like fixture, no apt/Dockerfile artifact may appear as an
// auto-approved (checked=true) namespace candidate. Real namespaces in the same
// fixture must still be detected.
func TestPrecision_AptArtifactsNotAutoApproved(t *testing.T) {
	eng := newInspectTestEngine(t, "otel-demo-secret")

	files := map[string]string{
		// A Dockerfile-like layer with apt -dev packages and build stages.
		"Dockerfile.scan": strings.Join([]string{
			"# apt-get install -y libc6-dev libprotobuf-dev grpc-dev musl-dev",
			"FROM base AS build-test",
			"RUN npm i safe-regex-test",
			"ARG V=0-dev",
		}, "\n") + "\n",
		// A real manifest with genuine namespaces (repeated across files so they
		// reach medium/high confidence → checked=true if detected).
		"k8s/a.yaml": strings.Join([]string{
			"namespace: payment-service-prod",
			"ns: acme-staging",
			"ns2: microservices-demo-staging",
			"ns3: ext-dns-test",
		}, "\n") + "\n",
		"k8s/b.yaml": strings.Join([]string{
			"namespace: payment-service-prod",
			"ns: acme-staging",
			"ns2: microservices-demo-staging",
			"ns3: ext-dns-test",
		}, "\n") + "\n",
	}
	repo := buildFixtureRepo(t, files)

	// IncludeLow so even low-confidence apt artifacts would be present if not
	// dropped — making the "never auto-approved" assertion strict.
	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	// Collect every candidate value present in the proposal, plus the set of
	// checked (auto-approved) namespace values.
	present := map[string]bool{}
	autoApprovedNS := map[string]bool{}
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			present[c.Value] = true
			if c.Category == engine.CategoryNamespace && c.Suggestion.Confidence != ConfidenceLow {
				// A namespace presented at medium/high confidence is auto-approved.
				autoApprovedNS[c.Value] = true
			}
		}
	}

	// No apt/Dockerfile artifact may appear at all (they are dropped entirely),
	// and certainly never auto-approved.
	for _, v := range otelDemoAptArtifacts {
		assert.Falsef(t, autoApprovedNS[v],
			"apt/Dockerfile artifact %q must NEVER be an auto-approved namespace", v)
		assert.Falsef(t, present[v],
			"apt/Dockerfile artifact %q must be dropped from the candidate set", v)
	}

	// The real namespaces must still be detected.
	for _, v := range knownGoodNamespaces {
		assert.Truef(t, present[v],
			"real namespace %q must still be detected after the precision filter", v)
	}
}

// =============================================================================
// Task 3 — `.internal` allowlist for well-known non-secret system hosts
// =============================================================================

// TestPrecision_WellKnownHostsAllowlist asserts the allowlist membership for the
// documented system hostnames.
func TestPrecision_WellKnownHostsAllowlist(t *testing.T) {
	allowed := []string{
		"host.docker.internal",
		"gateway.docker.internal",
		"metadata.google.internal",
		"HOST.DOCKER.INTERNAL", // case-insensitive
	}
	for _, v := range allowed {
		assert.Truef(t, isWellKnownSystemHost(v), "%q must be in the well-known-host allowlist", v)
	}

	notAllowed := []string{
		"app.prod.company.internal",
		"payment.prod.internal",
		"evil.docker.internal", // not the exact documented alias
	}
	for _, v := range notAllowed {
		assert.Falsef(t, isWellKnownSystemHost(v), "%q must NOT be in the allowlist", v)
	}
}

// TestPrecision_WellKnownHostsNotSubstituted is the end-to-end regression: the
// well-known system FQDNs are passed through (never appear as anonymized
// candidates), while a real internal FQDN in the same fixture IS anonymized.
func TestPrecision_WellKnownHostsNotSubstituted(t *testing.T) {
	eng := newInspectTestEngine(t, "well-known-hosts-secret")

	files := map[string]string{
		"compose/a.yaml": strings.Join([]string{
			"docker_host: host.docker.internal",
			"gcp_meta: metadata.google.internal",
			"real: app.prod.company.internal",
		}, "\n") + "\n",
	}
	repo := buildFixtureRepo(t, files)

	p, err := Inspect(context.Background(), repo, eng, Options{IncludeLow: true})
	require.NoError(t, err)
	require.NotNil(t, p)

	present := map[string]bool{}
	for _, ent := range p.Entities {
		for _, c := range ent.Candidates {
			present[c.Value] = true
		}
	}

	// The well-known system hosts must NOT be candidates (they are passed
	// through, not substituted).
	assert.Falsef(t, present["host.docker.internal"],
		"host.docker.internal must be passed through, not substituted")
	assert.Falsef(t, present["metadata.google.internal"],
		"metadata.google.internal must be passed through, not substituted")

	// A genuine internal FQDN must still be detected and anonymized.
	assert.Truef(t, present["app.prod.company.internal"],
		"a real internal FQDN must still be detected")
}

// =============================================================================
// Phase 25 Wave 2 — gazetteer noise / public-SLD / RFC-2606 auto-KEEP wiring
// =============================================================================
//
// PRIVACY: only the synthetic guard token orgcorp is used here.

// mkOcc builds a minimal occurrence for the filterOccurrences unit tests.
func mkOcc(value string, cat engine.Category) occurrence {
	return occurrence{
		Occurrence: engine.Occurrence{Value: value, Category: cat},
		File:       "f.txt",
	}
}

// occValues collects the surviving values from a filterOccurrences result.
func occValues(occs []occurrence) map[string]bool {
	out := map[string]bool{}
	for _, o := range occs {
		out[o.Value] = true
	}
	return out
}

// TestFilterOccurrences_GazetteerEnabled asserts that with the gazetteer ON
// (DisableNoiseGazetteer=false) the new branch drops gazetteer-noise terms,
// public-SLD-child FQDNs, and RFC-2606/localhost/example.* endpoints, while
// org tokens / org-internal FQDNs survive.
func TestFilterOccurrences_GazetteerEnabled(t *testing.T) {
	in := []occurrence{
		mkOcc("boto3", engine.CategoryTerm),                // gazetteer package → drop
		mkOcc("orgcorp", engine.CategoryTerm),              // org token → survive
		mkOcc("sigs.k8s.io", engine.CategoryFQDN),          // public-SLD child → drop
		mkOcc("api.orgcorp.internal", engine.CategoryFQDN), // org-internal → survive
		mkOcc("gpu01.example.com", engine.CategoryFQDN),    // RFC-2606 no-org-SLD → drop
		mkOcc("localhost", engine.CategoryFQDN),            // RFC-6761 → drop
		mkOcc("service.test", engine.CategoryFQDN),         // RFC-2606 .test → drop
		mkOcc("orgcorp.example", engine.CategoryFQDN),      // org SLD under .example → survive (recall)
		mkOcc("host.docker.internal", engine.CategoryFQDN), // phase-24 well-known → drop
	}

	got := occValues(filterOccurrences(in, false))

	assert.False(t, got["boto3"], "gazetteer package boto3 must be dropped")
	assert.True(t, got["orgcorp"], "org token orgcorp must survive")
	assert.False(t, got["sigs.k8s.io"], "public-SLD child sigs.k8s.io must be dropped")
	assert.True(t, got["api.orgcorp.internal"], "org-internal FQDN must survive")
	assert.False(t, got["gpu01.example.com"], "RFC-2606 example.com endpoint (no org SLD) must be dropped")
	assert.False(t, got["localhost"], "localhost must be dropped (auto-KEEP)")
	assert.False(t, got["service.test"], "RFC-2606 .test endpoint must be dropped")
	assert.True(t, got["orgcorp.example"], "org domain under bare RFC-2606 .example must survive (recall)")
	assert.False(t, got["host.docker.internal"], "phase-24 well-known host still dropped")
}

// TestFilterOccurrences_GazetteerDisabled asserts that with the gazetteer OFF
// (DisableNoiseGazetteer=true) the new branch is short-circuited: the values the
// new branch would drop all survive, while the phase-24 drops (well-known host,
// build-artifact namespace) are byte-identical (still applied).
func TestFilterOccurrences_GazetteerDisabled(t *testing.T) {
	in := []occurrence{
		mkOcc("boto3", engine.CategoryTerm),
		mkOcc("sigs.k8s.io", engine.CategoryFQDN),
		mkOcc("gpu01.example.com", engine.CategoryFQDN),
		mkOcc("localhost", engine.CategoryFQDN),
		mkOcc("host.docker.internal", engine.CategoryFQDN), // phase-24 drop
		mkOcc("libc6-dev", engine.CategoryNamespace),       // phase-24 drop
	}

	got := occValues(filterOccurrences(in, true))

	// New-branch values survive (baseline reproduces phase 24).
	assert.True(t, got["boto3"], "gazetteer disabled: boto3 survives")
	assert.True(t, got["sigs.k8s.io"], "gazetteer disabled: sigs.k8s.io survives")
	assert.True(t, got["gpu01.example.com"], "gazetteer disabled: example.com survives")
	assert.True(t, got["localhost"], "gazetteer disabled: localhost survives")

	// Phase-24 drops are byte-identical regardless of the toggle.
	assert.False(t, got["host.docker.internal"], "phase-24 well-known host still dropped when disabled")
	assert.False(t, got["libc6-dev"], "phase-24 build-artifact namespace still dropped when disabled")
}

// TestFilterOccurrences_Phase24Unchanged pins that the phase-24 behavior
// (namespaceLooksLikeBuildArtifact, isWellKnownSystemHost) is byte-identical in
// BOTH toggle states.
func TestFilterOccurrences_Phase24Unchanged(t *testing.T) {
	in := []occurrence{
		mkOcc("libc6-dev", engine.CategoryNamespace),
		mkOcc("payment-service-prod", engine.CategoryNamespace),
		mkOcc("host.docker.internal", engine.CategoryFQDN),
		mkOcc("app.prod.company.internal", engine.CategoryFQDN),
	}
	for _, disable := range []bool{true, false} {
		got := occValues(filterOccurrences(in, disable))
		assert.Falsef(t, got["libc6-dev"], "libc6-dev dropped (disable=%v)", disable)
		assert.Truef(t, got["payment-service-prod"], "real ns survives (disable=%v)", disable)
		assert.Falsef(t, got["host.docker.internal"], "well-known host dropped (disable=%v)", disable)
		assert.Truef(t, got["app.prod.company.internal"], "real FQDN survives (disable=%v)", disable)
	}
}

// mkOccProv builds an occurrence with an explicit provenance (Phase-28 / D-01).
func mkOccProv(value string, cat engine.Category, prov string) occurrence {
	o := mkOcc(value, cat)
	o.provenance = prov
	return o
}

// TestFilterOccurrences_KeywordStoplist (Phase-28 / D-03 / SUGG-03): a CategoryTerm
// occurrence whose value is a language keyword/builtin is DROPPED from the queue.
func TestFilterOccurrences_KeywordStoplist(t *testing.T) {
	in := []occurrence{
		mkOcc("string", engine.CategoryTerm),
		mkOcc("func", engine.CategoryTerm),
		mkOcc("return", engine.CategoryTerm),
		// A synthetic org token in the same batch must SURVIVE (recall safety).
		mkOcc("orgcorp", engine.CategoryTerm),
	}
	got := occValues(filterOccurrences(in, false))
	assert.False(t, got["string"], "keyword 'string' must be dropped (SUGG-03)")
	assert.False(t, got["func"], "keyword 'func' must be dropped (SUGG-03)")
	assert.False(t, got["return"], "keyword 'return' must be dropped (SUGG-03)")
	assert.True(t, got["orgcorp"], "synthetic org token must survive the keyword drop")
}

// TestFilterOccurrences_EcosystemImportDropped (Phase-28 / D-01 / D-02 / SUGG-02):
// an import/package-provenance dotted path covered by the vendor prefix-allowlist
// (microsoft.*/system.*/org.apache.*/@angular/*/django.*) is DROPPED (ecosystem
// KEEP), while a proprietary com.orgcorp.billing import (org tail NOT covered by
// the prefix-allowlist) is RETAINED — its org segment must still surface.
func TestFilterOccurrences_EcosystemImportDropped(t *testing.T) {
	in := []occurrence{
		mkOccProv("microsoft.extensions.logging", engine.CategoryTerm, provImport),
		mkOccProv("system.collections.generic", engine.CategoryTerm, provImport),
		mkOccProv("org.apache.commons.lang3", engine.CategoryTerm, provImport),
		mkOccProv("django.db.models", engine.CategoryTerm, provImport),
		// proprietary import with an org tail — must be KEPT (org tail surfaced).
		mkOccProv("com.orgcorp.billing", engine.CategoryTerm, provImport),
	}
	got := occValues(filterOccurrences(in, false))
	assert.False(t, got["microsoft.extensions.logging"], "ecosystem import (microsoft) dropped")
	assert.False(t, got["system.collections.generic"], "ecosystem import (system) dropped")
	assert.False(t, got["org.apache.commons.lang3"], "ecosystem import (org.apache) dropped")
	assert.False(t, got["django.db.models"], "ecosystem import (django) dropped")
	assert.True(t, got["com.orgcorp.billing"], "proprietary org-tail import must be retained")
}

// TestFilterOccurrences_NonImportProvenanceKept (recall safety): an org dotted
// value WITHOUT import provenance (provNone) is never dropped by the new prefix
// logic — the KEEP/drop is gated on import/package provenance, not on shape.
func TestFilterOccurrences_NonImportProvenanceKept(t *testing.T) {
	in := []occurrence{
		// Same shape as an ecosystem import but with NO import provenance — must
		// survive (the prefix-drop only applies to import/package-derived values).
		mkOccProv("system.collections.generic", engine.CategoryTerm, provNone),
	}
	got := occValues(filterOccurrences(in, false))
	assert.True(t, got["system.collections.generic"],
		"a non-import-provenance value must NOT be dropped by the import prefix rule")
}
