// Package engine_test — black-box tests for the allowlisted-subdomain clone-time
// false-positive guard (the flux/cert-manager `acme-staging-v02.api.letsencrypt.org`
// case). These tests exercise the full Anonymize pipeline (and the store-driven
// Deanonymize reverse pass), so they live in the external test package.
package engine_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// TestAnonymize_LeavesPublicServiceSubdomainVerbatim is the headline fix:
// a DNS label that matches the namespace pattern but sits inside a public
// third-party service FQDN must NOT be masked at clone time. The whole input is
// returned byte-for-byte, and a round-trip is the identity.
func TestAnonymize_LeavesPublicServiceSubdomainVerbatim(t *testing.T) {
	eng := newTestEngine(t)

	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "letsencrypt ACME staging endpoint (cert-manager)",
			input: "acmeServer: acme-staging-v02.api.letsencrypt.org\n",
		},
		{
			name:  "foo-prod label inside github.com",
			input: "host: foo-prod.github.com\n",
		},
		{
			name:  "label inside an s3 amazonaws endpoint",
			input: "bucket: backups-prod.s3.amazonaws.com\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := eng.Anonymize([]byte(tc.input))
			require.NoError(t, err)
			assert.Equal(t, tc.input, string(out),
				"public-service-domain subdomain must be returned verbatim")

			// Round-trip identity (Deanonymize is store-driven; nothing was
			// minted, so it is a no-op).
			back, err := eng.Deanonymize(out)
			require.NoError(t, err)
			assert.Equal(t, tc.input, string(back), "round-trip must be identity")
		})
	}
}

// TestDetect_NoNamespaceMatchForACMELabel proves the inspect/suggest path
// (eng.Detect) also drops the acme-staging label, so it never surfaces as an
// extraction suggestion.
func TestDetect_NoNamespaceMatchForACMELabel(t *testing.T) {
	eng := newTestEngine(t)

	input := []byte("acmeServer: acme-staging-v02.api.letsencrypt.org\n")
	occ, err := eng.Detect(input)
	require.NoError(t, err)

	for _, o := range occ {
		assert.NotEqualf(t, "acme-staging", o.Value,
			"acme-staging label inside letsencrypt FQDN must not surface in Detect (got %+v)", occ)
		assert.NotEqualf(t, engine.CategoryNamespace, o.Category,
			"no namespace occurrence expected for the ACME endpoint, got %+v", o)
	}
}

// TestAnonymize_StillMasksBareFrozenServiceName confirms a FROZEN bare infra
// value (a namespace named after a service, a plain namespace value, the bare
// `acme-staging` token, a company-owned public domain) is substituted by the
// store-driven sweep and round-trips. Phase 26: substitution requires a frozen
// row, so each value is seeded.
func TestAnonymize_StillMasksBareFrozenServiceName(t *testing.T) {
	cases := []struct {
		name     string
		original string
		fake     string
	}{
		{"plain namespace value", "payment-service-prod", "river-cascade-prod"},
		{"namespace named after the service", "letsencrypt-prod", "skyhaven-prod"},
		{"bare acme-staging token", "acme-staging", "river-cascade-staging"},
		{"company own public domain", "payment-prod.mycompany.com", "atlas-prod.example.org"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := t.TempDir() + "/bare.db"
			store, err := mapping.Open(dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			require.NoError(t, store.Put(tc.original, tc.fake, engine.CategoryNamespace))
			eng, err := engine.New([]byte(testSecret), store)
			require.NoError(t, err)

			input := tc.original + "\n"
			out, err := eng.Anonymize([]byte(input))
			require.NoError(t, err)
			assert.NotEqualf(t, input, string(out),
				"frozen bare infra value must be anonymized: %q", input)
			assert.Contains(t, string(out), tc.fake, "the frozen fake is spliced in")

			back, err := eng.Deanonymize(out)
			require.NoError(t, err)
			assert.Equal(t, input, string(back), "round-trip must restore the original")
		})
	}
}

