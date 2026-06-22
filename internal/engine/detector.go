// Package engine — detector.go contains the 4 infrastructure pattern detectors,
// the embedded allowlist filter (DET-05), and the longest-match-first deduplicator
// (DET-06). All package-level regexps are compiled once at init time — goroutine-safe
// after init. Per-engine extensions (Phase 3 D-05/D-06) compose with the package
// defaults at engine construction time; see PatternSet below.
package engine

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/zkarahacane/lethe/internal/types"
)

// defaultFQDNTLDs is the locked Phase 1 D-02 set of internal TLDs that the
// FQDN detector treats as anonymizable. PatternSet.ExtraFQDNTLDs merges into
// this list at engine construction time.
var defaultFQDNTLDs = []string{"internal", "local", "corp", "lan", "priv"}

// defaultNamespaceSuffixes is the locked Phase 1 D-05 set of environment
// suffixes that discriminate a K8s namespace from any other identifier.
// PatternSet.ExtraNamespaceSuffixes merges into this list at engine
// construction time.
var defaultNamespaceSuffixes = []string{"prod", "staging", "dev", "qa", "uat", "test", "preprod"}

// All regexps compiled once at package init — goroutine-safe after init.
// regexp.MustCompile panics on invalid pattern — acceptable for package-level constants.
var (
	// DET-01, D-01, D-02: FQDN with internal TLDs only. Minimum 3 labels
	// (label.label.tld). The pattern is `(label.){2,}tld` which means at
	// least two leading labels followed by the internal TLD.
	//
	// Targets: app.prod.company.internal, db.svc.corp, worker.infra.local
	// Explicitly does NOT match: k8s.io, golang.org, github.com (public TLDs)
	// Explicitly does NOT match: foo.bar (only 2 segments)
	//
	// The TLD alternation uses the (?i:...) group so uppercase forms like
	// `App.Prod.Company.INTERNAL` (DNS is canonically case-insensitive) are
	// also detected. The label class already accepts both cases; restricting
	// only the TLD ensures we do not accidentally relax label matching.
	//
	// Default-only compiled form — used by detectAll when no PatternSet
	// extension is supplied (engine.New path).
	reFQDN = regexp.MustCompile(buildFQDNPattern(defaultFQDNTLDs))

	// DET-02, D-03: IPv4 exactly 4 octets. Anchored with \b to prevent semver
	// match — 3-octet strings like `1.29.3` cannot match a 4-octet pattern.
	// Post-match validation in isValidPrivateIPv4 enforces:
	//   - each octet in 0-255
	//   - the IP is in an RFC 1918 private range
	//
	// Matches: 10.42.3.15, 192.168.1.1, 172.16.0.1
	// Does NOT match (after validation): 256.1.2.3, 8.8.8.8, 1.29.3 (semver)
	reIPv4 = regexp.MustCompile(
		`\b(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\b`,
	)

	// DET-03, D-05: K8s namespace — requires environment suffix discriminant.
	// The suffix list is locked per D-05.
	//
	// Matches: payment-service-prod, auth-svc-staging, api-gateway-dev
	// Does NOT match: error-handler, my-app (no env suffix)
	//
	// Default-only compiled form — used by detectAll when no PatternSet
	// extension is supplied.
	reNamespace = regexp.MustCompile(buildNamespacePattern(defaultNamespaceSuffixes))

	// DET-04, D-06: Hostname — strict word-NN.zoneN format. The numeric
	// component (\d{2,}) is the discriminant signal that separates this from
	// plain dotted identifiers.
	//
	// Matches: worker-node-03.dc2, db-master-01.zone4
	// Does NOT match: master.node (no numeric), app.local (no numeric suffix
	// — this is an FQDN-detector responsibility instead)
	reHostname = regexp.MustCompile(
		`\b[a-z][a-z0-9]*(-[a-z0-9]+)*-\d{2,}\.([a-z][a-z0-9]{0,7}\d+)\b`,
	)
)

