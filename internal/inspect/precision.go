// Package inspect — precision.go
//
// Detection-precision filters applied to engine occurrences BEFORE aggregation.
// The engine detector is intentionally broad (it is the same code path the
// runtime substitution uses), so the advisory inspect layer adds a conservative
// post-detect filter that drops obvious false positives surfaced by the GitOps
// stress test. Dropping an occurrence here means it never becomes a candidate,
// is never clustered, and is never suggested — it is passed through verbatim.
//
// Two filters live here:
//
//  1. Build-artifact namespaces (Task 2): the `-dev`/`-test` env-suffix
//     heuristic mis-classifies Debian/apt package names and Dockerfile build
//     artifacts (libc6-dev, grpc-dev, musl-dev, 0-dev, build-test, …) as K8s
//     namespaces. These are dropped so they are never auto-approved.
//
//  2. Well-known system FQDNs (Task 3): the `.internal` FQDN rule is too broad
//     and matches documented, non-secret system hostnames (host.docker.internal,
//     metadata.google.internal). These are passed through unchanged.
//
// Both filters are deliberately CONSERVATIVE: they must never demote a real
// infrastructure identifier. The guard tests (TestPrecision_KnownGoodNamespaces,
// TestPrecision_WellKnownHostsAllowlist) pin the conservative boundary.
//
// Phase 25 (auto-KEEP / noise suppression): filterOccurrences additionally drops
// generic ecosystem/public noise — gazetteer-noise CategoryTerm/CategoryFQDN
// values (noisekeep.go::isGazetteerNoise), CategoryFQDN labels under a public-
// infra SLD (isPublicSLDChild), and RFC-2606/localhost/example.* documentation
// endpoints (ranking.go::isPublicDocDomain). This branch is gated on
// Options.DisableNoiseGazetteer (default false = gazetteer ON); when disabled the
// filter is byte-identical to phase 24. Recall-safe: the gazetteer requires all
// segments known and the SLD match is dot-anchored, so org tokens / org-internal
// FQDNs are never dropped here (decisions D-03/D-05/D-06/D-07/D-11/D-12).
package inspect

