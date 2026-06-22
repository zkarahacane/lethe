package inspect

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zkarahacane/lethe/internal/engine"
)

// =============================================================================
// Phase 25 Wave 2 — noisekeep.go (isGazetteerNoise + publicDomainSLDs)
// =============================================================================
//
// PRIVACY: only the synthetic guard tokens orgcorp and xyz are permitted here
// (phase-24 scrub convention). NEVER reproduce a real client token.

// TestIsGazetteerNoise_WholeValue covers the whole-value exact arm (D-11 step 1):
// a curated package / protocol / file-ext short-name returns (true, reason).
func TestIsGazetteerNoise_WholeValue(t *testing.T) {
	cases := []string{
		// package short-names (packageNoiseRoots)
		"shutil", "glob", "nltk", "tqdm", "boto3",
		"lombok", "slf4j", "swc", "xterm", "golang", "gopkg",
		// protocol / cert abbreviations (protocolAbbrevRoots)
		"amqp", "mqtt", "mtls", "cors", "ssl", "snmp", "dns",
		// file-extension / format tokens (fileExtFormatRoots)
		"dll", "otf", "ttf", "jwk", "jsonl",
	}
	for _, v := range cases {
		keep, reason := isGazetteerNoise(v, engine.CategoryTerm)
		assert.Truef(t, keep, "%q must be gazetteer noise (KEEP)", v)
		assert.NotEmptyf(t, reason, "%q KEEP must carry a non-empty class reason", v)
		// Leak guard: the reason references the CLASS only, never the raw value.
		assert.NotContainsf(t, reason, v,
			"reason for %q must not embed the raw value (leak guard)", v)
	}
}

// TestIsGazetteerNoise_CaseInsensitive: matching is case-insensitive (the sets
// are lowercased at init via lexiconSet).
func TestIsGazetteerNoise_CaseInsensitive(t *testing.T) {
	for _, v := range []string{"SHUTIL", "Boto3", "MQTT", "Dll"} {
		keep, _ := isGazetteerNoise(v, engine.CategoryTerm)
		assert.Truef(t, keep, "%q must match case-insensitively", v)
	}
}

// TestIsGazetteerNoise_OrgTokensRejected is the falsifiable REQ-25-1/-2 guard:
// the synthetic org tokens must NEVER be force-KEPT.
func TestIsGazetteerNoise_OrgTokensRejected(t *testing.T) {
	for _, v := range []string{"orgcorp", "xyz"} {
		keep, reason := isGazetteerNoise(v, engine.CategoryTerm)
		assert.Falsef(t, keep, "synthetic org token %q must NOT be force-KEPT", v)
		assert.Emptyf(t, reason, "rejected %q must return an empty reason", v)
	}
}

// TestIsGazetteerNoise_AllSegments covers the per-segment arm (D-11 step 2):
// a dashed value KEEPs only when EVERY non-numeric, non-empty segment is known.
func TestIsGazetteerNoise_AllSegments(t *testing.T) {
	// Both segments are gazetteer-known → KEEP.
	keep, reason := isGazetteerNoise("ssl-dns", engine.CategoryTerm)
	assert.True(t, keep, "ssl-dns: both segments known → KEEP")
	assert.NotEmpty(t, reason)

	// Numeric segments are ignored; the remaining segment is known → KEEP.
	keep, _ = isGazetteerNoise("ssl-256", engine.CategoryTerm)
	assert.True(t, keep, "ssl-256: numeric segment skipped, ssl known → KEEP")
}

// TestIsGazetteerNoise_ShortTokenGuard is the D-12 short-token guard: a known
// short segment must NOT KEEP a value when ANY other segment is an unknown org
// token. dns is known, orgcorp is not → not all-segments-known → NOT KEEP.
func TestIsGazetteerNoise_ShortTokenGuard(t *testing.T) {
	keep, reason := isGazetteerNoise("dns-orgcorp", engine.CategoryTerm)
	assert.False(t, keep, "dns-orgcorp: orgcorp unknown → NOT KEEP (D-12 guard)")
	assert.Empty(t, reason)

	// A lone known segment as a whole value still KEEPs (whole-value arm).
	keep, _ = isGazetteerNoise("dns", engine.CategoryTerm)
	assert.True(t, keep, "dns whole-value is in the protocol set → KEEP")
}

