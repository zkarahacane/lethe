// Package inspect — noisekeep.go
//
// Phase-25 auto-KEEP / noise-suppression PREDICATE (decision D-03). This file is
// the WIRING-layer matcher consumed by precision.go::filterOccurrences — the
// canonical Stage-1b candidate-drop point. A value matched here is generic
// ecosystem/public noise (a language package short-name, a protocol abbreviation,
// a file-extension token, or a label under a public-infra domain): it carries no
// org fingerprint, so the review queue DROPS it. Dropping a candidate at Stage 1b
// means it never aggregates, never clusters, never surfaces — exactly the SPEC
// definition of auto-KEEP ("removes a candidate from the review queue, never
// writes a mapping").
//
// This file holds three things, all read-only / deterministic / stdlib-only:
//
//  1. isGazetteerNoise — the two-granularity matcher (D-11/D-12) over the Wave-1
//     gazetteer sets (gazetteer.go): whole-value exact, then per-segment where
//     EVERY tokenizer segment is gazetteer-or-numeric.
//
//  2. publicDomainSLDs + isPublicSLDChild — a SEPARATE public-infra SLD allowlist
//     (D-06, distinct from codeextract.go::publicSuffixes) with the dot-anchored
//     registrable-parent suppression idiom copied from ranking.go (D-07).
//
//  3. (RFC-2606/localhost/example.* auto-KEEP reuses the EXISTING
//     ranking.go::isPublicDocDomain — NOT duplicated here, D-05.)
//
// # Recall safety (decisions D-11 / D-12, threats T-25-05 / T-25-06)
//
// The per-segment arm requires ALL non-numeric segments to be known (the
// nsclassify.go "every-segment-known else AMBIGUOUS" rule). A single unknown
// org segment → NOT noise. This is the recall backstop: a known short token
// ("dns") can never KEEP a value that also carries an unknown org token
// ("dns-orgcorp" → orgcorp unknown → NOT KEEP). The public-SLD idiom is
// dot-anchored (host == s || HasSuffix(host, "."+s)), so "notapache.org" is
// rejected and ".internal" (not a public suffix) leaves "api.orgcorp.internal"
// untouched. Falsifiable guards (orgcorp / xyz) live in noisekeep_test.go.
//
// # Leak guard (T-25-07-style, mirrors nsclassify.go:41)
//
// The reason strings returned by isGazetteerNoise name the CLASS only
// ("gazetteer:package", "gazetteer:all-segments"), never the raw value.
package inspect