import (
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// wellKnownSystemHosts is the allowlist of documented, non-secret system
// hostnames that the `.internal` FQDN detector matches but which carry no
// internal-architecture signal and must NOT be substituted.
//
// Entries (lowercased, exact-match):
//   - host.docker.internal      — Docker Desktop host-loopback alias (stable,
//     documented, identical on every Docker install — leaks nothing).
//   - gateway.docker.internal   — Docker host gateway alias (same rationale).
//   - metadata.google.internal  — GCP instance metadata endpoint (a public,
//     documented constant; identical on every GCE/GKE VM — leaks nothing).
//
// This is intentionally a SMALL, exact-match allowlist of globally-constant
// system aliases — not a heuristic. Adding an entry here is a deliberate choice
// that the value is a documented constant present on every host of its kind.
var wellKnownSystemHosts = map[string]struct{}{
	"host.docker.internal":     {},
	"gateway.docker.internal":  {},
	"metadata.google.internal": {},
}

// isWellKnownSystemHost reports whether value is a documented, non-secret system
// hostname that must be passed through (NOT substituted). Comparison is
// case-insensitive to match the engine's case-insensitive internal-TLD handling.
func isWellKnownSystemHost(value string) bool {
	_, ok := wellKnownSystemHosts[strings.ToLower(value)]
	return ok
}

// aptDevSuffixes are the env-suffix tails the build-artifact heuristic guards.
// A namespace value ending in one of these is a candidate for build-artifact
// demotion (it is the suffix the engine's `-dev`/`-test` rule keyed on).
var aptDevSuffixes = []string{"-dev", "-test"}

// debianDevLibPrefixes are root prefixes that, combined with a `-dev` suffix,
// are almost certainly Debian/apt development packages rather than namespaces.
// "lib" is the canonical Debian development-package prefix (libc6-dev,
// libprotobuf-dev, libssl-dev, …).
var debianDevLibPrefixes = []string{"lib"}

// knownAptPackageRoots is a small set of well-known toolchain/library package
// roots that appear as `<root>-dev` apt packages in Dockerfiles. These are not
// "lib*"-prefixed but are unambiguous package names, never K8s namespaces.
//
// Conservative by design: only obvious, globally-recognizable dev-package roots
// are listed. A real namespace would not be named after one of these toolchain
// libraries with a bare `-dev` suffix.
var knownAptPackageRoots = map[string]struct{}{
	"grpc":     {},
	"musl":     {},
	"protobuf": {},
	"openssl":  {},
	"ssl":      {},
	"zlib":     {},
	"ncurses":  {},
	"pcre":     {},
	"pcre2":    {},
	"curl":     {},
	"sqlite":   {},
	"sqlite3":  {},
	"krb5":     {},
	"ffi":      {},
	"xml2":     {},
	"yaml":     {},
	"gmp":      {},
}

// knownBuildArtifactNamespaces is a small set of full namespace VALUES that are
// Dockerfile/CI build-stage or build-target artifacts rather than K8s
// namespaces (surfaced verbatim by the otel/demo stress test).
//
// These are exact full-value matches (not roots) because the tokens are generic
// English words ("build", "safe", "regex") that must NOT be demoted in other
// combinations — only the specific build-artifact value is dropped.
var knownBuildArtifactNamespaces = map[string]struct{}{
	"build-test":      {}, // Docker/CI build stage name
	"safe-regex-test": {}, // npm package devDependency build/test artifact
}

// namespaceLooksLikeBuildArtifact reports whether a CategoryNamespace value is
// almost certainly a Debian/apt package name or a Dockerfile/CI build artifact
// rather than a real Kubernetes namespace. Such values are dropped from the
// candidate set (Task 2) so they are never auto-approved as namespaces.
//
// The predicate is deliberately CONSERVATIVE — it must not demote real
// namespaces. It demotes ONLY:
//
//   - Exact known build-artifact values (build-test, safe-regex-test).
//   - "lib*-dev" Debian development packages (libc6-dev, libprotobuf-dev, …).
//   - Known toolchain "<root>-dev" apt packages (grpc-dev, musl-dev, …).
//   - Purely-numeric roots before a `-dev`/`-test` suffix (0-dev) — a namespace
//     never has an empty/numeric identifying root.
//
// Real namespaces such as payment-service-prod, acme-staging,
// microservices-demo-staging, and ext-dns-test are NOT matched because:
//   - their suffix is not `-dev`/`-test` (the `-prod`/`-staging` cases), or
//   - their root is not lib*-prefixed, not a known apt package, and not numeric
//     (ext-dns-test: root "ext" → not demoted).
func namespaceLooksLikeBuildArtifact(value string) bool {
	v := strings.ToLower(value)

	// 1. Exact known build-artifact values.
	if _, ok := knownBuildArtifactNamespaces[v]; ok {
		return true
	}

	// Only the `-dev`/`-test` env-suffix family is at risk; `-prod`/`-staging`/
	// `-qa`/`-uat`/`-preprod` namespaces are never apt/Dockerfile artifacts, so
	// leave them untouched (protects payment-service-prod, acme-staging, …).
	suffix := ""
	for _, s := range aptDevSuffixes {
		if strings.HasSuffix(v, s) {
			suffix = s
			break
		}
	}
	if suffix == "" {
		return false
	}

	// root is the portion before the env suffix (e.g. "libc6" in "libc6-dev",
	// "grpc" in "grpc-dev", "0" in "0-dev", "ext-dns" in "ext-dns-test").
	root := strings.TrimSuffix(v, suffix)
	if root == "" {
		return false
	}

	// 2. Purely-numeric root before a -dev/-test suffix (e.g. "0-dev"): a real
	//    namespace always has a textual identifying root, never a bare number.
	if isNumericOnly(root) {
		return true
	}

	// 3. Debian "lib*-dev" development packages (libc6-dev, libprotobuf-dev, …).
	//    Restricted to the `-dev` suffix: "lib...-test" is far less canonical and
	//    we stay conservative.
	if suffix == "-dev" {
		for _, p := range debianDevLibPrefixes {
			if strings.HasPrefix(root, p) && len(root) > len(p) {
				return true
			}
		}
	}

	// 4. Known toolchain "<root>-dev" apt packages (grpc-dev, musl-dev, …).
	//    The root must be a SINGLE token (no '-'): "ext-dns" is a two-token root
	//    and must not be demoted even if one part collides with a package name.
	if suffix == "-dev" && !strings.Contains(root, "-") {
		if _, ok := knownAptPackageRoots[root]; ok {
			return true
		}
	}

	return false
}

// filterOccurrences applies the precision filters to a flat slice of
// occurrences, dropping those that are almost certainly false positives or
// generic ecosystem/public noise. The returned slice preserves input order for
// the survivors. The filter is pure and deterministic.
//
// Phase-24 drops (ALWAYS applied, byte-identical regardless of the toggle):
//   - CategoryNamespace values for which namespaceLooksLikeBuildArtifact is true.
//   - CategoryFQDN values that are well-known system hosts (passthrough).
//
// Phase-25 drops (auto-KEEP / noise suppression — applied ONLY when
// disableGazetteer is false; the default). These DROP a candidate so it never
// aggregates/clusters/surfaces (the SPEC definition of auto-KEEP):
//   - CategoryTerm values that are gazetteer noise (isGazetteerNoise).
//   - CategoryFQDN values that are gazetteer noise (dotted file-ext-ish terms),
//     whose registrable parent is a public-infra SLD (isPublicSLDChild), or that
//     are RFC-2606/localhost/example.* documentation endpoints (isPublicDocDomain).
//
// When disableGazetteer is true the Phase-25 branch is short-circuited and the
// behaviour is byte-identical to phase 24 (the baseline TestPrecisionNoiseRatio
// off-state). Recall safety: isGazetteerNoise requires ALL segments known and
// isPublicSLDChild is dot-anchored, so an org token / org-internal FQDN
// (orgcorp, api.orgcorp.internal) is never dropped here.
func filterOccurrences(occs []occurrence, disableGazetteer bool) []occurrence {
	if len(occs) == 0 {
		return occs
	}
	out := occs[:0:0] // fresh backing array; preserve order
	for _, o := range occs {
		switch o.Category {
		case engine.CategoryNamespace:
			if namespaceLooksLikeBuildArtifact(o.Value) {
				continue
			}
		case engine.CategoryTerm:
			// Phase-25 auto-KEEP: drop gazetteer-noise terms (package short-names,
			// protocol/cert abbreviations, file-ext/format tokens) so they never
			// aggregate. Gated on the toggle; an unknown org token survives.
			if !disableGazetteer {
				if keep, _ := isGazetteerNoise(o.Value, o.Category); keep {
					continue
				}
				// Phase-28 D-03 (SUGG-03): drop language-keyword/builtin stoplist
				// members explicitly. The keyword set is also reachable through the
				// isGazetteerNoise whole-value arm above (Task 1 wired it into
				// lookupGazetteerSet), but this explicit drop documents the D-03
				// intent at the canonical CategoryTerm drop point and is robust to
				// any future reordering of the gazetteer sets. A keyword carries no
				// org fingerprint and must never surface in the review queue.
				if keep, reason := lookupGazetteerSet(strings.ToLower(o.Value)); keep && reason == noiseReasonKeyword {
					continue
				}
				// Phase-28 D-01 (SUGG-02): consult provenance — an import/package-
				// derived dotted path that the vendor/scope prefix-allowlist COVERS
				// is an ecosystem/framework import (microsoft.*/system.*/org.apache.*/
				// @angular/*/django.*) and is DROPPED (ecosystem KEEP). A path NOT
				// covered (com.orgcorp.billing — the org signal lives in the tail) is
				// KEPT: the smaller recall-safe surface is to simply not drop it (this
				// layer has no Confidence/Checked to force-low — those are minted
				// downstream by aggregate). We read provenance and consult the PREFIX
				// rule directly — we do NOT re-derive import shape here (D-01 explicit
				// anti-pattern: no decomposePath re-call). The prefix rule is distinct
				// from the all-segments isGazetteerNoise above (D-02 / T-28A-03).
				if o.provenance == provImport || o.provenance == provPackage {
					if matchesVendorPrefix(o.Value) {
						continue
					}
				}
			}
		case engine.CategoryFQDN:
			// Phase-24 well-known-host passthrough (always applied).
			if isWellKnownSystemHost(o.Value) {
				continue
			}
			// Phase-25 auto-KEEP / public-SLD suppression (gated on the toggle):
			//   - public-infra SLD child (sigs.k8s.io, ghcr.io, *.apache.org, …),
			//   - RFC-2606/localhost/example.* documentation endpoint with no org
			//     SLD (isPublicDocEndpoint — orgcorp.example survives, recall),
			//   - gazetteer noise (a dotted file-ext-ish term).
			// Dot-anchored / all-segments-known, so api.orgcorp.internal survives.
			if !disableGazetteer {
				if isPublicSLDChild(o.Value) || isPublicDocEndpoint(o.Value) {
					continue
				}
				if keep, _ := isGazetteerNoise(o.Value, o.Category); keep {
					continue
				}
			}
		}
		out = append(out, o)
	}
	return out
}
