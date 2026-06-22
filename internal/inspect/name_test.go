package inspect

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"pgregory.net/rapid"
)

// newTestEngineWithSecret creates an engine with a specific secret for use in
// Namer tests that need to verify secret participation.
func newTestEngineWithSecret(t *testing.T, secret []byte) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	store, err := mapping.Open(filepath.Join(dir, "namer-test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	eng, err := engine.New(secret, store)
	require.NoError(t, err)
	return eng
}

// TestNamer_Deterministic verifies that FakeRoot is deterministic:
// same (secret, realRoot, probe) always returns the same value.
func TestNamer_Deterministic(t *testing.T) {
	eng := newTestEngineWithSecret(t, []byte("test-secret-fixed"))
	namer := heuristicNamer{eng: eng}

	result1 := namer.FakeRoot("payment", 0)
	result2 := namer.FakeRoot("payment", 0)
	assert.Equal(t, result1, result2, "FakeRoot must return the same value for repeated calls with the same inputs")
	assert.NotEmpty(t, result1, "FakeRoot must return a non-empty string")
}

// TestNamer_ProbeShiftsResult verifies that probe offset produces a different value.
func TestNamer_ProbeShiftsResult(t *testing.T) {
	eng := newTestEngineWithSecret(t, []byte("test-secret-fixed"))
	namer := heuristicNamer{eng: eng}

	r0 := namer.FakeRoot("payment", 0)
	r1 := namer.FakeRoot("payment", 1)
	assert.NotEqual(t, r0, r1, "FakeRoot('payment', 0) must differ from FakeRoot('payment', 1)")
}

// TestNamer_SecretParticipation verifies that two engines with different secrets
// produce different FakeRoot values for the same input.
func TestNamer_SecretParticipation(t *testing.T) {
	eng1 := newTestEngineWithSecret(t, []byte("secret-alpha"))
	eng2 := newTestEngineWithSecret(t, []byte("secret-beta"))

	n1 := heuristicNamer{eng: eng1}
	n2 := heuristicNamer{eng: eng2}

	r1 := n1.FakeRoot("payment", 0)
	r2 := n2.FakeRoot("payment", 0)
	assert.NotEqual(t, r1, r2, "different secrets must produce different fake roots for the same realRoot")
}

// TestNamer_CompileTimeInterface verifies the var _ Namer = heuristicNamer{} assertion compiles.
func TestNamer_CompileTimeInterface(t *testing.T) {
	var _ Namer = heuristicNamer{}
}

// TestNamer_Deterministic_Rapid is a property-based test verifying that FakeRoot
// is a pure deterministic function of (secret, realRoot, probe).
// Uses a pre-built engine shared across rapid iterations (the secret is fixed for
// determinism; rapid generates the realRoot and probe inputs).
func TestNamer_Deterministic_Rapid(t *testing.T) {
	// Build the engine outside the rapid.Check closure — rapid.T does not satisfy
	// the *testing.T parameter of newTestEngineWithSecret.
	eng := newTestEngineWithSecret(t, []byte("rapid-test-secret"))
	namer := heuristicNamer{eng: eng}

	rapid.Check(t, func(rt *rapid.T) {
		root := rapid.StringMatching(`[a-z][a-z0-9]{2,10}`).Draw(rt, "root")
		probe := rapid.Uint64Range(0, 5).Draw(rt, "probe")

		r1 := namer.FakeRoot(root, probe)
		r2 := namer.FakeRoot(root, probe)
		if r1 != r2 {
			rt.Fatalf("FakeRoot(%q, %d) = %q on first call but %q on second call — not deterministic",
				root, probe, r1, r2)
		}
	})
}

// classifyShape applies the default convention vocabulary to a shape's tokens,
// mirroring the orchestrator's Stage-3 classify pass. The substitutable-token
// fallback in applyFakeRoot relies on Token.IsConvention being set, so tests
// that exercise the fallback must classify the shape first.
func classifyShape(value string, cat engine.Category) Shape {
	sh := Tokenize(value, cat)
	cls := NewHeuristicClassifier(nil)
	for j, tok := range sh.Tokens {
		sh.Tokens[j].IsConvention = cls.Keep(tok.Text, ClassifyContext{Category: cat})
	}
	return sh
}

// TestApplyFakeRoot_ShapePreserving verifies the shape-preserving substitution
// from the CONTEXT worked example:
//
//	payment-service-prod → river-service-prod
//	payment.prod.internal → river.prod.internal
//	payment-db-03 → river-db-03
//
// When the family root IS present as a token, fakeRoot replaces it verbatim and
// substituted=true. The substitutable-token fallback (root absent) is covered by
// TestApplyFakeRoot_SubstitutableFallback.
func TestApplyFakeRoot_ShapePreserving(t *testing.T) {
	eng := newTestEngineWithSecret(t, []byte("apply-fake-root-secret"))
	namer := heuristicNamer{eng: eng}

	cases := []struct {
		name       string
		value      string
		cat        engine.Category
		realRoot   string
		fakeRoot   string
		want       string
		wantSubbed bool
	}{
		{
			name:       "namespace: root replaced, convention tokens kept",
			value:      "payment-service-prod",
			cat:        engine.CategoryNamespace,
			realRoot:   "payment",
			fakeRoot:   "river",
			want:       "river-service-prod",
			wantSubbed: true,
		},
		{
			name:       "fqdn: root replaced, FQDN depth preserved",
			value:      "payment.prod.internal",
			cat:        engine.CategoryFQDN,
			realRoot:   "payment",
			fakeRoot:   "river",
			want:       "river.prod.internal",
			wantSubbed: true,
		},
		{
			name:       "hostname: root replaced, numeric index preserved",
			value:      "payment-db-03",
			cat:        engine.CategoryHostname,
			realRoot:   "payment",
			fakeRoot:   "river",
			want:       "river-db-03",
			wantSubbed: true,
		},
		{
			name:       "single token: bare root replaced",
			value:      "payment",
			cat:        engine.CategoryNamespace,
			realRoot:   "payment",
			fakeRoot:   "river",
			want:       "river",
			wantSubbed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shape := classifyShape(tc.value, tc.cat)
			got, subbed := applyFakeRoot(shape, tc.realRoot, tc.fakeRoot, namer)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantSubbed, subbed)
		})
	}
}