import (
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// noiseClass labels the gazetteer set a value matched, for explainability. It is
// part of the reason string and references the CLASS only (never a raw value).
const (
	noiseReasonPackage     = "gazetteer:package"
	noiseReasonProtocol    = "gazetteer:protocol"
	noiseReasonFileExt     = "gazetteer:file-ext"
	noiseReasonAllSegments = "gazetteer:all-segments"
	// Phase-28 (D-03): a curated language-keyword/builtin token (string, int,
	// var, func, class, …) — a public language fact, never an org fingerprint.
	noiseReasonKeyword = "gazetteer:keyword"
	// Phase-28 (D-02): a universally-public code/runtime root (codeNoiseRoots)
	// or a CNCF/cloud/SDK ecosystem allowlist token (ecosystemAllow) — these
	// existing tables were NEVER read by lookupGazetteerSet before Phase-28
	// (the diagnosis gap); folding them in here closes suggestion-drop +
	// freeze-guard + bare-root eligibility through the single chokepoint.
	noiseReasonCodeRoot  = "gazetteer:code-root"
	noiseReasonEcosystem = "gazetteer:ecosystem"
	// quick-260612-hyz FIX 2c: an Azure CAF resource-type abbreviation
	// (rg, vnet, snet, nsg, pep, …) — public Microsoft naming-convention
	// vocabulary, never an org fingerprint.
	noiseReasonCAF = "gazetteer:caf"
)

// lookupGazetteerSet reports whether a lowercased token is a member of any of
// the three Wave-1 gazetteer sets (gazetteer.go), returning the class reason for
// the first matching set. Membership lookups are independent — an overlapping
// token (e.g. "json" lives in more than one set) resolves to the first set in a
// fixed order, which is deterministic. Pure membership; no mutation.
func lookupGazetteerSet(lt string) (bool, string) {
	if _, ok := packageNoiseRoots[lt]; ok {
		return true, noiseReasonPackage
	}
	if _, ok := protocolAbbrevRoots[lt]; ok {
		return true, noiseReasonProtocol
	}
	if _, ok := fileExtFormatRoots[lt]; ok {
		return true, noiseReasonFileExt
	}
	// Phase-28 D-03: the curated language-keyword/builtin stoplist (gazetteer.go).
	// A whole-token keyword (string/int/var/func/class/…) is a public language
	// fact, never an org fingerprint — drop it from the review queue (SUGG-03).
	if _, ok := keywordStoplist[lt]; ok {
		return true, noiseReasonKeyword
	}
	// Phase-28 D-02 (diagnosis: lookupGazetteerSet "never reads codeNoiseRoots /
	// ecosystemAllow" today). Fold both existing whole-token tables in HERE so the
	// single chokepoint reaches suggestion-drop, the freeze guard, and bare-root
	// eligibility together. codeNoiseRoots = universally-public language/runtime
	// roots; ecosystemAllow = CNCF/cloud/SDK well-known names. NOTE: this is a
	// WHOLE-TOKEN membership check — the PREFIX-of-first-segment vendor allowlist
	// (matchesVendorPrefix) is deliberately a different shape and is NOT consulted
	// here (D-02 anti-collision).
	if _, ok := codeNoiseRoots[lt]; ok {
		return true, noiseReasonCodeRoot
	}
	if _, ok := ecosystemAllow[lt]; ok {
		return true, noiseReasonEcosystem
	}
	// quick-260612-hyz FIX 2c: the Azure CAF resource-abbreviation set
	// (gazetteer.go). Placed after the existing sets so overlapping tokens
	// (func/log/aks/acr/pip) keep their established reason class.
	if _, ok := cafAbbrevRoots[lt]; ok {
		return true, noiseReasonCAF
	}
	return false, ""
}

// matchesVendorPrefix reports whether dotted (or @scoped) is an ecosystem/
// framework import whose FIRST SEGMENT(S) are a known vendor/framework/scope
// prefix on vendorPrefixAllowlist (Phase-28 D-02). This is a PREFIX-OF-FIRST-
// SEGMENT rule, NOT a whole-token membership check and NOT the all-segments
// isGazetteerNoise rule:
//
//   - "microsoft.extensions.logging"  → matches "microsoft"         → true
//   - "system.collections.generic"    → matches "system"            → true
//   - "org.apache.commons.lang3"      → matches "org.apache" (dotted)→ true
//   - "@angular/core"                 → matches "@angular" scope     → true
//   - "django.db.models"              → matches "django"            → true
//   - "com.orgcorp.billing"           → "com" alone is NOT a listed prefix; the
//     org tail "orgcorp" must survive → false (recall safety, D-02 / T-28A-03)
//
// Matching is SEGMENT-ALIGNED: a multi-segment prefix entry ("org.apache") must
// match the leading segments of value exactly ("org" then "apache"), never as a
// raw substring (so "org.apacheorg.x" or a tail occurrence does NOT match). A
// single-segment entry matches only the first segment of value. An npm scope
// entry ("@angular") matches the leading "@angular" path component.
//
// Pure and deterministic (lowercasing + segment compare). No regexp, no mutation.
func matchesVendorPrefix(value string) bool {
	lv := strings.ToLower(strings.TrimSpace(value))
	if lv == "" {
		return false
	}

	// npm scope form: @scope/pkg — compare the leading "@scope" path component.
	if strings.HasPrefix(lv, "@") {
		scope := lv
		if i := strings.IndexByte(lv, '/'); i >= 0 {
			scope = lv[:i]
		}
		for _, segs := range vendorPrefixAllowlistLower {
			if len(segs) == 1 && segs[0] == scope {
				return true
			}
		}
		return false
	}

	// Dotted / host-style form: split on '.' and compare a prefix run of segments.
	// Path component (npm-style slashed import) collapses to its first segment for
	// the dotted compare (e.g. "django.db.models" → ["django","db","models"]).
	valSegs := strings.Split(lv, ".")
	for _, segs := range vendorPrefixAllowlistLower {
		if len(segs) == 0 || len(segs) > len(valSegs) {
			continue
		}
		match := true
		for i, seg := range segs {
			if valSegs[i] != seg {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// isGazetteerNoise reports whether value is generic ecosystem noise (a package
// short-name, a protocol/cert abbreviation, or a file-extension/format token)
// that the review queue should auto-KEEP (drop). It returns (true, reason) on a
// match — the reason names the matched CLASS only, never the raw value — and
// (false, "") otherwise.
//
// Two-granularity match, in order (decision D-11):
//
//  1. WHOLE-VALUE EXACT: the lowercased value is a member of any gazetteer set.
//  2. PER-SEGMENT: otherwise, Tokenize(value, cat) and apply the nsclassify
//     "every-segment-known else AMBIGUOUS" rule (nsclassify.go:104-114) — KEEP
//     only if EVERY non-empty, non-numeric token is a member of a gazetteer set.
//     A single unknown segment → (false, "").
//
// D-12 short-token guard: because the per-segment arm requires ALL segments to
// be known, a known short token cannot KEEP a value that also carries an unknown
// org token. "dns-orgcorp" → dns known, orgcorp unknown → not all-known → NOT
// KEEP. A lone "dns" whole-value still KEEPs via the whole-value arm.
//
// isGazetteerNoise is pure and deterministic (membership lookups + Tokenize).
func isGazetteerNoise(value string, cat engine.Category) (bool, string) {
	lv := strings.ToLower(strings.TrimSpace(value))
	if lv == "" {
		return false, ""
	}

	// 1. Whole-value exact match against any gazetteer set.
	if ok, reason := lookupGazetteerSet(lv); ok {
		return true, reason
	}

	// 2. Per-segment: KEEP only if EVERY non-numeric, non-empty token is known.
	//    Use the package Tokenize so match-time segmentation equals
	//    substitution-time (D-11). A value with no inspectable segments (no
	//    non-numeric tokens) does NOT KEEP — it would have matched the
	//    whole-value arm above if it were a known atom.
	shape := Tokenize(lv, cat)
	sawKnownSegment := false
	for _, tok := range shape.Tokens {
		t := strings.ToLower(tok.Text)
		if t == "" || tok.IsNumeric {
			continue
		}
		ok, _ := lookupGazetteerSet(t)
		if !ok {
			// A single unknown org segment → not all-segments-known → NOT KEEP.
			return false, ""
		}
		sawKnownSegment = true
	}
	if sawKnownSegment {
		return true, noiseReasonAllSegments
	}
	return false, ""
}

// isPublicDocEndpoint reports whether host is an RFC-2606 / RFC-6761 reserved
// documentation/test endpoint that carries NO org fingerprint and should be
// auto-KEPT (dropped from the review queue, REQ-25-5 / decision D-05). It builds
// on the existing ranking.go::isPublicDocDomain but adds a RECALL GUARD so a real
// org domain whose TLD-portion happens to be a reserved label is NOT dropped:
//
//   - gpu01.example.com  → drop (org-SLD slot is "example", a doc decoy → bare).
//   - example.com        → drop (bare public-suffix host, no org SLD).
//   - localhost          → drop (RFC-6761 special-use name, no registrable parent).
//   - service.test       → drop (reserved .test, no registrable parent).
//   - orgcorp.example    → KEEP (real org SLD "orgcorp" left of the bare RFC-2606
//     "example" SLD-as-TLD → not bare → carries org signal).
//
// The guard is: a doc-domain is auto-KEPT only when it has NO extractable
// registrable parent (stripPublicSuffix yields an empty suffix → a bare
// reserved name like localhost/service.test) OR it is a bare public-suffix host
// whose org-SLD slot is itself a public/noise token (isBarePublicSuffixHost). A
// doc-domain with a genuine org SLD (orgcorp.example, acmecorp.example) is NOT a
// noise endpoint — it surfaces for review (recall preserved, threat T-25-06).
//
// stdlib only; pure; reuses ranking.go helpers (no duplicated suffix tables).
func isPublicDocEndpoint(host string) bool {
	if !isPublicDocDomain(host) {
		return false
	}
	suffix, _ := stripPublicSuffix(host)
	if suffix == "" {
		// No registrable public suffix: a bare RFC-6761 reserved name
		// (localhost) or a reserved-label host (service.test) → no org SLD.
		return true
	}
	// Has a public suffix: drop ONLY if the org-SLD slot carries no org
	// fingerprint (bare public-suffix host). orgcorp.example is NOT bare → KEEP.
	return isBarePublicSuffixHost(host)
}

// publicDomainSLDs is the Phase-25 public-INFRASTRUCTURE SLD allowlist
// (decision D-06): registrable-domain + wildcard entries for public-facing
// infra/registry/cloud domains whose host LABELS carry no org fingerprint. A
// CategoryFQDN occurrence whose registrable parent is on this list is suppressed
// from the review queue (the host is a public infra address, e.g. a public
// container registry, a published K8s SIG domain, an object-store endpoint).
//
// This is a SEPARATE list from codeextract.go::publicSuffixes (D-06): that list
// is an eTLD table meaning "where the registrable boundary is" (consumed by
// isHostish / stripPublicSuffix / isBarePublicSuffixHost). Conflating the two
// would corrupt SLD extraction. These entries are full registrable domains
// (NOT eTLDs).
//
// Matching is dot-anchored (isPublicSLDChild), which inherently handles
// wildcards: "foo.apache.org" ends in ".apache.org" and matches; "notapache.org"
// does NOT. ".internal" is NOT a public suffix, so an org FQDN such as
// "api.orgcorp.internal" is never suppressed (recall preserved, D-07).
//
// Provenance: public infrastructure / registry domain facts (see NOTICE).
var publicDomainSLDs = []string{
	// --- Kubernetes / CNCF public domains ---
	"k8s.io", "sigs.k8s.io", "kubernetes.io",
	// --- public container / package registries ---
	"ghcr.io", "docker.io", "docker.com", "quay.io", "gcr.io", "pkg.dev",
	"registry.k8s.io", "npmjs.com", "npmjs.org", "pypi.org", "rubygems.org",
	"crates.io", "nuget.org", "packagist.org",
	// --- public foundation / project domains ---
	"apache.org", "golang.org", "go.dev", "gnu.org", "mozilla.org",
	"eclipse.org", "jenkins.io", "hashicorp.com", "terraform.io",
	// --- public cloud / vendor infra domains ---
	"microsoft.com", "windows.net", "azure.com", "azurewebsites.net",
	// *.azure.net-family endpoints (Key Vault, ACR, Azure CDN, API Management)
	// are public Azure infra whose host labels carry no org fingerprint
	// (quick-260612-hyz FIX 1) — same dot-anchored matching as azurewebsites.net.
	"azure.net", "azurecr.io", "azureedge.net", "azure-api.net",
	"amazonaws.com", "cloudfront.net", "googleapis.com", "gstatic.com",
	"cloudflare.com", "github.com", "githubusercontent.com", "gitlab.com",
	// --- generic public service / doc domains ---
	"letsencrypt.org", "readthedocs.io", "readthedocs.org",
}

// publicDomainSLDsLower is the lowercased copy used by isPublicSLDChild. Built
// once at init so the matcher does not lowercase the table on every call.
var publicDomainSLDsLower = func() []string {
	out := make([]string, len(publicDomainSLDs))
	for i, s := range publicDomainSLDs {
		out[i] = strings.ToLower(s)
	}
	return out
}()

// isPublicSLDChild reports whether host is, or is a label under, a public-infra
// registrable domain on publicDomainSLDs. It copies the ranking.go dot-anchored
// suffix idiom verbatim (host == s || strings.HasSuffix(host, "."+s)) so the
// match is anchored at a label boundary — "foo.apache.org" matches "apache.org"
// but "notapache.org" does NOT.
//
// stdlib only — NO regexp, NO glob-style wildcard matcher (D-07). The host is
// lowercased and a single trailing dot is trimmed (matching isPublicDocDomain).
//
// An org-internal FQDN (api.orgcorp.internal) is never matched because no
// allowlist entry ends in ".internal" and ".internal" is not a public suffix —
// recall is preserved (T-25-06).
func isPublicSLDChild(host string) bool {
	lh := strings.ToLower(strings.TrimSuffix(host, "."))
	if lh == "" {
		return false
	}
	for _, s := range publicDomainSLDsLower {
		if lh == s || strings.HasSuffix(lh, "."+s) {
			return true
		}
	}
	return false
}
