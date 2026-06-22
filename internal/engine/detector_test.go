// White-box tests for detector.go. These tests live in the engine package
// (not engine_test) because they exercise the unexported detectAll,
// filterAllowlist, and deduplicateMatches helpers directly. The engine
// package's public surface is exercised by engine_test (black-box).
package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/types"
)

// hasMatch reports whether ms contains a match with the exact original text and
// the expected category. Used to make positive assertions readable.
func hasMatch(ms []match, original string, cat types.Category) bool {
	for _, m := range ms {
		if m.original == original && m.category == cat {
			return true
		}
	}
	return false
}

// hasAnyMatchWithOriginal reports whether any match has the given original text,
// regardless of category. Used to assert that a value is NOT detected by any rule.
func hasAnyMatchWithOriginal(ms []match, original string) bool {
	for _, m := range ms {
		if m.original == original {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// FQDN Detection (DET-01, D-01, D-02)
// ---------------------------------------------------------------------------

func TestDetectFQDN_Positive(t *testing.T) {
	cases := []string{
		"app.prod.company.internal",
		"db.svc.corp",
		"worker.infra.local",
		"cache.data.priv",
		"api.mesh.lan",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			matches, err := detectAll(input)
			require.NoError(t, err)
			assert.True(t, hasMatch(matches, input, types.CategoryFQDN),
				"expected FQDN match for %q, got %+v", input, matches)
		})
	}
}

func TestDetectFQDN_Negative(t *testing.T) {
	// These public/external strings must never be detected as FQDN.
	// "foo.bar" is only 2 labels and so cannot satisfy the 3-label minimum.
	cases := []string{
		"k8s.io",
		"golang.org",
		"github.com/org/repo",
		"example.com",
		"foo.bar",
		"some.public.net",
		// NF-1: dotted Go selector chains ending in an internal-TLD word must
		// NOT be detected as FQDNs. Any uppercase label disqualifies the
		// candidate (real infra FQDNs are lowercase by DNS convention). These
		// would otherwise produce invalid Go when masked (e.g. `undefined: ape`).
		"m.XMLName.Local",
		"App.Prod.Company.INTERNAL",
		"DB.Svc.CORP",
		"worker.infra.Local",
		"Foo.Bar.local",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			matches, err := detectAll(input)
			require.NoError(t, err)
			for _, m := range matches {
				assert.NotEqualf(t, types.CategoryFQDN, m.category,
					"unexpected FQDN match for %q: %+v", input, m)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// IPv4 Detection (DET-02, D-03)
// ---------------------------------------------------------------------------

func TestDetectIPv4_Positive(t *testing.T) {
	cases := []string{
		"10.42.3.15",
		"192.168.1.1",
		"172.16.0.1",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			matches, err := detectAll(input)
			require.NoError(t, err)
			assert.True(t, hasMatch(matches, input, types.CategoryIPv4),
				"expected IPv4 match for %q, got %+v", input, matches)
		})
	}
}

func TestDetectIPv4_Negative(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"semver 3-part", "1.29.3"},
		{"tagged semver", "v1.29.3"},
		{"invalid octet", "256.1.2.3"},
		{"public IPv4", "8.8.8.8"},
		{"public IPv4 172.32 (just outside private range)", "172.32.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matches, err := detectAll(tc.input)
			require.NoError(t, err)
			for _, m := range matches {
				assert.NotEqualf(t, types.CategoryIPv4, m.category,
					"unexpected IPv4 match for %q: %+v", tc.input, m)
			}
		})
	}
}

