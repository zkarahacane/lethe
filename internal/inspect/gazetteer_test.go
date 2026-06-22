package inspect

// gazetteer_test.go — Phase-25 DATA-LAYER guards (REQ-25-1, REQ-25-2, REQ-25-3).
//
// These tests assert the data contract of the noise gazetteer WITHOUT exercising
// any detector behavior (Wave 2 owns the filterOccurrences hook). They cover:
//
//   - REQ-25-1: every SPIKE-3 §4 class-1 package short-name is in the stoplist.
//   - REQ-25-2: every SPIKE-3 §4 class-3 protocol/cert abbrev + class-2 file-ext
//     token is in the matching stoplist.
//   - REQ-25-3: the four CNCF acceptance names classify via ecosystemAllow, AND
//     the license grep-gate proves gazetteer.go + NOTICE carry no banned-license
//     token (the open-core hard gate).
//   - D-12 guard: the synthetic org tokens orgcorp + xyz are absent from ALL
//     three Phase-25 stoplists, so an org acronym is never force-KEPT by the data.
//
// PRIVACY: only the synthetic guard tokens "orgcorp" and "xyz" are used (the
// phase-24 scrub convention). No real client identifier appears here.

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGazetteer_PackageRootsPresent asserts every SPIKE-3 §4 class-1 package
// short-name is a member of packageNoiseRoots (REQ-25-1).
func TestGazetteer_PackageRootsPresent(t *testing.T) {
	want := []string{
		"shutil", "glob", "pprint", "nltk", "tqdm", "boto3",
		"lombok", "slf4j", "swc", "tsc", "xterm", "golang", "gopkg",
	}
	for _, tok := range want {
		tok := tok
		t.Run(tok, func(t *testing.T) {
			_, ok := packageNoiseRoots[tok]
			assert.Truef(t, ok, "package short-name %q must be in packageNoiseRoots", tok)
		})
	}
}

// TestGazetteer_ProtocolAndFileExtPresent asserts every SPIKE-3 §4 class-3
// protocol/cert abbreviation is in protocolAbbrevRoots and every class-2
// file-extension/format token is in fileExtFormatRoots (REQ-25-2).
func TestGazetteer_ProtocolAndFileExtPresent(t *testing.T) {
	protocols := []string{"amqp", "mqtt", "mtls", "cors", "ssl", "snmp", "dns"}
	for _, tok := range protocols {
		tok := tok
		t.Run("protocol/"+tok, func(t *testing.T) {
			_, ok := protocolAbbrevRoots[tok]
			assert.Truef(t, ok, "protocol abbrev %q must be in protocolAbbrevRoots", tok)
		})
	}

	fileExts := []string{"dll", "otf", "ttf", "jwk", "jsonl"}
	for _, tok := range fileExts {
		tok := tok
		t.Run("fileext/"+tok, func(t *testing.T) {
			_, ok := fileExtFormatRoots[tok]
			assert.Truef(t, ok, "file-ext token %q must be in fileExtFormatRoots", tok)
		})
	}
}

// TestGazetteer_EcosystemExpanded asserts the four REQ-25-3 CNCF acceptance
// names are members of the expanded ecosystemAllow allowlist.
func TestGazetteer_EcosystemExpanded(t *testing.T) {
	want := []string{"argocd", "cert-manager", "cloudnative-pg", "cnpg"}
	for _, tok := range want {
		tok := tok
		t.Run(tok, func(t *testing.T) {
			_, ok := ecosystemAllow[tok]
			assert.Truef(t, ok, "CNCF name %q must be in ecosystemAllow", tok)
		})
	}
}