// TestApplyFakeRoot_SubstitutableFallback verifies requirement C: when the
// family root is NOT a token in a candidate's shape, applyFakeRoot substitutes
// the first non-convention, non-numeric token present instead of passing the
// value through unchanged.
func TestApplyFakeRoot_SubstitutableFallback(t *testing.T) {
	eng := newTestEngineWithSecret(t, []byte("fallback-secret"))
	namer := heuristicNamer{eng: eng}

	t.Run("root absent: identifying token substituted, value changes", func(t *testing.T) {
		// realRoot "payment" is not in "auth-service-prod"; the first
		// substitutable token is "auth" → it gets anonymized.
		shape := classifyShape("auth-service-prod", engine.CategoryNamespace)
		got, subbed := applyFakeRoot(shape, "payment", "river", namer)
		assert.True(t, subbed, "an identifying token (auth) must be substituted")
		assert.NotEqual(t, "auth-service-prod", got, "value must change (no passthrough)")
		// Convention tokens and the structure are preserved.
		assert.Regexp(t, `^[a-z0-9-]+-service-prod$`, got)
		assert.NotContains(t, got, "auth", "the real identifying token must be replaced")
	})

	t.Run("only-convention value: no substitution, passthrough flagged", func(t *testing.T) {
		// "test.cluster.local" — every label is a convention word, so there is
		// no substitutable token. applyFakeRoot must report substituted=false.
		shape := classifyShape("test.cluster.local", engine.CategoryFQDN)
		got, subbed := applyFakeRoot(shape, "test.cluster.local", "river", namer)
		assert.False(t, subbed, "a fully-convention value has no substitutable token")
		assert.Equal(t, "test.cluster.local", got, "value is reconstructed unchanged")
	})

	t.Run("compound identifying labels: org token replaced, ecosystem/convention tail kept", func(t *testing.T) {
		// "orgcorp-master.cache.svc.cluster.local": master/cache/svc/cluster/local
		// are convention/structural; "orgcorp" is the only org-classified token →
		// it is substituted even though the family root ("nomatch") is absent.
		// (Under D-03 an ecosystem token like "redis" would be KEPT verbatim — see
		// TestApplyFakeRoot_MultiTokenOrgGated; this case pins the ORG fallback.)
		shape := classifyShape("orgcorp-master.cache.svc.cluster.local", engine.CategoryFQDN)
		got, subbed := applyFakeRoot(shape, "nomatch", "river", namer)
		assert.True(t, subbed)
		assert.NotEqual(t, "orgcorp-master.cache.svc.cluster.local", got)
		assert.NotContains(t, strings.ToLower(got), "orgcorp", "the org token must be replaced")
		assert.Contains(t, got, "-master.cache.svc.cluster.local",
			"convention/structural tail must be preserved verbatim")
	})
}