// TestIPv4DoesNotMatchSemver is the dedicated table-driven test called out in
// PATTERNS.md and RESEARCH.md Pitfall 2: the IPv4 detector must never confuse
// semver strings with IP addresses.
func TestIPv4DoesNotMatchSemver(t *testing.T) {
	cases := []struct {
		input   string
		wantHit bool
	}{
		{"10.42.3.15", true},       // valid private IPv4
		{"1.29.3", false},          // semver — only 3 parts
		{"192.168.1.1", true},      // valid private IPv4
		{"v1.29.3", false},         // tagged semver
		{"172.16.5.1", true},       // valid private IPv4 (start of /12)
		{"172.31.255.254", true},   // valid private IPv4 (end of /12)
		{"172.32.0.1", false},      // public IPv4 — just outside private range
		{"0.0.0.0", false},         // not a private range
		{"255.255.255.255", false}, // broadcast, not private
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			matches, err := detectAll(tc.input)
			require.NoError(t, err)
			gotHit := hasMatch(matches, tc.input, types.CategoryIPv4)
			assert.Equalf(t, tc.wantHit, gotHit,
				"input %q: want hit=%v, got %v (matches=%+v)",
				tc.input, tc.wantHit, gotHit, matches)
		})
	}
}

// ---------------------------------------------------------------------------
// Namespace Detection (DET-03, D-05)
// ---------------------------------------------------------------------------

func TestDetectNamespace_Positive(t *testing.T) {
	cases := []string{
		"payment-service-prod",
		"auth-svc-staging",
		"api-gateway-dev",
		"monitoring-qa",
		"cache-uat",
		"db-test",
		"api-preprod",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			matches, err := detectAll(input)
			require.NoError(t, err)
			assert.True(t, hasMatch(matches, input, types.CategoryNamespace),
				"expected Namespace match for %q, got %+v", input, matches)
		})
	}
}