// PatternSet carries operator-supplied extensions to the default detector
// patterns and the default allowlist (D-05). It is the additive surface
// consumed by NewWithPatterns at engine construction time.
//
// All three fields are additive on top of the package defaults:
//   - ExtraFQDNTLDs   are merged with defaultFQDNTLDs.
//   - ExtraNamespaceSuffixes are merged with defaultNamespaceSuffixes.
//   - AllowlistAdditions are merged with defaultAllowlist before
//     filterAllowlist runs in the Anonymize pipeline.
//
// An empty PatternSet (PatternSet{}) behaves identically to engine.New —
// it is the bridge that lets the existing call sites keep working
// unchanged while Phase 3 wires the merged set from
// Config.Global.Patterns + Config.Overlays[*].Patterns.
//
// Validation (NewWithPatterns):
//   - ExtraFQDNTLDs entries MUST start with '.' (operator-supplied TLDs).
//   - AllowlistAdditions entries MUST NOT be empty (degenerate config —
//     an empty entry would match every value via the path-prefix check).
//   - ExtraNamespaceSuffixes are tolerant of both the dashed form
//     ("-perf") and the bare form ("perf"); both get normalised to the
//     bare form before being injected into the regexp alternation.
type PatternSet struct {
	ExtraFQDNTLDs          []string
	AllowlistAdditions     []string
	ExtraNamespaceSuffixes []string

	// CustomTerms is an operator-supplied list of literal words to mask
	// everywhere they appear, with word-boundary, case-insensitive semantics
	// (see buildCustomTermPattern). Each match is anonymized through the same
	// getOrGenerate/store path as the structured detectors, keyed on the exact
	// matched substring (case preserved) so the reverse pass round-trips
	// byte-for-byte. Empty/blank entries are ignored.
	CustomTerms []string

	// DisabledCategories is the set of toggleable infrastructure categories
	// (CategoryFQDN / CategoryIPv4 / CategoryNamespace / CategoryHostname) that
	// are turned OFF for this engine (Phase 17, D-05). It is a DETECT-TIME gate:
	// detectAllWith skips a disabled category's whole loop, so NO new
	// substitution is minted for it on future Anonymize/Detect passes.
	//
	// CRITICAL — this never touches any Store path: the bijection store has no
	// Delete (engine.Store), so existing mappings rows for a now-disabled
	// category STAY, and Deanonymize (store-driven via store.List()) keeps
	// round-tripping their fakes byte-for-byte (SC#2). An empty/nil slice
	// disables nothing — the engine is then byte-identical to one built without
	// this field, so every existing caller is unaffected.
	//
	// CategoryTerm (operator custom terms) is NOT user-toggleable here and is
	// never gated by this set.
	DisabledCategories []types.Category
}

// patternSetFingerprint returns a deterministic, order-independent fingerprint
// of every PatternSet field that affects detection or anonymization. It is the
// cache-validity key for Registry.ForRepo: a cached per-repo engine is reused
// only while its fingerprint still equals the fingerprint of the freshly
// resolved PatternSet, so an operator config change (allowlist, disabled
// categories, custom terms, extra FQDN TLDs / namespace suffixes) via the
// mapping-config API rebuilds the engine on the next ForRepo call instead of
// silently returning the stale one (the config-staleness bug).
//
// Scope — ALL detection/anonymization-affecting fields are folded in:
//
//	ExtraFQDNTLDs, AllowlistAdditions, ExtraNamespaceSuffixes,
//	CustomTerms, DisabledCategories.
//
// This is a LOCAL, in-process cache key only. It is deliberately NOT the
// secret-derived on-disk patterns.fp sentinel (cmd/lethe-gateway/patterns.go
// computePatternsFP): that one HMACs the tenant secret for cross-restart cache
// invalidation and is security-sensitive; this one never touches the secret and
// is never persisted, so a fast non-cryptographic hash (fnv64a) is the right
// tool — collisions are not a security concern, only correctness, and fnv64a's
// distribution over canonicalized inputs is more than sufficient.
//
// Determinism / canonicalization (so element ORDER cannot change the result):
//   - each list is sorted+deduplicated independently before folding
//     (sortDedupCanonical), so [a,b] and [b,a,a] fingerprint identically;
//   - DisabledCategories is normalized to its sorted string form the same way;
//   - a per-field record separator (RS, 0x1e) brackets each field and a per-
//     entry NUL (0x00) separates entries, so neither entries nor fields can run
//     together across a boundary (["ab","cd"] != ["abc","d"], and a value moving
//     from one list to another changes the hash). The field order is fixed.
func patternSetFingerprint(set PatternSet) string {
	h := fnv.New64a()
	writeFingerprintField(h, set.ExtraFQDNTLDs)
	writeFingerprintField(h, set.AllowlistAdditions)
	writeFingerprintField(h, set.ExtraNamespaceSuffixes)
	writeFingerprintField(h, set.CustomTerms)
	writeFingerprintField(h, categoryStrings(set.DisabledCategories))
	return strconv.FormatUint(h.Sum64(), 16)
}

// writeFingerprintField folds one PatternSet list into h. The list is
// sorted+deduplicated first so element order is irrelevant; each entry is
// followed by a NUL byte (anti-collision between adjacent entries) and the
// whole field is bracketed by a record-separator byte (anti-collision between
// adjacent fields). Both separators are bytes that cannot appear in any
// legitimate TLD / suffix / term / category, so they cannot be forged by input.
func writeFingerprintField(h interface{ Write([]byte) (int, error) }, items []string) {
	_, _ = h.Write([]byte{0x1e}) // RS — opens the field
	for _, v := range sortDedupCanonical(items) {
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0x00}) // NUL — separates entries
	}
}

// sortDedupCanonical returns a sorted, deduplicated copy of in. The input is
// never mutated. It makes the fingerprint independent of slice element order
// and of duplicate entries.
func sortDedupCanonical(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	// In-place compact of adjacent duplicates (the slice is already sorted).
	n := 0
	for i, v := range out {
		if i == 0 || v != out[n-1] {
			out[n] = v
			n++
		}
	}
	return out[:n]
}