// TestPublicSLDChild covers the dot-anchored registrable-parent suppression
// (D-06/D-07): a host whose registrable parent is a public-infra SLD is
// suppressed, while an org-internal FQDN and a same-suffix-but-different parent
// are NOT.
func TestPublicSLDChild(t *testing.T) {
	suppress := []string{
		"sigs.k8s.io",
		"ghcr.io",
		"foo.apache.org",
		"bucket.s3.amazonaws.com",
		"registry.terraform.io",
	}
	for _, v := range suppress {
		assert.Truef(t, isPublicSLDChild(v),
			"%q registrable parent is a public-infra SLD → suppress", v)
	}

	keep := []string{
		"api.orgcorp.internal", // .internal is not a public suffix → recall preserved
		"notapache.org",        // dot-anchored: does NOT end in ".apache.org"
		"orgcorp.com",          // public suffix, but parent is not allowlisted
	}
	for _, v := range keep {
		assert.Falsef(t, isPublicSLDChild(v),
			"%q must NOT be suppressed (recall / dot-anchored guard)", v)
	}
}

// TestPublicSLDChild_CaseInsensitive: host comparison lowercases + trims a
// trailing dot (matches the ranking.go idiom).
func TestPublicSLDChild_CaseInsensitive(t *testing.T) {
	for _, v := range []string{"SIGS.K8S.IO", "Foo.Apache.Org", "ghcr.io."} {
		assert.Truef(t, isPublicSLDChild(v), "%q must match case/dot-insensitively", v)
	}
}

// TestPublicSLDChild_AzurePublicDomains (quick-260612-hyz FIX 1): the
// *.azure.net family endpoints (Key Vault, ACR, Azure CDN, API Management) are
// public Azure infrastructure domains whose host labels carry no org
// fingerprint — they must be suppressed like azurewebsites.net already is.
// The dot-anchored guard keeps "notazure.net" and org-internal FQDNs alive.
func TestPublicSLDChild_AzurePublicDomains(t *testing.T) {
	suppress := []string{
		"myvault.vault.azure.net",
		"myregistry.azurecr.io",
		"cdn.azureedge.net",
		"myapi.azure-api.net",
	}
	for _, v := range suppress {
		assert.Truef(t, isPublicSLDChild(v),
			"%q is a public Azure infra endpoint → suppress", v)
	}

	keep := []string{
		"notazure.net",         // dot-anchored: does NOT end in ".azure.net"
		"api.orgcorp.internal", // org-internal FQDN — recall preserved
	}
	for _, v := range keep {
		assert.Falsef(t, isPublicSLDChild(v),
			"%q must NOT be suppressed (recall / dot-anchored guard)", v)
	}
}

// TestFilterOccurrences_DotNetVendorImportsDropped (quick-260612-hyz FIX 1,
// suggest-level): an import/package-provenance .NET/NuGet vendor namespace
// (Azure.*, Newtonsoft.*, Serilog.*) is dropped by filterOccurrences via the
// vendor-prefix arm, while a proprietary org-rooted import whose first segment
// merely starts with a vendor word ("azurecorp") is RETAINED (recall).
func TestFilterOccurrences_DotNetVendorImportsDropped(t *testing.T) {
	in := []occurrence{
		mkOccProv("Azure.Identity", engine.CategoryTerm, provImport),
		mkOccProv("Newtonsoft.Json.Linq", engine.CategoryTerm, provImport),
		mkOccProv("Serilog.Sinks.Console", engine.CategoryTerm, provImport),
		// proprietary org import — must survive (segment-aligned recall guard).
		mkOccProv("azurecorp.identity", engine.CategoryTerm, provImport),
	}
	got := occValues(filterOccurrences(in, false))
	assert.False(t, got["Azure.Identity"], "Azure.Identity must be dropped (NuGet vendor root)")
	assert.False(t, got["Newtonsoft.Json.Linq"], "Newtonsoft.Json.Linq must be dropped (NuGet vendor root)")
	assert.False(t, got["Serilog.Sinks.Console"], "Serilog.Sinks.Console must be dropped (NuGet vendor root)")
	assert.True(t, got["azurecorp.identity"], "azurecorp.identity (org root) must be retained")
}