// TestApplyFakeRoot_MultiTokenOrgGated verifies D-03 / SUBST-01: every
// org-classified token in a shape is rewritten (not just the family root), while
// ecosystem / structural / numeric / convention / public-SLD tokens are
// preserved verbatim. No org token may survive in any segment (SC1 / SC4).
func TestApplyFakeRoot_MultiTokenOrgGated(t *testing.T) {
	eng := newTestEngineWithSecret(t, []byte("multi-token-secret"))
	namer := heuristicNamer{eng: eng}

	t.Run("compound: BOTH org tokens rewritten, no Orgcorp residue", func(t *testing.T) {
		// "Orgcorp.Billing" — orgcorp is the family root, billing is a second org
		// token. Both must be pseudonymized; neither org token survives.
		shape := classifyShape("Orgcorp.Billing", engine.CategoryFQDN)
		got, subbed := applyFakeRootProbe(shape, "orgcorp", "skyhaven", namer, 0)
		assert.True(t, subbed, "an org compound must report substituted=true")
		assert.NotContains(t, strings.ToLower(got), "orgcorp", "org root must not survive in any segment")
		assert.NotContains(t, strings.ToLower(got), "billing", "the second org token must also be rewritten")
		// Structure preserved: still a two-label dotted FQDN.
		assert.Regexp(t, `^[a-z0-9]+\.[a-z0-9]+$`, got, "FQDN depth (2 labels) and dot delimiter preserved")
		// Probe-0 family root uses the supplied fakeRoot verbatim.
		assert.Equal(t, "skyhaven", strings.Split(got, ".")[0], "family root at probe 0 uses the supplied fakeRoot")
	})

	t.Run("camelCase compound: every org segment rewritten", func(t *testing.T) {
		// "OrgcorpBilling" tokenizes to [Orgcorp, Billing] (D-04). Both org.
		shape := classifyShape("OrgcorpBilling", engine.CategoryTerm)
		got, subbed := applyFakeRootProbe(shape, "orgcorp", "skyhaven", namer, 0)
		assert.True(t, subbed)
		assert.NotContains(t, strings.ToLower(got), "orgcorp")
		assert.NotContains(t, strings.ToLower(got), "billing")
		// No delimiter injected by the camelCase split → result is a single run.
		assert.NotContains(t, got, ".")
		assert.NotContains(t, got, "-")
	})

	t.Run("structural tail preserved: svc/cluster/local kept, org root rewritten", func(t *testing.T) {
		// orgcorp.svc.cluster.local — svc/cluster/local are convention/known;
		// only orgcorp is org-classified.
		shape := classifyShape("orgcorp.svc.cluster.local", engine.CategoryFQDN)
		got, subbed := applyFakeRootProbe(shape, "orgcorp", "skyhaven", namer, 0)
		assert.True(t, subbed)
		assert.Equal(t, "skyhaven.svc.cluster.local", got,
			"structural/convention tail must be preserved verbatim, only org root rewritten")
	})

	t.Run("public-SLD host preserved verbatim (microsoft.com)", func(t *testing.T) {
		// microsoft.com is a public-infra SLD child — no segment carries an org
		// fingerprint, so the whole host is preserved (SC4).
		shape := classifyShape("microsoft.com", engine.CategoryFQDN)
		got, subbed := applyFakeRootProbe(shape, "microsoft", "skyhaven", namer, 0)
		assert.False(t, subbed, "a public-SLD host has no org token to substitute")
		assert.Equal(t, "microsoft.com", got, "public-SLD host kept verbatim")
	})

	t.Run("numeric index preserved during multi-token substitution", func(t *testing.T) {
		// orgcorp-billing-03 — both org tokens rewritten, the numeric index kept.
		shape := classifyShape("orgcorp-billing-03", engine.CategoryHostname)
		got, subbed := applyFakeRootProbe(shape, "orgcorp", "skyhaven", namer, 0)
		assert.True(t, subbed)
		assert.NotContains(t, strings.ToLower(got), "orgcorp")
		assert.NotContains(t, strings.ToLower(got), "billing")
		assert.True(t, strings.HasSuffix(got, "-03"), "numeric index preserved verbatim")
	})

	t.Run("probe-0 single-org-token is byte-identical to legacy output", func(t *testing.T) {
		// A single org token with a convention tail: probe-0 must match the legacy
		// applyFakeRoot path exactly (back-compat).
		shape := classifyShape("payment-service-prod", engine.CategoryNamespace)
		got, subbed := applyFakeRootProbe(shape, "payment", "river", namer, 0)
		assert.True(t, subbed)
		assert.Equal(t, "river-service-prod", got, "probe-0 single-org-token output unchanged")
	})
}