// categoryStrings converts a DisabledCategories slice into its string form for
// the fingerprint fold. sortDedupCanonical (called by writeFingerprintField)
// handles ordering/dedup, so this is a plain conversion.
func categoryStrings(cats []types.Category) []string {
	if len(cats) == 0 {
		return nil
	}
	out := make([]string, len(cats))
	for i, c := range cats {
		out[i] = string(c)
	}
	return out
}

// buildFQDNPattern assembles the FQDN regexp source from a TLD alternation
// list. The TLDs are passed without leading dots (e.g. "internal", "myco")
// because the dot is already produced by the preceding label group. The
// (?i:...) inline flag preserves DNS case-insensitivity (Phase 1 D-02).
//
// The TLD list is sorted before compilation so the produced regexp source
// is deterministic across runs — required for the patterns.fp sentinel
// fingerprint in Plan 03 (D-07).
func buildFQDNPattern(tlds []string) string {
	sorted := append([]string(nil), tlds...)
	sort.Strings(sorted)
	return `\b([a-zA-Z0-9]([a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])?\.){2,}` +
		`(?i:` + strings.Join(sorted, "|") + `)\b`
}

// buildNamespacePattern assembles the K8s-namespace regexp source from an
// env-suffix list. Each suffix is the bare environment word
// (e.g. "prod", "perf"); the preceding `-` is already produced by the
// regexp prefix. The suffix list is sorted before compilation so the
// produced regexp source is deterministic across runs.
func buildNamespacePattern(suffixes []string) string {
	sorted := append([]string(nil), suffixes...)
	sort.Strings(sorted)
	return `\b[a-z0-9][a-z0-9\-]*-(` + strings.Join(sorted, "|") + `)\b`
}

// buildCustomTermPattern assembles a single case-insensitive, word-bounded
// alternation from the operator-supplied literal terms:
//
//	(?i)\b(term1|term2|...)\b
//
// Each term is regexp.QuoteMeta-escaped so terms containing regexp
// metacharacters are matched literally. Terms are sorted longest-first so a
// longer term wins the regexp alternation when one term is a prefix of another
// (Go's regexp leftmost-longest semantics already favour longer matches at a
// given position, but the explicit ordering keeps the produced source
// deterministic). Empty/blank entries are dropped.
//
// Returns "" when no usable terms remain, signalling the caller to skip the
// term detector entirely.
//
// Word-boundary note: \b sits between a word char ([0-9A-Za-z_]) and a
// non-word char. So "prometheus" matches standalone, in "github.com/prometheus/x"
// (slash and dot are boundaries) and in "package prometheus" (space is a
// boundary), but NOT inside "prometheusHandler" (no boundary between 's' and
// 'H', both word chars). An underscore is a word char, so "prometheus_x" does
// NOT match the bare term either.
func buildCustomTermPattern(terms []string) string {
	cleaned := make([]string, 0, len(terms))
	seen := make(map[string]struct{}, len(terms))
	for _, t := range terms {
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		cleaned = append(cleaned, t)
	}
	if len(cleaned) == 0 {
		return ""
	}
	// Longest-first, then lexicographic, for deterministic source generation.
	sort.SliceStable(cleaned, func(i, j int) bool {
		if len(cleaned[i]) != len(cleaned[j]) {
			return len(cleaned[i]) > len(cleaned[j])
		}
		return cleaned[i] < cleaned[j]
	})
	quoted := make([]string, len(cleaned))
	for i, t := range cleaned {
		quoted[i] = regexp.QuoteMeta(t)
	}
	return `(?i)\b(` + strings.Join(quoted, "|") + `)\b`
}

// validatePatternSet enforces the operator-input rules from D-06. The error
// shape stays consistent with the rest of the engine package (`engine: ...`
// prefix) so the gateway's startup gate can log them verbatim.
func validatePatternSet(set PatternSet) error {
	for _, v := range set.ExtraFQDNTLDs {
		if !strings.HasPrefix(v, ".") {
			return fmt.Errorf("engine: ExtraFQDNTLDs entry %q must start with '.'", v)
		}
	}
	for _, v := range set.AllowlistAdditions {
		if v == "" {
			return fmt.Errorf("engine: AllowlistAdditions entry must not be empty")
		}
	}
	return nil
}

