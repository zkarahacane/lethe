// Package engine — generator_test.go is a WHITE-BOX test file
// (package engine, not engine_test) so it can exercise the unexported
// seedFromValue, generateFQDN, generateIPv4, generateNamespace,
// generateHostname, and generateForCategory functions directly.
//
// Test secret is a fixed non-zero constant — never empty, never numeric 0
// (Pitfall 6: gofakeit.New(0) switches to crypto/rand and becomes
// non-deterministic).
package engine

import (
	"regexp"
	"strings"
	"testing"

	"github.com/brianvoe/gofakeit/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/types"
)

// testSecret is the fixed HMAC key used in every generator test.
// Per RESEARCH.md Pitfall 6 + D-08: never use an empty secret in tests,
// because Engine.New() refuses to start without a secret in production
// and an empty key would change the HMAC output across implementations.
var testSecret = []byte("test-secret-for-determinism")

// =============================================================================
// Determinism (GEN-05)
// =============================================================================

// TestSeedFromValueDeterminism verifies that seedFromValue is a deterministic
// pure function of (original, secret).
func TestSeedFromValueDeterminism(t *testing.T) {
	original := "app.prod.company.internal"

	seedA := seedFromValue(original, testSecret)
	seedB := seedFromValue(original, testSecret)
	assert.Equal(t, seedA, seedB, "same input+secret must produce same seed")

	seedC := seedFromValue("different.input.internal", testSecret)
	assert.NotEqual(t, seedA, seedC, "different inputs must produce different seeds")

	seedD := seedFromValue(original, []byte("a-completely-different-secret"))
	assert.NotEqual(t, seedA, seedD, "different secrets must produce different seeds")
}

// TestGeneratorDeterminism verifies the HMAC → gofakeit chain is deterministic
// for every category: 10 calls with the same input+secret produce identical output.
func TestGeneratorDeterminism(t *testing.T) {
	cases := []struct {
		name     string
		original string
		category types.Category
	}{
		{"fqdn", "app.prod.company.internal", types.CategoryFQDN},
		{"ipv4", "10.42.3.15", types.CategoryIPv4},
		{"namespace", "payment-service-prod", types.CategoryNamespace},
		{"hostname", "worker-node-03.dc2", types.CategoryHostname},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seed := seedFromValue(tc.original, testSecret)
			first := generateForCategory(tc.original, tc.category, seed, testSecret)
			for i := 0; i < 10; i++ {
				got := generateForCategory(tc.original, tc.category, seed, testSecret)
				require.Equal(t, first, got,
					"generator must be deterministic across calls (iteration %d): want %q got %q",
					i, first, got)
			}
		})
	}
}

// TestGeneratorDeterminismAcrossInstances verifies that two independent
// gofakeit instances seeded with the same value produce the same sequence
// of words. This guards against gofakeit changing its semantics in a
// non-deterministic direction.
func TestGeneratorDeterminismAcrossInstances(t *testing.T) {
	seed := seedFromValue("anchor", testSecret)
	require.NotZero(t, seed, "seed must be non-zero to avoid gofakeit crypto-random mode")

	f1 := gofakeit.New(seed)
	f2 := gofakeit.New(seed)

	for i := 0; i < 5; i++ {
		w1 := f1.Animal()
		w2 := f2.Animal()
		require.Equal(t, w1, w2,
			"two gofakeit instances with same seed must produce same Animal sequence (index %d)", i)
	}
}

// =============================================================================
// Plausibility — output format (GEN-01..04)
// =============================================================================