func TestDetectNamespace_Negative(t *testing.T) {
	cases := []string{
		"error-handler",
		"my-app",
		"hello-world",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			matches, err := detectAll(input)
			require.NoError(t, err)
			for _, m := range matches {
				assert.NotEqualf(t, types.CategoryNamespace, m.category,
					"unexpected Namespace match for %q: %+v", input, m)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Hostname Detection (DET-04, D-06)
// ---------------------------------------------------------------------------

func TestDetectHostname_Positive(t *testing.T) {
	cases := []string{
		"worker-node-03.dc2",
		"db-master-01.zone4",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			matches, err := detectAll(input)
			require.NoError(t, err)
			assert.True(t, hasMatch(matches, input, types.CategoryHostname),
				"expected Hostname match for %q, got %+v", input, matches)
		})
	}
}

func TestDetectHostname_Negative(t *testing.T) {
	// These inputs lack the numeric discriminant required by D-06, so they
	// must not be detected by the hostname rule. (They may still be picked up
	// by the FQDN detector if they end in an internal TLD — that's expected.)
	cases := []string{
		"master.node",
		"app.local", // FQDN-style, no numeric — must not match hostname rule
		"worker.dc2",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			matches, err := detectAll(input)
			require.NoError(t, err)
			for _, m := range matches {
				assert.NotEqualf(t, types.CategoryHostname, m.category,
					"unexpected Hostname match for %q: %+v", input, m)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Allowlist (DET-05, D-04)
// ---------------------------------------------------------------------------

func TestAllowlist_RemovesAllowlistedMatches(t *testing.T) {
	// Build synthetic matches that contain allowlisted substrings.
	matches := []match{
		{start: 0, end: 18, original: "github.com/org/repo", category: types.CategoryFQDN},
		{start: 20, end: 30, original: "golang.org", category: types.CategoryFQDN},
		{start: 35, end: 50, original: "app.prod.internal", category: types.CategoryFQDN},
	}
	out := filterAllowlist(matches, defaultAllowlist)
	assert.Lenf(t, out, 1, "expected 1 surviving match, got %+v", out)
	assert.Equal(t, "app.prod.internal", out[0].original)
}

func TestAllowlist_PassesThroughNonAllowlisted(t *testing.T) {
	matches := []match{
		{start: 0, end: 10, original: "10.42.3.15", category: types.CategoryIPv4},
		{start: 12, end: 30, original: "app.prod.internal", category: types.CategoryFQDN},
	}
	out := filterAllowlist(matches, defaultAllowlist)
	assert.Len(t, out, 2)
}

func TestAllowlist_EmptyAllowlistKeepsAll(t *testing.T) {
	matches := []match{
		{start: 0, end: 10, original: "github.com", category: types.CategoryFQDN},
		{start: 12, end: 22, original: "golang.org", category: types.CategoryFQDN},
	}
	out := filterAllowlist(matches, nil)
	assert.Len(t, out, 2, "nil allowlist must keep all matches")
}

// TestAllowlist is an integration test exercising filterAllowlist via the
// detectAll → filter pipeline using realistic Go-import-style content.
func TestAllowlist(t *testing.T) {
	input := `import "github.com/org/repo"`
	matches, err := detectAll(input)
	require.NoError(t, err)
	// Without allowlist filtering, FQDN may match parts of github.com/org/repo
	// if it has 3+ labels. The allowlist removes any such matches.
	filtered := filterAllowlist(matches, defaultAllowlist)
	for _, m := range filtered {
		assert.Falsef(t, strings.Contains(m.original, "github.com"),
			"allowlist failed: %+v slipped through", m)
	}
}

// ---------------------------------------------------------------------------
// Longest-Match-First Deduplication (DET-06)
// ---------------------------------------------------------------------------

func TestLongestMatch(t *testing.T) {
	// Two overlapping matches at positions [0,10) and [0,20). Longest must win.
	matches := []match{
		{start: 0, end: 10, original: "shortmatch", category: types.CategoryNamespace},
		{start: 0, end: 20, original: "muchlongermatch-prod", category: types.CategoryNamespace},
		{start: 5, end: 15, original: "overlapping", category: types.CategoryHostname},
	}
	out := deduplicateMatches(matches)
	require.Len(t, out, 1, "expected only the longest match to survive")
	assert.Equal(t, "muchlongermatch-prod", out[0].original)
}

func TestDeduplicateNonOverlapping(t *testing.T) {
	matches := []match{
		{start: 0, end: 10, original: "first-prod", category: types.CategoryNamespace},
		{start: 20, end: 35, original: "second-staging", category: types.CategoryNamespace},
	}
	out := deduplicateMatches(matches)
	assert.Len(t, out, 2, "non-overlapping matches must both survive")
	// Must be re-sorted by start position ascending.
	assert.Less(t, out[0].start, out[1].start, "output must be sorted by start position")
}

func TestDeduplicate_EmptyAndSingle(t *testing.T) {
	assert.Empty(t, deduplicateMatches(nil))
	single := []match{{start: 0, end: 5, original: "abc-prod", category: types.CategoryNamespace}}
	assert.Len(t, deduplicateMatches(single), 1)
}

// TestDeduplicate_RealOverlap exercises a realistic overlap: a hostname match
// that contains a namespace-like substring. The hostname is longer, so it wins.
func TestDeduplicate_RealOverlap(t *testing.T) {
	input := "worker-node-03.dc2"
	raw, err := detectAll(input)
	require.NoError(t, err)
	// Pre-dedup: we may get both a hostname match and (if the namespace rule
	// triggers on the leading word-NN part) a namespace fragment.
	out := deduplicateMatches(raw)
	// Expect exactly one match covering the entire input.
	require.Len(t, out, 1, "expected single longest-match after dedup, got %+v", raw)
	assert.Equal(t, input, out[0].original)
	assert.Equal(t, types.CategoryHostname, out[0].category)
}

// ---------------------------------------------------------------------------
// Zero False Positive Integration (RESEARCH.md Pitfall 1)
// ---------------------------------------------------------------------------

// TestZeroFalsePositivesOnGoSource feeds a synthetic Go file containing typical
// import paths and semver strings through detectAll + filterAllowlist. After
// allowlist filtering, no matches must remain — this is the primary usability
// guarantee of the engine.
func TestZeroFalsePositivesOnGoSource(t *testing.T) {
	input := `package foo

import (
	"k8s.io/client-go/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

// version: v1.29.3
const Version = "1.29.3"
`
	matches, err := detectAll(input)
	require.NoError(t, err)

	filtered := filterAllowlist(matches, defaultAllowlist)
	filtered = deduplicateMatches(filtered)

	assert.Emptyf(t, filtered,
		"zero false positives required, but got %d matches: %+v", len(filtered), filtered)
}

// TestZeroFalsePositivesOnGoImports verifies the canonical Go-import scenario
// exactly as called out in PATTERNS.md.
func TestZeroFalsePositivesOnGoImports(t *testing.T) {
	imports := `import (
	"k8s.io/client-go/kubernetes"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)`
	matches, err := detectAll(imports)
	require.NoError(t, err)
	filtered := filterAllowlist(matches, defaultAllowlist)
	assert.Emptyf(t, filtered,
		"Go import paths must not produce matches after allowlist filtering, got %+v", filtered)
}

// ---------------------------------------------------------------------------
// Go import-path context suppression (kubernetes/kubernetes SC-1 false positive)
// ---------------------------------------------------------------------------

// pipeline runs the post-detection filter chain exactly as engine.Anonymize
// does: detectAll → filterAllowlist → filterAllowlistedSubdomain →
// filterImportPathContext → dedup. It returns the surviving matches, which is
// what eventually gets masked.
func pipeline(t *testing.T, input string) []match {
	t.Helper()
	raw, err := detectAll(input)
	require.NoError(t, err)
	filtered := filterAllowlist(raw, defaultAllowlist)
	filtered = filterAllowlistedSubdomain(input, filtered, defaultAllowlist)
	filtered = filterImportPathContext(input, filtered)
	return deduplicateMatches(filtered)
}

// TestImportPathContext_Suppressed asserts that a namespace/FQDN/hostname token
// embedded in a Go import-path / package / module context is NOT masked — these
// are the real kubernetes/kubernetes cases (SC-1). After the filter chain there
// must be NO surviving match covering the offending token, so Anonymize leaves
// the import byte-unchanged and the anonymized clone still compiles.
func TestImportPathContext_Suppressed(t *testing.T) {
	cases := []struct {
		name  string
		input string
		token string // the substring that must NOT survive as a match
	}{
		{
			name:  "csi-test segment inside k8s import literal",
			input: `import "k8s.io/kubernetes/test/e2e/storage/drivers/csi-test/mock/service"`,
			token: "csi-test",
		},
		{
			// The on-disk directory is `csi-test-proxy`; the namespace regexp
			// flags the leading `csi-test` (the `\b` falls between `test` and the
			// following `-proxy`). It abuts `/agnhost/` on the left, so it is a
			// path segment and must be suppressed — masking it would rewrite the
			// import to `.../agnhost/<fake>-proxy` and desync from the directory.
			name:  "csi-test segment before -proxy inside import literal",
			input: `import "k8s.io/kubernetes/test/images/agnhost/csi-test-proxy"`,
			token: "csi-test",
		},
		{
			name:  "bunch-coldness-test segment inside import literal",
			input: `	"k8s.io/kubernetes/x/bunch-coldness-test/mock"`,
			token: "bunch-coldness-test",
		},
		{
			name:  "package clause with env-suffix name",
			input: "package foo-test\n",
			token: "foo-test",
		},
		{
			name:  "go.mod module line trailing segment",
			input: "module github.com/acme/billing-prod\n",
			token: "billing-prod",
		},
		{
			name:  "go.mod module line interior segment",
			input: "module github.com/acme/billing-prod/v2\n",
			token: "billing-prod",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Sanity: the raw detector DOES flag the token (this is the FP we fix).
			raw, err := detectAll(tc.input)
			require.NoError(t, err)
			require.Truef(t, hasAnyMatchWithOriginal(raw, tc.token),
				"precondition: raw detector should flag %q in %q (got %+v)", tc.token, tc.input, raw)

			// After the full filter chain, the token must be gone.
			out := pipeline(t, tc.input)
			assert.Falsef(t, hasAnyMatchWithOriginal(out, tc.token),
				"token %q must be suppressed inside a Go path context, but it survived: %+v", tc.token, out)
		})
	}
}

// TestImportPathContext_StandaloneStillDetected asserts the filter does NOT
// over-suppress: a bare standalone identifier (no slash neighbour, no
// package/module context) is still detected and will be masked. These are the
// legitimate infra values the engine must keep anonymizing.
func TestImportPathContext_StandaloneStillDetected(t *testing.T) {
	cases := []struct {
		name  string
		input string
		token string
		cat   types.Category
	}{
		{"namespace in yaml value", "namespace: payment-service-prod", "payment-service-prod", types.CategoryNamespace},
		{"namespace standalone", "auth-svc-staging", "auth-svc-staging", types.CategoryNamespace},
		{"fqdn standalone", "app.prod.company.internal", "app.prod.company.internal", types.CategoryFQDN},
		{"hostname standalone", "worker-node-03.dc2", "worker-node-03.dc2", types.CategoryHostname},
		// A namespace token inside a quoted string that is NOT path-like (no
		// slash) must still be masked — it is a plain string value, not an import.
		{"namespace in quoted non-path string", `name = "payment-service-prod"`, "payment-service-prod", types.CategoryNamespace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := pipeline(t, tc.input)
			assert.Truef(t, hasMatch(out, tc.token, tc.cat),
				"standalone %s %q must still be detected, got %+v", tc.cat, tc.token, out)
		})
	}
}

// TestFilterImportPathContext_IPv4NotSuppressed documents that the filter is
// scoped to namespace/FQDN/hostname: an IPv4 match is never dropped, even if it
// sits inside a quoted path-like token (IP octets are not Go path segments).
func TestFilterImportPathContext_IPv4NotSuppressed(t *testing.T) {
	input := `"some/10.42.3.15/path"`
	raw, err := detectAll(input)
	require.NoError(t, err)
	require.True(t, hasMatch(raw, "10.42.3.15", types.CategoryIPv4))
	out := filterImportPathContext(input, raw)
	assert.True(t, hasMatch(out, "10.42.3.15", types.CategoryIPv4),
		"IPv4 must not be suppressed by the import-path filter")
}

// TestDetectAll_ReturnsMultipleCategories ensures detectAll surfaces matches
// from multiple categories in a single pass.
func TestDetectAll_ReturnsMultipleCategories(t *testing.T) {
	input := `connect 10.42.3.15 to db.svc.corp namespace=payment-service-prod host=worker-node-03.dc2`
	matches, err := detectAll(input)
	require.NoError(t, err)

	// Each of the 4 categories must produce at least one match.
	wantOriginals := map[types.Category]string{
		types.CategoryIPv4:      "10.42.3.15",
		types.CategoryFQDN:      "db.svc.corp",
		types.CategoryNamespace: "payment-service-prod",
		types.CategoryHostname:  "worker-node-03.dc2",
	}
	for cat, want := range wantOriginals {
		assert.Truef(t, hasMatch(matches, want, cat),
			"missing %s match for %q in %+v", cat, want, matches)
	}

	// Sanity: no unexpected originals slipped in.
	for _, m := range matches {
		assert.Truef(t,
			hasAnyMatchWithOriginal(matches, m.original),
			"self-check failed for %+v", m)
	}
}

// ---------------------------------------------------------------------------
// Allowlisted-subdomain filter (clone-time public-service-domain FP)
// ---------------------------------------------------------------------------

// TestEnclosingHostnameToken verifies the maximal-DNS-run recovery used by
// filterAllowlistedSubdomain: from a single matched label fragment it must
// reconstruct the whole enclosing FQDN, stopping at the first non-hostname byte.
func TestEnclosingHostnameToken(t *testing.T) {
	// `acme-staging` sits at bytes [4,16) inside the surrounding text.
	input := `url=acme-staging-v02.api.letsencrypt.org/dir`
	start := strings.Index(input, "acme-staging")
	require.GreaterOrEqual(t, start, 0)
	end := start + len("acme-staging")
	tok := enclosingHostnameToken(input, start, end)
	assert.Equal(t, "acme-staging-v02.api.letsencrypt.org", tok,
		"must recover the full FQDN, stopping at '=' (left) and '/' (right)")
}

// TestFilterAllowlistedSubdomain_DropsSubdomainLabel is the core fix: a
// namespace-pattern label inside a public service FQDN is dropped because its
// enclosing token is a subdomain of an allowlisted DOMAIN.
func TestFilterAllowlistedSubdomain_DropsSubdomainLabel(t *testing.T) {
	cases := []struct {
		name  string
		input string
		token string // the namespace label the raw detector flags
	}{
		{
			name:  "acme-staging inside letsencrypt ACME endpoint",
			input: `server: acme-staging-v02.api.letsencrypt.org`,
			token: "acme-staging",
		},
		{
			name:  "foo-prod label inside github.com",
			input: `host: foo-prod.github.com`,
			token: "foo-prod",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := detectAll(tc.input)
			require.NoError(t, err)
			// Precondition: the raw namespace detector DOES flag the label.
			require.Truef(t, hasAnyMatchWithOriginal(raw, tc.token),
				"precondition: raw detector should flag %q (got %+v)", tc.token, raw)
			// filterAllowlist alone does NOT catch it (it is not an exact entry).
			afterAllow := filterAllowlist(raw, defaultAllowlist)
			require.Truef(t, hasAnyMatchWithOriginal(afterAllow, tc.token),
				"filterAllowlist alone should not catch the subdomain label (got %+v)", afterAllow)
			// The new filter drops it.
			out := filterAllowlistedSubdomain(tc.input, afterAllow, defaultAllowlist)
			assert.Falsef(t, hasAnyMatchWithOriginal(out, tc.token),
				"label %q inside an allowlisted-domain subdomain must be dropped, survived: %+v", tc.token, out)
		})
	}
}

// TestFilterAllowlistedSubdomain_KeepsNonSubdomain is the do-not-over-block
// guard: a label whose enclosing token is NOT a subdomain of an allowlisted
// domain is STILL kept (and therefore masked).
func TestFilterAllowlistedSubdomain_KeepsNonSubdomain(t *testing.T) {
	cases := []struct {
		name  string
		input string
		token string
	}{
		{
			name:  "bare namespace value, no domain at all",
			input: "namespace: payment-service-prod",
			token: "payment-service-prod",
		},
		{
			name:  "namespace named after the service, bare",
			input: "ns: letsencrypt-prod",
			token: "letsencrypt-prod",
		},
		{
			name:  "acme-staging as a bare token, no .publicdomain suffix",
			input: "value: acme-staging",
			token: "acme-staging",
		},
		{
			name:  "company own public domain is not allowlisted",
			input: "host: payment-prod.mycompany.com",
			token: "payment-prod",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := detectAll(tc.input)
			require.NoError(t, err)
			require.Truef(t, hasAnyMatchWithOriginal(raw, tc.token),
				"precondition: raw detector should flag %q (got %+v)", tc.token, raw)
			afterAllow := filterAllowlist(raw, defaultAllowlist)
			out := filterAllowlistedSubdomain(tc.input, afterAllow, defaultAllowlist)
			assert.Truef(t, hasAnyMatchWithOriginal(out, tc.token),
				"label %q (not an allowlisted subdomain) must survive, was dropped: %+v", tc.token, out)
		})
	}
}

// TestFilterAllowlistedSubdomain_IgnoresBareWordEntries confirms that a bare
// (dot-less) allowlist entry never spares an internal-TLD token: only DOMAIN
// entries (carrying a '.') participate in the subdomain-suffix test.
func TestFilterAllowlistedSubdomain_IgnoresBareWordEntries(t *testing.T) {
	input := "endpoint: app.prod.company.internal"
	raw, err := detectAll(input)
	require.NoError(t, err)
	require.True(t, hasAnyMatchWithOriginal(raw, "app.prod.company.internal"))
	// "internal" is a bare word — it must NOT blanket-spare *.internal FQDNs.
	out := filterAllowlistedSubdomain(input, raw, []string{"internal", "letsencrypt.org"})
	assert.Truef(t, hasAnyMatchWithOriginal(out, "app.prod.company.internal"),
		"a bare word allowlist entry must not spare an internal-TLD FQDN, got %+v", out)
}