// mergedFQDNTLDs returns the sorted, deduplicated union of defaultFQDNTLDs
// and set.ExtraFQDNTLDs. The leading dot on each entry in set.ExtraFQDNTLDs
// is stripped before merging so the produced alternation aligns with the
// dot-less default form (the dot is produced by the regexp prefix).
func mergedFQDNTLDs(set PatternSet) []string {
	out := make(map[string]struct{}, len(defaultFQDNTLDs)+len(set.ExtraFQDNTLDs))
	for _, v := range defaultFQDNTLDs {
		out[v] = struct{}{}
	}
	for _, v := range set.ExtraFQDNTLDs {
		out[strings.TrimPrefix(v, ".")] = struct{}{}
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mergedNamespaceSuffixes returns the sorted, deduplicated union of
// defaultNamespaceSuffixes and set.ExtraNamespaceSuffixes. Each extra
// entry is normalised by trimming a leading '-' so both "-perf" and
// "perf" produce the same alternation. Empty entries are silently
// dropped (operator-supplied empty strings are accepted on the namespace
// side because an empty namespace alternation alternative would never
// match — unlike the allowlist case where an empty entry is dangerous).
func mergedNamespaceSuffixes(set PatternSet) []string {
	out := make(map[string]struct{}, len(defaultNamespaceSuffixes)+len(set.ExtraNamespaceSuffixes))
	for _, v := range defaultNamespaceSuffixes {
		out[v] = struct{}{}
	}
	for _, v := range set.ExtraNamespaceSuffixes {
		norm := strings.TrimPrefix(v, "-")
		if norm == "" {
			continue
		}
		out[norm] = struct{}{}
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mergedAllowlist returns the sorted, deduplicated union of defaultAllowlist
// and set.AllowlistAdditions. Validation has already enforced non-empty
// entries; the result is used as the second argument to filterAllowlist
// in the Anonymize pipeline.
func mergedAllowlist(set PatternSet) []string {
	out := make(map[string]struct{}, len(defaultAllowlist)+len(set.AllowlistAdditions))
	for _, v := range defaultAllowlist {
		out[v] = struct{}{}
	}
	for _, v := range set.AllowlistAdditions {
		out[v] = struct{}{}
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// match represents a single detected infrastructure pattern in the input.
// Fields are unexported — match is an engine-internal type, never exposed
// across the package boundary.
type match struct {
	start    int
	end      int
	original string
	category types.Category
}

// defaultAllowlist contains known-safe values that must never be anonymized.
// DET-05, D-04: embedded defaults. The list is intentionally conservative —
// it covers the Go-ecosystem domains we expect in import paths plus the major
// container/image registries. Users may extend this in a future config-driven
// allowlist (deferred to a later phase).
var defaultAllowlist = []string{
	"github.com",
	"golang.org",
	"k8s.io",
	"docker.io",
	"gcr.io",
	"registry.k8s.io",
	"quay.io",
	"pkg.go.dev",
	"gopkg.in",

	// Well-known third-party public-service endpoints that are never
	// customer-internal. Subdomains of these are public context (e.g.
	// `acme-staging-v02.api.letsencrypt.org` — Let's Encrypt's ACME staging
	// endpoint used by cert-manager, or `*.s3.amazonaws.com`). They are
	// allowlisted DOMAINS, so filterAllowlistedSubdomain spares any label that
	// sits inside one of these (or a subdomain of one) at clone time. These are
	// public ACME / cloud-provider service domains; a label inside them reveals
	// nothing about internal architecture.
	//
	// Deliberately NOT included: `cluster.local` (internal k8s DNS — in scope
	// for masking, out of scope here) and bare public TLDs (too broad).
	"letsencrypt.org",
	"amazonaws.com",
	"googleapis.com",
	"windows.net",
	"cloudflare.com",
}

// detectAll runs all 4 detectors against the input and returns the raw matches
// in detection order (FQDN, IPv4, Namespace, Hostname). Allowlist filtering
// and overlap deduplication are applied by the caller (engine.Anonymize).
//
// The package-level reFQDN / reNamespace are the default forms; per-engine
// FQDN/Namespace overrides flow through detectAllWith below.
//
// The returned error is always nil today — the signature reserves space for
// future pattern compilation errors (e.g., user-provided custom regexps).
func detectAll(input string) ([]match, error) {
	return detectAllWith(input, reFQDN, reNamespace, nil, nil)
}

// detectAllWith is the parameterised core of detectAll. It accepts
// per-engine compiled FQDN and Namespace regexps so PatternSet extensions
// can flow into the detector without rebuilding the regexp on every call.
// reIPv4 and reHostname are unchanged across engines (no per-engine
// extension fields in PatternSet).
//
// term is the optional custom-term word-boundary regexp (nil when no terms are
// configured). Term matches are tagged CategoryTerm and merged alongside the
// structured detectors so the shared longest-match-first dedup resolves any
// overlap with an FQDN/namespace/hostname/IPv4 span.
//
// disabled is the Phase-17 detect-time category gate (D-05): when a structured
// category (FQDN/IPv4/namespace/hostname) is present in the set, its whole
// detector loop is skipped so no new match — and therefore no new substitution —
// is produced for it. A nil/empty set disables nothing (byte-identical to the
// pre-Phase-17 behaviour). CategoryTerm is never gated. This is purely a detect
// gate: it touches no Store, so deanonymize of previously-minted fakes is
// unaffected (SC#2).
func detectAllWith(input string, fqdn, namespace, term *regexp.Regexp, disabled map[types.Category]bool) ([]match, error) {
	var matches []match

	if !disabled[types.CategoryFQDN] {
		for _, m := range fqdn.FindAllStringIndex(input, -1) {
			original := input[m[0]:m[1]]
			// NF-1 guard: reject Go selector expressions masquerading as FQDNs.
			// A dotted chain like `m.XMLName.Local` matches the FQDN regexp because
			// it is dotted and ends in a targeted internal TLD (`.local`/`.Local`),
			// but it is Go source, not an infrastructure identifier — masking it
			// produces invalid Go (`undefined: ape`) and breaks the build. Real
			// infra FQDNs/hostnames are lowercase by DNS convention, whereas a Go
			// selector chain carries MixedCase/exported labels (`XMLName`, `Local`).
			// So we drop any candidate where a dot-separated label contains an
			// uppercase ASCII letter, leaving it verbatim (same disposition as an
			// allowlisted token). This keeps `app.prod.company.internal` and
			// `cluster.local` masked while sparing `m.XMLName.Local`.
			// Text/pattern-level only — no Go parsing (project anti-goal).
			// NOTE: the namespace/hostname detectors are already case-restricted at
			// the regexp level ([a-z0-9] label classes) and so are not exposed to
			// this exact class of risk; this fix is scoped to the FQDN detector.
			if fqdnHasUppercaseLabel(original) {
				continue
			}
			matches = append(matches, match{
				start:    m[0],
				end:      m[1],
				original: original,
				category: types.CategoryFQDN,
			})
		}
	}

	if !disabled[types.CategoryIPv4] {
		for _, m := range reIPv4.FindAllStringIndex(input, -1) {
			val := input[m[0]:m[1]]
			if !isValidPrivateIPv4(val) {
				continue
			}
			matches = append(matches, match{
				start:    m[0],
				end:      m[1],
				original: val,
				category: types.CategoryIPv4,
			})
		}
	}

	if !disabled[types.CategoryNamespace] {
		for _, m := range namespace.FindAllStringIndex(input, -1) {
			matches = append(matches, match{
				start:    m[0],
				end:      m[1],
				original: input[m[0]:m[1]],
				category: types.CategoryNamespace,
			})
		}
	}

	if !disabled[types.CategoryHostname] {
		for _, m := range reHostname.FindAllStringIndex(input, -1) {
			matches = append(matches, match{
				start:    m[0],
				end:      m[1],
				original: input[m[0]:m[1]],
				category: types.CategoryHostname,
			})
		}
	}

	if term != nil {
		for _, m := range term.FindAllStringIndex(input, -1) {
			matches = append(matches, match{
				start: m[0],
				end:   m[1],
				// original is the EXACT matched substring with its original
				// casing preserved — this is the store key, so "Prometheus",
				// "prometheus" and "PROMETHEUS" become distinct entries and the
				// reverse pass restores casing byte-for-byte.
				original: input[m[0]:m[1]],
				category: types.CategoryTerm,
			})
		}
	}

	return matches, nil
}

// isValidPrivateIPv4 verifies that a 4-octet dotted string is:
//   - syntactically a quad of decimal integers in 0-255, AND
//   - within an RFC 1918 private range:
//     10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16
//
// Public IPs (e.g., 8.8.8.8) are explicitly rejected — Lethe only anonymizes
// internal infrastructure, never public addresses (which would break things
// like DNS resolvers and external service references).
func isValidPrivateIPv4(val string) bool {
	parts := strings.Split(val, ".")
	if len(parts) != 4 {
		return false
	}
	octets := make([]int, 4)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		if n < 0 || n > 255 {
			return false
		}
		octets[i] = n
	}
	// 10.0.0.0/8
	if octets[0] == 10 {
		return true
	}
	// 172.16.0.0/12 — 172.16.0.0 through 172.31.255.255
	if octets[0] == 172 && octets[1] >= 16 && octets[1] <= 31 {
		return true
	}
	// 192.168.0.0/16
	if octets[0] == 192 && octets[1] == 168 {
		return true
	}
	return false
}

// fqdnHasUppercaseLabel reports whether any dot-separated DNS label of an FQDN
// candidate contains an uppercase ASCII letter (A-Z).
//
// This is the NF-1 false-positive guard for the FQDN detector. Real internal
// FQDNs and hostnames are lowercase by DNS convention, and the detector already
// restricts the trailing label to an internal TLD (.local/.internal/...). A Go
// selector expression that happens to be dotted and end in an internal-TLD word
// — e.g. `m.XMLName.Local` (field access on encoding/xml's Name.Local) — carries
// MixedCase/exported labels and is NOT an infrastructure identifier; masking it
// produces invalid Go. Treating any uppercase label as a disqualifier cleanly
// excludes such selector chains while leaving all-lowercase FQDNs untouched.
//
// We deliberately scan bytes rather than runes: DNS labels are ASCII (the regexp
// label class is [a-zA-Z0-9\-]), so a byte scan is exact and allocation-free —
// and strictly text-level, never parsing the surrounding Go (project anti-goal).
func fqdnHasUppercaseLabel(fqdn string) bool {
	for i := 0; i < len(fqdn); i++ {
		if c := fqdn[i]; c >= 'A' && c <= 'Z' {
			return true
		}
	}
	return false
}

// filterAllowlist removes matches whose original value matches any allowlisted
// domain via exact equality or path-style prefix (e.g. "github.com/...").
//
// DET-05, D-04: defaults are embedded; the second argument lets callers extend
// the list from config in later phases.
//
// Implementation notes:
//   - The result is a freshly allocated slice — we do NOT reuse matches[:0]
//     because callers (or future callers) may retain a reference to the
//     pre-filter slice; in-place rewrites would corrupt their view.
//   - Matching is exact OR "<allowlisted>/..." prefix (path form). Using
//     strings.Contains here would both let internal-sounding values like
//     "my-github.com.internal" bypass anonymisation and over-block legitimate
//     hostnames that merely contain an allowlisted substring.
func filterAllowlist(matches []match, allowlist []string) []match {
	out := make([]match, 0, len(matches))
	if len(allowlist) == 0 {
		out = append(out, matches...)
		return out
	}
	set := make(map[string]struct{}, len(allowlist))
	for _, v := range allowlist {
		if v != "" {
			set[v] = struct{}{}
		}
	}
	for _, m := range matches {
		blocked := false
		if _, ok := set[m.original]; ok {
			blocked = true
		} else {
			for deny := range set {
				if strings.HasPrefix(m.original, deny+"/") {
					blocked = true
					break
				}
			}
		}
		if !blocked {
			out = append(out, m)
		}
	}
	return out
}

// filterAllowlistedSubdomain drops a match whose ENCLOSING HOSTNAME TOKEN is,
// or is a subdomain of, an allowlisted DOMAIN. This is the clone-time
// false-positive guard for a DNS LABEL that sits INSIDE a public third-party
// service domain (the flux/cert-manager `acme-staging-v02.api.letsencrypt.org`
// case).
//
// Why filterAllowlist alone is not enough: filterAllowlist only blocks a match
// whose `original` EXACTLY equals an allowlist entry (or is an `entry/...` path
// prefix). The namespace detector's regexp
// `\b[a-z0-9][a-z0-9\-]*-(prod|staging|...)\b` treats `.` as a word boundary, so
// it matches only the SUBSTRING `acme-staging` inside
// `acme-staging-v02.api.letsencrypt.org`. That substring is neither `letsencrypt.org`
// nor `letsencrypt.org/...`, so filterAllowlist keeps it and the engine would
// mask a public Let's Encrypt ACME endpoint into a bogus URL at clone time. The
// same class affects any allowlisted domain (e.g. a `foo-prod` label inside
// `foo-prod.github.com`).
//
// Semantics — for each match:
//  1. Recover the "enclosing hostname token": the maximal run of [A-Za-z0-9.-]
//     bytes that contains the match span, by scanning left from m.start and
//     right from m.end (these are the DNS-name characters; '.' and '-' are the
//     intra-hostname separators, so the whole FQDN is recovered even though the
//     match itself is only one label fragment).
//  2. For each allowlist entry that is a DOMAIN (contains a '.'), drop the match
//     if token == entry OR token ends with ("." + entry). So
//     `acme-staging-v02.api.letsencrypt.org` ends with `.letsencrypt.org` → drop;
//     `foo-prod.github.com` ends with `.github.com` → drop.
//
// Critically conservative — a match is STILL kept (and therefore masked) when its
// enclosing token is NOT an actual subdomain of an allowlisted domain:
//   - `payment-service-prod` (bare YAML value, token has no '.') → masked;
//   - `letsencrypt-prod` (a namespace NAMED after the service, bare) → masked
//     (it does not end with `.letsencrypt.org`);
//   - `acme-staging` as a bare token → masked;
//   - `payment-prod.mycompany.com` → masked, because a company's own public
//     domain is NOT in the curated allowlist. The fix only spares subdomains of
//     the curated allowlist.
//
// Entries WITHOUT a '.' (e.g. a bare custom-term style allowlist word) are
// ignored here: a domain-suffix test only makes sense for actual domains, and a
// bare word like "internal" must not blanket-spare every `*.internal` token (the
// FQDN detector deliberately masks internal TLDs).
//
// This runs BEFORE any store lookup so a filtered value is never minted nor
// looked up — a previously-FROZEN `acme-staging -> <fake>` store mapping is
// therefore bypassed for the letsencrypt FQDN.
//
// The result is a freshly allocated slice (same contract as filterAllowlist and
// filterImportPathContext); the input matches slice is never mutated.
func filterAllowlistedSubdomain(input string, matches []match, allowlist []string) []match {
	out := make([]match, 0, len(matches))
	if len(allowlist) == 0 {
		out = append(out, matches...)
		return out
	}
	// Pre-filter the allowlist to DOMAIN entries (those carrying a '.'); bare
	// words have no subdomain semantics.
	domains := make([]string, 0, len(allowlist))
	for _, d := range allowlist {
		if d != "" && strings.IndexByte(d, '.') >= 0 {
			domains = append(domains, d)
		}
	}
	if len(domains) == 0 {
		out = append(out, matches...)
		return out
	}
	for _, m := range matches {
		token := enclosingHostnameToken(input, m.start, m.end)
		blocked := false
		for _, d := range domains {
			if token == d || strings.HasSuffix(token, "."+d) {
				blocked = true
				break
			}
		}
		if !blocked {
			out = append(out, m)
		}
	}
	return out
}

// enclosingHostnameToken returns the maximal run of DNS-name bytes
// ([A-Za-z0-9.-]) that contains the byte span [start,end) of input. It scans
// left from start and right from end over those characters; '.' and '-' are the
// intra-hostname separators, so the full FQDN that encloses a single matched
// label fragment is recovered. Pure byte inspection — no allocation beyond the
// returned substring, no regexp, no parsing.
func enclosingHostnameToken(input string, start, end int) string {
	lo := start
	for lo > 0 && isHostnameByte(input[lo-1]) {
		lo--
	}
	hi := end
	for hi < len(input) && isHostnameByte(input[hi]) {
		hi++
	}
	return input[lo:hi]
}

// isHostnameByte reports whether b is a byte that can appear inside a DNS
// hostname / FQDN: an ASCII letter, digit, '.', or '-'.
func isHostnameByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '-'
}

// filterImportPathContext drops structural-detector matches (namespace, FQDN,
// hostname) that sit inside a Go import-path / package-clause / go.mod module
// context, leaving them verbatim so the anonymized clone still compiles.
//
// Why this exists (the kubernetes/kubernetes round-trip false positive,
// Phase 06 validation report SC-1): the namespace detector's regexp
// `\b[a-z0-9][a-z0-9\-]*-(prod|...|test|...)\b` treats `/` and `.` as word
// boundaries, so it matches a `<label>-<label>-<envsuffix>` segment INSIDE a Go
// import-path string literal — e.g. `csi-test` in
// `"k8s.io/kubernetes/test/e2e/storage/drivers/csi-test/mock"`, or
// `csi-test-proxy` in `".../agnhost/csi-test-proxy"`. The engine rewrites the
// import STRING but not the on-disk directory name (paths are opaque in the
// fast-export stream), so the masked import desyncs from its directory and
// `go build ./...` fails. The FQDN and hostname detectors carry the same
// `/`-segment risk inside import paths, so all three are guarded here.
//
// This mirrors the gateway's Phase 06.1 F3 guardrail (cmd/lethe-gateway/
// guardrails.go, f3PathSegment) — but F3 only covers operator custom_terms,
// whereas the built-in structural detectors run on every blob. We re-implement
// the same three text signals at the engine level so the protection is
// universal, deterministic, and needs no repo/tree access:
//
//	(1) the match is a `/`-delimited segment inside a quoted, path-like import
//	    string literal (slash on at least one side, no spaces, slash present in
//	    the surrounding quoted token);
//	(2) the match directly follows a `package ` keyword on its line;
//	(3) the match is a `/`-segment of a go.mod `module ` line.
//
// IPv4 and custom-term matches are NOT subject to this filter: IPv4 octets are
// not Go path segments (and dropping a private IP that happens to sit in a path
// would weaken anonymization for no build-safety gain), and custom terms are
// already screened by the gateway F3 pre-flight before they reach the engine.
//
// Conservative by design (project anti-goal: no AST parsing — this is a pure
// text/byte heuristic): it prefers a FALSE NEGATIVE on a real infra identifier
// that merely happens to live inside a quoted slash-path over breaking a build.
// A standalone identifier with NO slash neighbour and no package/module context
// — e.g. `payment-service-prod` as a YAML value or `app.prod.company.internal`
// as a bare FQDN — is left untouched and still masked.
//
// The result is a freshly allocated slice (same contract as filterAllowlist);
// the input matches slice is never mutated.
func filterImportPathContext(input string, matches []match) []match {
	out := make([]match, 0, len(matches))
	for _, m := range matches {
		switch m.category {
		case types.CategoryNamespace, types.CategoryFQDN, types.CategoryHostname:
			if isGoPathContext(input, m.start, m.end) {
				continue // suppress — masking would desync imports from dirs
			}
		}
		out = append(out, m)
	}
	return out
}

// isGoPathContext reports whether the byte span [start,end) of input sits inside
// a Go import-path string literal, a package clause, or a go.mod module line.
// Pure byte inspection of the bytes immediately surrounding the span — no
// allocation, no regexp, no Go parsing (project anti-goal).
func isGoPathContext(input string, start, end int) bool {
	return isQuotedPathSegment(input, start, end) ||
		followsLineKeyword(input, start, "package ") ||
		isModuleLineSegment(input, start, end)
}

// isQuotedPathSegment reports whether [start,end) is a slash-delimited segment
// inside a double-quoted, path-like token — the Go import-string case.
//
// Requirements (all must hold):
//   - a `/` immediately precedes start OR immediately follows end (the match is
//     a path SEGMENT, not the whole token);
//   - scanning outward to the nearest `"` on each side, the quoted token both
//     opens and closes with `"`, contains at least one `/`, and contains no
//     space/tab/newline (a real import path is whitespace-free).
//
// The single-side slash requirement is what spares a bare standalone value: a
// YAML `payment-service-prod` has neither a slash neighbour nor enclosing
// quotes that form a path, so it is kept (masked).
func isQuotedPathSegment(input string, start, end int) bool {
	slashLeft := start > 0 && input[start-1] == '/'
	slashRight := end < len(input) && input[end] == '/'
	if !slashLeft && !slashRight {
		return false
	}

	// Walk left to the enclosing opening quote; reject on whitespace (a real
	// import path has none) or a newline (string literals do not span lines).
	openQuote := -1
	for i := start - 1; i >= 0; i-- {
		c := input[i]
		if c == '"' {
			openQuote = i
			break
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			return false
		}
	}
	if openQuote < 0 {
		return false
	}

	// Walk right to the enclosing closing quote, same rejection rules.
	closeQuote := -1
	for i := end; i < len(input); i++ {
		c := input[i]
		if c == '"' {
			closeQuote = i
			break
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			return false
		}
	}
	if closeQuote < 0 {
		return false
	}

	// The enclosed token must look like a path: it must contain a '/'. (The
	// slashLeft/slashRight check already guaranteed the match abuts one, so this
	// is satisfied — but we keep it explicit for clarity and future-proofing.)
	token := input[openQuote+1 : closeQuote]
	return strings.IndexByte(token, '/') >= 0
}

// followsLineKeyword reports whether the line containing start begins (after
// optional leading whitespace) with the given keyword and the match starts
// exactly where the keyword ends. Used for the `package ` clause: in
// `package csi-test`, the namespace token `csi-test` directly follows
// `package `.
func followsLineKeyword(input string, start int, keyword string) bool {
	lineStart := lineStartIndex(input, start)
	// Skip leading whitespace on the line.
	i := lineStart
	for i < len(input) && (input[i] == ' ' || input[i] == '\t') {
		i++
	}
	if !strings.HasPrefix(input[i:], keyword) {
		return false
	}
	return i+len(keyword) == start
}

// isModuleLineSegment reports whether [start,end) is a `/`-delimited segment of
// a go.mod `module ` directive line, e.g. `bar-test` in
// `module github.com/foo/bar-test`. The match must abut a `/` on at least one
// side (it is a path segment of the module path) and the line must start with
// `module ` after optional leading whitespace.
func isModuleLineSegment(input string, start, end int) bool {
	lineStart := lineStartIndex(input, start)
	i := lineStart
	for i < len(input) && (input[i] == ' ' || input[i] == '\t') {
		i++
	}
	if !strings.HasPrefix(input[i:], "module ") {
		return false
	}
	slashLeft := start > 0 && input[start-1] == '/'
	slashRight := end < len(input) && input[end] == '/'
	return slashLeft || slashRight
}

// lineStartIndex returns the index of the first byte of the line containing
// pos (the byte just after the previous '\n', or 0 at the start of input).
func lineStartIndex(input string, pos int) int {
	if i := strings.LastIndexByte(input[:pos], '\n'); i >= 0 {
		return i + 1
	}
	return 0
}

// deduplicateMatches resolves overlapping detections using a longest-match-first
// strategy (DET-06).
//
// Algorithm:
//  1. Sort all candidate matches by length descending (longest first).
//  2. Greedy interval merge: walk the sorted list and accept each match only
//     if it does not overlap any already-accepted match.
//  3. Re-sort the accepted set by start position ascending so the caller can
//     stream-rebuild the output string in a single pass.
//
// Rationale: when two detectors flag overlapping spans (for example, a
// hostname that contains a namespace-like suffix), the longer match is the
// more specific identification and must win. Picking the shorter match
// would leave a fragment of an identifier untranslated and corrupt the output.
func deduplicateMatches(matches []match) []match {
	if len(matches) <= 1 {
		return matches
	}
	// Sort longest-first; ties broken by earlier start position for determinism.
	sorted := make([]match, len(matches))
	copy(sorted, matches)
	sort.SliceStable(sorted, func(i, j int) bool {
		li := sorted[i].end - sorted[i].start
		lj := sorted[j].end - sorted[j].start
		if li != lj {
			return li > lj
		}
		return sorted[i].start < sorted[j].start
	})

	accepted := make([]match, 0, len(sorted))
	for _, m := range sorted {
		overlap := false
		for _, a := range accepted {
			// Two half-open intervals [a, b) and [c, d) overlap iff a < d && c < b.
			if m.start < a.end && a.start < m.end {
				overlap = true
				break
			}
		}
		if !overlap {
			accepted = append(accepted, m)
		}
	}

	// Re-sort by position ascending for downstream string reconstruction.
	sort.Slice(accepted, func(i, j int) bool {
		return accepted[i].start < accepted[j].start
	})
	return accepted
}