// bannedLicensePatterns are the share-alike / copyleft tokens that must NEVER
// appear in the shipped gazetteer source or its NOTICE provenance (REQ-25-3 hard
// gate). The two registry hostnames are matched as plain substrings; the
// short-license acronyms are word-boundary-anchored so a benign substring inside
// a larger word is not a false positive.
var bannedLicensePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)ecosyste\.ms`),
	regexp.MustCompile(`(?i)libraries\.io`),
	regexp.MustCompile(`(?i)cc-by-sa`),
	regexp.MustCompile(`(?i)\bgpl\b`),
	regexp.MustCompile(`(?i)\bagpl\b`),
}

// licenseGateFiles are the files the REQ-25-3 grep-gate scans: the gazetteer Go
// source (where the curated data lives) and the NOTICE provenance file.
var licenseGateFiles = []string{
	"gazetteer.go",
	"NOTICE",
}

// TestGazetteer_NoBannedLicense reads the bytes of internal/inspect/gazetteer.go
// and internal/inspect/NOTICE and asserts NONE of the banned-license tokens
// (ecosyste.ms / libraries.io / CC-BY-SA / GPL / AGPL) appears (REQ-25-3).
func TestGazetteer_NoBannedLicense(t *testing.T) {
	for _, file := range licenseGateFiles {
		file := file
		t.Run(file, func(t *testing.T) {
			b, err := os.ReadFile(file)
			require.NoErrorf(t, err, "reading %s for the license gate", file)
			text := string(b)
			for _, pat := range bannedLicensePatterns {
				assert.Falsef(t, pat.MatchString(text),
					"%s must not contain a banned-license token matching %q", file, pat.String())
			}
		})
	}
}

// TestGazetteer_NoOrgTokenForceKept is the D-12 falsifiable guard: the synthetic
// org tokens "orgcorp"/"xyz" (and the Phase-28 synthetic family "zorg"/"skyhaven")
// must be absent from ALL Phase-25/Phase-28 noise stoplists, so a planted org
// acronym is never force-KEPT via the data layer. Phase-28 extends the set list
// to include the new keywordStoplist (D-03) and the vendor/scope prefix-allowlist
// data (D-02), and asserts no synthetic org token is matched as a vendor prefix.
func TestGazetteer_NoOrgTokenForceKept(t *testing.T) {
	orgTokens := []string{"orgcorp", "xyz", "zorg", "skyhaven"}
	sets := map[string]map[string]struct{}{
		"packageNoiseRoots":   packageNoiseRoots,
		"protocolAbbrevRoots": protocolAbbrevRoots,
		"fileExtFormatRoots":  fileExtFormatRoots,
		// Phase-28 D-03: the new language-keyword/builtin stoplist.
		"keywordStoplist": keywordStoplist,
		// quick-260612-hyz FIX 2c: the Azure CAF resource-abbreviation set.
		"cafAbbrevRoots": cafAbbrevRoots,
	}
	for _, tok := range orgTokens {
		for name, set := range sets {
			tok, name, set := tok, name, set
			t.Run(tok+"/"+name, func(t *testing.T) {
				_, ok := set[strings.ToLower(tok)]
				assert.Falsef(t, ok,
					"org token %q must NOT be in %s (would force-KEEP an org acronym)", tok, name)
			})
		}
		// Phase-28 D-02: a synthetic org token must NOT match the vendor/scope
		// prefix-allowlist either (a prefix match would auto-KEEP an org import).
		tok := tok
		t.Run(tok+"/vendorPrefix", func(t *testing.T) {
			assert.Falsef(t, matchesVendorPrefix(strings.ToLower(tok)),
				"org token %q must NOT match the vendor/scope prefix-allowlist", tok)
		})
	}
}

// TestGazetteer_KeywordStoplist asserts the Phase-28 D-03 language-keyword /
// builtin stoplist is reachable through the single lookupGazetteerSet chokepoint
// and returns the dedicated keyword reason class. A curated sample of cross-stack
// keywords/builtins (string/int/var/func/class/return/if/for/bool/void/...) must
// match; a synthetic org token must NOT.
func TestGazetteer_KeywordStoplist(t *testing.T) {
	// Every curated keyword/builtin must be MATCHED (dropped) by the chokepoint —
	// the exact reason class may resolve to an earlier set for a token that
	// legitimately overlaps one (e.g. "class" is also the .class file-ext token,
	// "int" is also an ecosystem token); the contract is that it is noise, dropped.
	keywords := []string{
		"string", "int", "var", "func", "class", "return", "if", "for",
		"bool", "void", "null", "new", "const", "let", "def", "import", "package",
	}
	for _, kw := range keywords {
		kw := kw
		t.Run("matched/"+kw, func(t *testing.T) {
			ok, _ := lookupGazetteerSet(kw)
			assert.Truef(t, ok, "keyword %q must be matched (dropped) by lookupGazetteerSet", kw)
		})
	}

	// Keywords that do NOT overlap any pre-existing gazetteer set must resolve to
	// the dedicated keyword reason class (proves the new wiring is the matcher).
	keywordOnly := []string{"string", "var", "func", "return", "if", "for", "bool", "void"}
	for _, kw := range keywordOnly {
		kw := kw
		t.Run("reason/"+kw, func(t *testing.T) {
			_, ok := keywordStoplist[kw]
			require.Truef(t, ok, "%q must be a member of keywordStoplist", kw)
			ok2, reason := lookupGazetteerSet(kw)
			require.True(t, ok2)
			assert.Equalf(t, noiseReasonKeyword, reason,
				"keyword %q must resolve to the keyword reason class", kw)
		})
	}

	// A synthetic org token is NOT a keyword and must not match.
	ok, _ := lookupGazetteerSet("orgcorp")
	assert.False(t, ok, "synthetic org token orgcorp must NOT match lookupGazetteerSet")
}

// TestGazetteer_VendorPrefixAllowlist asserts the Phase-28 D-02 vendor/scope
// prefix-allowlist matches a PREFIX of the first segment(s) of an ecosystem
// import (microsoft.*/system.*/org.apache.*/@angular/*/django.*) while NOT
// matching a proprietary import that carries an org tail (com.orgcorp.billing —
// the "com" first segment is generic, the org signal lives in the tail and must
// survive). This is deliberately distinct from the all-segments isGazetteerNoise
// rule (recall safety, T-28A-03).
func TestGazetteer_VendorPrefixAllowlist(t *testing.T) {
	ecosystem := []string{
		"microsoft.extensions.logging",
		"system.collections.generic",
		"org.apache.commons.lang3",
		"@angular/core",
		"django.db.models",
	}
	for _, imp := range ecosystem {
		imp := imp
		t.Run("ecosystem/"+imp, func(t *testing.T) {
			assert.Truef(t, matchesVendorPrefix(imp),
				"ecosystem import %q must match the vendor/scope prefix-allowlist", imp)
		})
	}

	proprietary := []string{
		"com.orgcorp.billing",
		"orgcorp.billing.service",
		"net.zorg.internal",
	}
	for _, imp := range proprietary {
		imp := imp
		t.Run("proprietary/"+imp, func(t *testing.T) {
			assert.Falsef(t, matchesVendorPrefix(imp),
				"proprietary import %q (org tail) must NOT match the prefix-allowlist", imp)
		})
	}
}

// TestGazetteer_CAFAbbrevRoots (quick-260612-hyz FIX 2c): the Azure CAF
// resource abbreviations (public Microsoft Cloud Adoption Framework
// naming-convention facts) are reachable through the single lookupGazetteerSet
// chokepoint. CAF-only tokens resolve to the dedicated noiseReasonCAF class;
// tokens that legitimately overlap an earlier set (func/log/aks/acr/pip) are
// still matched (the contract is: noise, dropped).
func TestGazetteer_CAFAbbrevRoots(t *testing.T) {
	matched := []string{
		"rg", "kv", "vnet", "snet", "nsg", "udr", "pep", "pip", "ampls",
		"vmss", "agw", "vgw", "lgw", "func", "log", "aks", "acr",
	}
	for _, tok := range matched {
		tok := tok
		t.Run("matched/"+tok, func(t *testing.T) {
			ok, reason := lookupGazetteerSet(tok)
			assert.Truef(t, ok, "CAF abbreviation %q must be matched by lookupGazetteerSet", tok)
			assert.NotEmpty(t, reason)
		})
	}

	// CAF-only tokens (no overlap with any earlier set) resolve to the CAF reason.
	cafOnly := []string{"vnet", "snet", "nsg", "pep", "udr", "ampls", "vmss", "agw", "vgw", "lgw"}
	for _, tok := range cafOnly {
		tok := tok
		t.Run("reason/"+tok, func(t *testing.T) {
			_, ok := cafAbbrevRoots[tok]
			require.Truef(t, ok, "%q must be a member of cafAbbrevRoots", tok)
			ok2, reason := lookupGazetteerSet(tok)
			require.True(t, ok2)
			assert.Equalf(t, noiseReasonCAF, reason,
				"CAF abbreviation %q must resolve to the CAF reason class", tok)
		})
	}

	// A synthetic org token must not match.
	ok, _ := lookupGazetteerSet("zorg")
	assert.False(t, ok, "synthetic org token zorg must NOT match lookupGazetteerSet")
}

// TestGazetteer_VendorPrefixDotNet (quick-260612-hyz FIX 1) closes the .NET /
// NuGet vendor-root gap: the common NuGet ecosystem namespaces (Azure.*,
// Newtonsoft.*, Serilog.*, StackExchange.*, ...) must match the vendor/scope
// prefix-allowlist so they are dropped at suggest AND refused at freeze. The
// match stays SEGMENT-ALIGNED: a proprietary first segment that merely STARTS
// with a vendor word ("azurecorp") must NOT match (recall safety, T-Q12-02).
func TestGazetteer_VendorPrefixDotNet(t *testing.T) {
	ecosystem := []string{
		"azure.identity",
		"Azure.Identity", // case-insensitive
		"newtonsoft.json.linq",
		"serilog.sinks.console",
		"stackexchange.redis",
		// no regression on the existing .NET roots
		"microsoft.extensions.logging",
		"system.text.json",
	}
	for _, imp := range ecosystem {
		imp := imp
		t.Run("ecosystem/"+imp, func(t *testing.T) {
			assert.Truef(t, matchesVendorPrefix(imp),
				".NET/NuGet vendor namespace %q must match the prefix-allowlist", imp)
		})
	}

	proprietary := []string{
		"com.orgcorp.billing", // org tail — recall guard unchanged
		"azurecorp.identity",  // segment-aligned: "azurecorp" != "azure"
	}
	for _, imp := range proprietary {
		imp := imp
		t.Run("proprietary/"+imp, func(t *testing.T) {
			assert.Falsef(t, matchesVendorPrefix(imp),
				"proprietary import %q must NOT match the prefix-allowlist (recall)", imp)
		})
	}
}