// TestAnonymize_FrozenMappingAppliedLiterally documents a LOCKED Phase 26
// consequence: the clone is a pure table-applier, so a frozen `acme-staging ->
// fake` row IS now applied to the `acme-staging` substring even inside the
// public `acme-staging-v02.api.letsencrypt.org` FQDN. The old clone-time
// allowlisted-subdomain guard (filterAllowlistedSubdomain) is REMOVED from the
// Anonymize path — false-positive protection now lives at scan/freeze time
// (Detect still applies the guard, so the operator is never offered the
// `acme-staging` label inside a public FQDN to freeze in the first place).
func TestAnonymize_FrozenMappingAppliedLiterally(t *testing.T) {
	dbPath := t.TempDir() + "/frozen.db"
	store, err := mapping.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	const frozenFake = "river-cascade-staging"
	require.NoError(t, store.Put("acme-staging", frozenFake, engine.CategoryNamespace))

	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)

	// Inside the public FQDN: the table is applied literally (no clone-time guard).
	input := []byte("acmeServer: acme-staging-v02.api.letsencrypt.org\n")
	out, err := eng.Anonymize(input)
	require.NoError(t, err)
	assert.Contains(t, string(out), frozenFake,
		"the frozen mapping is applied literally by the store-driven sweep")
	assert.NotContains(t, string(out), "acme-staging-",
		"the acme-staging substring is substituted even inside the public FQDN")

	// Round-trip still holds for the whole blob.
	back, err := eng.Deanonymize(out)
	require.NoError(t, err)
	assert.Equal(t, string(input), string(back), "round-trip must restore the original")

	// The subdomain false-positive guard now lives at DETECTION time: Detect
	// must NOT surface the acme-staging label inside the public FQDN, so the
	// operator is never offered it to freeze.
	occ, err := eng.Detect(input)
	require.NoError(t, err)
	for _, o := range occ {
		assert.NotEqual(t, "acme-staging", o.Value,
			"Detect must keep the public-FQDN subdomain out of the suggestion set")
	}

	// Sanity: the bare token IS still rewritten.
	bareOut, err := eng.Anonymize([]byte("value: acme-staging\n"))
	require.NoError(t, err)
	assert.Equalf(t, "value: "+frozenFake+"\n", string(bareOut),
		"bare acme-staging must resolve to the frozen mapping, got %q", bareOut)
}

// TestAnonymize_FrozenSubstitutionDeterministic confirms determinism is
// preserved: two independent engines over equal frozen tables substitute a
// frozen value identically, and an un-frozen public endpoint is left verbatim
// identically on both.
func TestAnonymize_FrozenSubstitutionDeterministic(t *testing.T) {
	newEng := func() *engine.Engine {
		store, err := mapping.Open(t.TempDir() + "/det.db")
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		require.NoError(t, store.Put("payment-service-prod", "river-cascade-prod", engine.CategoryNamespace))
		eng, err := engine.New([]byte(testSecret), store)
		require.NoError(t, err)
		return eng
	}
	eng1 := newEng()
	eng2 := newEng()

	// Un-frozen public endpoint: verbatim on both (nothing in the table matches).
	acme := []byte("server: acme-staging-v02.api.letsencrypt.org\n")
	out1, err := eng1.Anonymize(acme)
	require.NoError(t, err)
	out2, err := eng2.Anonymize(acme)
	require.NoError(t, err)
	assert.Equal(t, string(out1), string(out2))
	assert.Equal(t, string(acme), string(out1), "un-frozen endpoint verbatim on both engines")

	// Frozen bare value: substituted identically across both.
	bare := []byte("namespace: payment-service-prod\n")
	b1, err := eng1.Anonymize(bare)
	require.NoError(t, err)
	b2, err := eng2.Anonymize(bare)
	require.NoError(t, err)
	assert.Equal(t, string(b1), string(b2),
		"equal frozen tables → deterministic substitution across engines")
	assert.NotEqual(t, string(bare), string(b1), "frozen bare value substituted")
}