// TestApplyFakeRoot_SubMappings verifies that applyFakeRootProbe (via the
// decomposition helper) reports the per-segment org substitutions so Stage 6 can
// record them on the Suggestion for freeze/preview.
func TestApplyFakeRoot_SubMappings(t *testing.T) {
	eng := newTestEngineWithSecret(t, []byte("submapping-secret"))
	namer := heuristicNamer{eng: eng}

	shape := classifyShape("Orgcorp.Billing", engine.CategoryFQDN)
	got, subbed, subs := applyFakeRootProbeDecomposed(shape, "orgcorp", "skyhaven", namer, 0)
	assert.True(t, subbed)
	require.GreaterOrEqual(t, len(subs), 2, "both org segments must be reported as sub-mappings")

	// Each sub-mapping pairs an original org segment with its fake; no org
	// original may equal its fake.
	byOriginal := make(map[string]string)
	for _, sm := range subs {
		assert.NotEmpty(t, sm.Original)
		assert.NotEmpty(t, sm.Fake)
		assert.NotEqual(t, strings.ToLower(sm.Original), strings.ToLower(sm.Fake),
			"a sub-mapping must rewrite its segment")
		byOriginal[strings.ToLower(sm.Original)] = sm.Fake
	}
	assert.Contains(t, byOriginal, "orgcorp", "the org root must be a reported sub-mapping")
	assert.Contains(t, byOriginal, "billing", "the second org segment must be a reported sub-mapping")
	assert.Equal(t, "skyhaven", byOriginal["orgcorp"], "the root sub-mapping uses the supplied fakeRoot at probe 0")

	// The rebuilt compound must be consistent with the sub-mappings (no residue).
	assert.NotContains(t, strings.ToLower(got), "orgcorp")
	assert.NotContains(t, strings.ToLower(got), "billing")
}

// TestSubMapping_LeakGuard verifies the new decomposition field never leaks a
// raw original org segment into the serialized suggestion JSON (T-27-01). The
// Original is json:"-" leak-guarded exactly as Entity.RealRoot is.
func TestSubMapping_LeakGuard(t *testing.T) {
	const sentinel = "ORGCORP_SECRET_SEGMENT"
	s := Suggestion{
		Fake:       "skyhaven.ledger",
		Confidence: ConfidenceHigh,
		Why:        "org compound",
		SubMappings: []SubMapping{
			{Original: sentinel, Fake: "skyhaven"},
			{Original: "Billing", Fake: "ledger"},
		},
	}
	jsonBytes, err := json.Marshal(s)
	require.NoError(t, err)
	require.NotContains(t, string(jsonBytes), sentinel,
		"LEAK GUARD FAILED: a raw org segment appeared in the serialized Suggestion. "+
			"SubMapping.Original must carry the json:\"-\" tag.")
	require.NotContains(t, string(jsonBytes), "Billing",
		"no raw org segment may serialize from a SubMapping")
	require.Contains(t, string(jsonBytes), "skyhaven", "the client-visible fake must serialize")
}

// TestNamer_NoZeroSeed verifies that the namer does not pass zero to gofakeit.New.
// Zero seed causes gofakeit to use crypto/rand → non-deterministic output.
// engine.SeedForRoot already zero-guards, so this test also validates that guard.
func TestNamer_NoZeroSeed(t *testing.T) {
	eng := newTestEngineWithSecret(t, []byte("zero-guard-test-secret"))
	namer := heuristicNamer{eng: eng}

	roots := []string{"a", "b", "ab", "x", "zero", "payment", "billing", "auth"}
	for _, root := range roots {
		r1 := namer.FakeRoot(root, 0)
		r2 := namer.FakeRoot(root, 0)
		assert.Equal(t, r1, r2, "FakeRoot(%q, 0) must be deterministic (zero-seed guard)", root)
		assert.NotEmpty(t, r1, "FakeRoot(%q, 0) must never be empty", root)
	}
}