// fqdnLabel matches a single DNS label: lowercase alphanumeric + hyphens.
// gofakeit words may contain spaces if multi-word — we do not handle that
// because Animal/Noun/Adjective methods return single tokens.
var fqdnLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9\-]*$`)

// TestGenerateFQDN_Format verifies the FQDN output structure (GEN-01).
//
// Contract: at least 3 dots (4 labels), ends with `.internal`, all-lowercase,
// each label contains only [a-z0-9-].
func TestGenerateFQDN_Format(t *testing.T) {
	seed := seedFromValue("app.prod.company.internal", testSecret)
	out := generateFQDN(seed)

	t.Logf("generateFQDN → %q", out)

	assert.True(t, strings.HasSuffix(out, ".internal"),
		"FQDN must end with .internal: got %q", out)
	assert.GreaterOrEqual(t, strings.Count(out, "."), 3,
		"FQDN must have at least 3 dots (4 labels): got %q", out)
	assert.Equal(t, strings.ToLower(out), out,
		"FQDN must be all-lowercase: got %q", out)

	labels := strings.Split(out, ".")
	require.GreaterOrEqual(t, len(labels), 4,
		"FQDN must have at least 4 labels: got %q", out)
	for i, lab := range labels {
		assert.NotEmpty(t, lab, "label %d must not be empty in %q", i, out)
		assert.True(t, fqdnLabel.MatchString(lab),
			"label %d %q must match [a-z0-9-]+ in %q", i, lab, out)
	}
}

// TestGenerateIPv4_Format verifies the IPv4 output structure (GEN-02).
//
// Contract: 4 octets separated by dots, each octet in [1,254], first octet
// preserved from the original.
func TestGenerateIPv4_Format(t *testing.T) {
	original := "10.42.3.15"
	seed := seedFromValue(original, testSecret)
	out := generateIPv4(original, seed)

	t.Logf("generateIPv4(%q) → %q", original, out)

	assert.True(t, strings.HasPrefix(out, "10."),
		"IPv4 must preserve /8 prefix 10.: got %q", out)

	octets := strings.Split(out, ".")
	require.Len(t, octets, 4, "IPv4 must have exactly 4 octets: got %q", out)

	for i, oct := range octets {
		// Each octet must be 1..254 inclusive (no .0 / .255 broadcast)
		assert.Regexp(t, `^\d{1,3}$`, oct,
			"octet %d must be numeric in %q", i, out)
	}

	// First octet must be exactly "10"
	assert.Equal(t, "10", octets[0], "first octet must be 10")

	// Remaining 3 octets must be in [1, 254]
	for i := 1; i < 4; i++ {
		var n int
		_, err := scanInt(octets[i], &n)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, n, 1, "octet %d must be >= 1", i)
		assert.LessOrEqual(t, n, 254, "octet %d must be <= 254", i)
	}
}

// TestGenerateIPv4_PreservesPrefix verifies that any first octet
// (10, 172, 192, …) is preserved verbatim in the output.
func TestGenerateIPv4_PreservesPrefix(t *testing.T) {
	cases := []struct {
		original string
		want     string
	}{
		{"10.42.3.15", "10."},
		{"192.168.1.1", "192."},
		{"172.16.0.1", "172."},
	}
	for _, tc := range cases {
		t.Run(tc.original, func(t *testing.T) {
			seed := seedFromValue(tc.original, testSecret)
			out := generateIPv4(tc.original, seed)
			assert.True(t, strings.HasPrefix(out, tc.want),
				"IPv4 %q must preserve prefix %q: got %q", tc.original, tc.want, out)
		})
	}
}

// nsRegex matches: <lowercase-noun>-<lowercase-noun>-<env>
var nsRegex = regexp.MustCompile(`^[a-z][a-z0-9]*-[a-z][a-z0-9]*-(prod|staging|dev|qa|uat|test|preprod)$`)

// TestGenerateNamespace_Format verifies the K8s namespace output (GEN-03).
//
// Contract: lowercase, two nouns + env suffix, env preserved from original.
func TestGenerateNamespace_Format(t *testing.T) {
	cases := []struct {
		original string
		wantEnv  string
	}{
		{"payment-service-prod", "prod"},
		{"auth-svc-staging", "staging"},
		{"frontend-app-dev", "dev"},
		{"api-gateway-preprod", "preprod"},
		{"db-cluster-qa", "qa"},
	}
	for _, tc := range cases {
		t.Run(tc.original, func(t *testing.T) {
			seed := seedFromValue(tc.original, testSecret)
			out := generateNamespace(tc.original, seed)

			t.Logf("generateNamespace(%q) → %q", tc.original, out)

			assert.True(t, strings.HasSuffix(out, "-"+tc.wantEnv),
				"namespace must preserve env suffix -%s: got %q", tc.wantEnv, out)
			assert.Equal(t, strings.ToLower(out), out,
				"namespace must be all-lowercase: got %q", out)
			assert.True(t, nsRegex.MatchString(out),
				"namespace must match noun-noun-env pattern: got %q", out)
		})
	}
}

// hostnameRegex matches: <adjective>-<noun>-NN.zoneN where NN is 2 digits
// and N is 1 digit.
var hostnameRegex = regexp.MustCompile(`^[a-z][a-z0-9]*-[a-z][a-z0-9]*-\d{2}\.zone\d$`)

// TestGenerateHostname_Format verifies the hostname output structure (GEN-04).
//
// Contract: lowercase, adjective-noun-NN.zoneN where NN is in [01,99] and N
// is in [1,9].
func TestGenerateHostname_Format(t *testing.T) {
	seed := seedFromValue("worker-node-03.dc2", testSecret)
	out := generateHostname(seed)

	t.Logf("generateHostname → %q", out)

	assert.Equal(t, strings.ToLower(out), out,
		"hostname must be all-lowercase: got %q", out)
	assert.True(t, hostnameRegex.MatchString(out),
		"hostname must match adjective-noun-NN.zoneN pattern: got %q", out)

	// Sanity-split: confirm zone digit is in [1,9]
	parts := strings.Split(out, ".zone")
	require.Len(t, parts, 2, "hostname must contain exactly one '.zone' separator: %q", out)
	var z int
	_, err := scanInt(parts[1], &z)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, z, 1, "zone digit must be >= 1")
	assert.LessOrEqual(t, z, 9, "zone digit must be <= 9")
}

// =============================================================================
// Uniqueness
// =============================================================================

// TestGeneratorUniqueness generates fakes for 100 distinct inputs across all
// 4 categories and verifies at least 95% of outputs per category are unique.
// gofakeit has rich vocabulary (~hundreds of nouns/animals/adjectives) so true
// collisions inside this sample are rare but tolerated.
func TestGeneratorUniqueness(t *testing.T) {
	cases := []struct {
		name     string
		category types.Category
		mkInput  func(i int) string
	}{
		{"fqdn", types.CategoryFQDN, func(i int) string {
			return "host-" + itoaSimple(i) + ".prod.company.internal"
		}},
		{"ipv4", types.CategoryIPv4, func(i int) string {
			return "10." + itoaSimple(i) + ".0.1"
		}},
		{"namespace", types.CategoryNamespace, func(i int) string {
			return "service-" + itoaSimple(i) + "-prod"
		}},
		{"hostname", types.CategoryHostname, func(i int) string {
			return "worker-" + itoaSimple(i) + "-01.dc1"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(map[string]struct{}, 100)
			for i := 0; i < 100; i++ {
				original := tc.mkInput(i)
				seed := seedFromValue(original, testSecret)
				fake := generateForCategory(original, tc.category, seed, testSecret)
				seen[fake] = struct{}{}
			}
			// Allow up to 5% collisions for small categories (e.g. zone digit overlap)
			assert.GreaterOrEqual(t, len(seen), 95,
				"%s: expected at least 95 unique fakes out of 100, got %d", tc.name, len(seen))
		})
	}
}

// =============================================================================
// Edge cases
// =============================================================================

// TestSeedFromValueNonZero verifies that for a broad range of practical
// inputs, seedFromValue never returns 0. A 0 seed would switch gofakeit to
// crypto/rand mode and break determinism (Pitfall 6, T-01-09).
func TestSeedFromValueNonZero(t *testing.T) {
	inputs := []string{
		"",  // empty input — HMAC still produces a digest
		"a", // single byte
		"app.prod.company.internal",
		"10.42.3.15",
		"payment-service-prod",
		"worker-node-03.dc2",
		strings.Repeat("x", 1024), // long input
	}
	for _, in := range inputs {
		t.Run("input="+truncate(in, 20), func(t *testing.T) {
			seed := seedFromValue(in, testSecret)
			assert.NotZero(t, seed,
				"seedFromValue(%q) must be non-zero — gofakeit.New(0) is non-deterministic", in)
		})
	}
}

// TestGenerateForCategoryUnknownPanics verifies the dispatcher panics on
// unknown category (programming error, not user input).
func TestGenerateForCategoryUnknownPanics(t *testing.T) {
	defer func() {
		r := recover()
		require.NotNil(t, r, "generateForCategory must panic on unknown category")
		msg, ok := r.(string)
		require.True(t, ok, "panic value must be a string, got %T", r)
		assert.Contains(t, msg, "unknown category")
	}()
	generateForCategory("ignored", types.Category("nope"), 42, testSecret)
}

// =============================================================================
// Helpers
// =============================================================================

// scanInt parses a decimal string into *out without importing fmt for testing.
// Returns the number of bytes consumed and an error on invalid input.
func scanInt(s string, out *int) (int, error) {
	var n int
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return i, assertErrInvalid(s)
		}
		n = n*10 + int(c-'0')
	}
	*out = n
	return len(s), nil
}

func assertErrInvalid(s string) error {
	return &invalidIntError{s: s}
}

type invalidIntError struct{ s string }

func (e *invalidIntError) Error() string { return "not a valid integer: " + e.s }

// itoaSimple stringifies a non-negative int — used only by uniqueness inputs.
func itoaSimple(n int) string {
	if n == 0 {
		return "0"
	}
	buf := make([]byte, 0, 4)
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	return string(buf)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		if s == "" {
			return "<empty>"
		}
		return s
	}
	return s[:n] + "..."
}
