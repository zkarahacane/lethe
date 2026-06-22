// Package engine_test — black-box tests for the PatternSet extension and
// the NewWithPatterns constructor (D-05, D-06).
//
// These tests cover the additive pattern-set extension on top of the
// existing engine.New surface:
//   - PatternSet.ExtraFQDNTLDs   — operator-supplied internal TLDs merged
//     into the FQDN detector alternation.
//   - PatternSet.ExtraNamespaceSuffixes — operator-supplied environment
//     suffixes merged into the Namespace detector alternation.
//   - PatternSet.AllowlistAdditions — operator-supplied allowlist entries
//     merged with the defaultAllowlist before filterAllowlist runs.
//
// Validation rules (D-06):
//   - empty secret rejected (parity with engine.New).
//   - ExtraFQDNTLDs entries must start with '.' (operator-supplied TLDs).
//   - empty AllowlistAdditions entries are rejected (degenerate config).
//
// Phase 1 invariant preservation (ENG-01..05) is exercised by the
// existing engine_test.go suite — these tests focus on the additive
// surface only.
package engine_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// newTestEngineWithPatterns builds an Engine via NewWithPatterns backed by
// a fresh temporary bbolt store. Mirrors newTestEngine but threads a
// PatternSet through.
func newTestEngineWithPatterns(tb helperTB, set engine.PatternSet) *engine.Engine {
	store := newTestStore(tb)
	eng, err := engine.NewWithPatterns([]byte(testSecret), store, set)
	require.NoError(tb, err)
	return eng
}

// -----------------------------------------------------------------------------
// Constructor surface (D-06)
// -----------------------------------------------------------------------------

// TestNewWithPatterns_RejectsEmptySecret mirrors the empty-secret guard on
// engine.New so the additive constructor offers identical D-08 protection.
func TestNewWithPatterns_RejectsEmptySecret(t *testing.T) {
	store := newTestStore(t)
	_, err := engine.NewWithPatterns(nil, store, engine.PatternSet{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret must not be empty")

	_, err = engine.NewWithPatterns([]byte{}, store, engine.PatternSet{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret must not be empty")
}

// TestNewWithPatterns_RejectsBadTLD verifies the validation rule that every
// ExtraFQDNTLDs entry must start with a dot — protecting operators from a
// typo that would silently leak FQDN matches into the detector alternation.
func TestNewWithPatterns_RejectsBadTLD(t *testing.T) {
	store := newTestStore(t)
	_, err := engine.NewWithPatterns([]byte("s"), store, engine.PatternSet{
		ExtraFQDNTLDs: []string{"myco"}, // missing leading dot
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must start with '.'")
	assert.Contains(t, err.Error(), "myco")
}

// TestNewWithPatterns_RejectsEmptyAllowlistEntry verifies the validation
// rule that bans empty AllowlistAdditions entries — an empty allowlist
// entry would silently match every value via the path-prefix check.
func TestNewWithPatterns_RejectsEmptyAllowlistEntry(t *testing.T) {
	store := newTestStore(t)
	_, err := engine.NewWithPatterns([]byte("s"), store, engine.PatternSet{
		AllowlistAdditions: []string{""},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AllowlistAdditions")
}

// TestNewWithPatterns_EmptySetMatchesNewDefaults verifies the bridge invariant:
// NewWithPatterns(secret, store, PatternSet{}) behaves identically to
// New(secret, store) — the existing default TLDs, namespace suffixes, and
// allowlist still apply at DETECTION time. Phase 26: the PatternSet configures
// the Detect regexps (scan-time), not Anonymize (a pure table-applier), so these
// are asserted through Detect.
func TestNewWithPatterns_EmptySetMatchesNewDefaults(t *testing.T) {
	eng := newTestEngineWithPatterns(t, engine.PatternSet{})

	// Default internal TLD detection still works.
	occ, err := eng.Detect([]byte("ping app.prod.company.internal"))
	require.NoError(t, err)
	assert.True(t, occHasValue(occ, "app.prod.company.internal"), "default .internal TLD detected")

	// Default namespace suffix detection still works.
	occ, err = eng.Detect([]byte("ns payment-service-prod"))
	require.NoError(t, err)
	assert.True(t, occHasValue(occ, "payment-service-prod"), "default -prod namespace detected")

	// Default allowlist still suppresses Go import path style names.
	occ, err = eng.Detect([]byte(`import "github.com/x/y"`))
	require.NoError(t, err)
	assert.False(t, occHasValue(occ, "github.com/x/y"), "default allowlist keeps github.com out of Detect")
}

// occHasValue reports whether any Occurrence has the given Value.
func occHasValue(occ []engine.Occurrence, value string) bool {
	for _, o := range occ {
		if o.Value == value {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// PatternSet.ExtraFQDNTLDs (D-05)
// -----------------------------------------------------------------------------

// TestNewWithPatterns_ExtraFQDNTLDs verifies that an operator-supplied internal
// TLD is honored by the FQDN detector AND that the default TLDs keep matching
// alongside the extras. Phase 26: asserted via Detect (the PatternSet configures
// the scan-time regexps).
func TestNewWithPatterns_ExtraFQDNTLDs(t *testing.T) {
	eng := newTestEngineWithPatterns(t, engine.PatternSet{
		ExtraFQDNTLDs: []string{".myco"},
	})

	// New TLD is now detected.
	occ, err := eng.Detect([]byte("call app.dc1.example.myco for status"))
	require.NoError(t, err)
	assert.True(t, occHasValue(occ, "app.dc1.example.myco"), "extra TLD .myco must be detected")

	// Default TLD continues to be detected.
	occ, err = eng.Detect([]byte("call app.prod.company.internal"))
	require.NoError(t, err)
	assert.True(t, occHasValue(occ, "app.prod.company.internal"), "default .internal TLD must still be detected")
}

// -----------------------------------------------------------------------------
// PatternSet.ExtraNamespaceSuffixes (D-05)
// -----------------------------------------------------------------------------

// TestNewWithPatterns_ExtraNamespaceSuffixes verifies an operator-supplied env
// suffix (`-perf`) is honored AND that the defaults still match — at DETECTION
// time (Phase 26).
func TestNewWithPatterns_ExtraNamespaceSuffixes(t *testing.T) {
	eng := newTestEngineWithPatterns(t, engine.PatternSet{
		ExtraNamespaceSuffixes: []string{"-perf"},
	})

	// New suffix is now detected.
	occ, err := eng.Detect([]byte("ns payment-svc-perf running"))
	require.NoError(t, err)
	assert.True(t, occHasValue(occ, "payment-svc-perf"), "extra namespace suffix -perf must be detected")

	// Default suffix continues to be detected.
	occ, err = eng.Detect([]byte("ns payment-service-prod live"))
	require.NoError(t, err)
	assert.True(t, occHasValue(occ, "payment-service-prod"), "default namespace suffix -prod must still be detected")
}

// TestNewWithPatterns_ExtraNamespaceSuffixes_NoLeadingDash verifies the
// loader convention: PatternConfig.ExtraNamespaceSuffixes are stored as
// dashed forms (e.g. "-perf"). For ergonomics we also accept the bare
// form "perf" — both must be normalised to a single regexp alternation.
//
// This is implicitly covered by the dashed form above; the bare-form
// behaviour stays a planner concern (loader normalises).
func TestNewWithPatterns_ExtraNamespaceSuffixes_BareForm(t *testing.T) {
	eng := newTestEngineWithPatterns(t, engine.PatternSet{
		ExtraNamespaceSuffixes: []string{"perf"}, // bare form, no leading -
	})
	occ, err := eng.Detect([]byte("ns payment-svc-perf running"))
	require.NoError(t, err)
	assert.True(t, occHasValue(occ, "payment-svc-perf"),
		"bare-form namespace suffix `perf` must be normalised and detected")
}

// -----------------------------------------------------------------------------
// PatternSet.AllowlistAdditions (D-05)
// -----------------------------------------------------------------------------

// TestNewWithPatterns_AllowlistAdditions verifies operator-supplied
// allowlist entries suppress anonymization in BOTH exact and path-prefix
// form, and that the default allowlist remains active.
func TestNewWithPatterns_AllowlistAdditions(t *testing.T) {
	eng := newTestEngineWithPatterns(t, engine.PatternSet{
		// Add an internal-TLD FQDN so the detector would otherwise hit it.
		AllowlistAdditions: []string{"ci.mycompany.internal"},
	})

	// Exact-match allowlist hit: ci.mycompany.internal must pass through unchanged.
	in := []byte("artifact at ci.mycompany.internal")
	out, err := eng.Anonymize(in)
	require.NoError(t, err)
	assert.Equal(t, string(in), string(out),
		"exact-match allowlist entry must suppress anonymization")

	// Path-prefix form: ci.mycompany.internal/foo also passes through.
	in = []byte("artifact at ci.mycompany.internal/foo/bar baz")
	out, err = eng.Anonymize(in)
	require.NoError(t, err)
	assert.Contains(t, string(out), "ci.mycompany.internal/foo/bar",
		"path-prefix allowlist form must suppress anonymization")

	// Default allowlist is still active alongside the additions.
	out, err = eng.Anonymize([]byte(`import "github.com/stretchr/testify"`))
	require.NoError(t, err)
	assert.Contains(t, string(out), "github.com/stretchr/testify",
		"default allowlist must remain active when AllowlistAdditions is non-empty")
}

// -----------------------------------------------------------------------------
// Round-trip property under populated PatternSet (ENG-03)
// -----------------------------------------------------------------------------

// TestNewWithPatterns_RoundTrip verifies that the deanonymize(anonymize(X)) == X
// invariant holds when the engine is constructed with a non-empty PatternSet and
// the detected values are FROZEN — protecting ENG-03 across the D-05/D-06
// extension under the Phase-26 store-driven sweep. The detector candidates are
// discovered via Detect, frozen, then round-tripped through Anonymize/Deanonymize.
func TestNewWithPatterns_RoundTrip(t *testing.T) {
	set := engine.PatternSet{
		ExtraFQDNTLDs:          []string{".myco"},
		ExtraNamespaceSuffixes: []string{"-perf"},
		AllowlistAdditions:     []string{"ci.mycompany.internal"},
	}
	store := newTestStore(t)
	eng, err := engine.NewWithPatterns([]byte(testSecret), store, set)
	require.NoError(t, err)

	original := "FQDN=app.dc1.example.myco IP=10.42.3.15 NS=payment-svc-perf HOST=worker-node-03.dc2 CI=ci.mycompany.internal"

	// Freeze every detected candidate (this is the scan→freeze bridge).
	occ, err := eng.Detect([]byte(original))
	require.NoError(t, err)
	require.NotEmpty(t, occ, "populated PatternSet must detect at least one candidate")
	for _, o := range occ {
		require.NoError(t, store.Put(o.Value, "fake-"+o.Value, o.Category))
	}

	anon, err := eng.Anonymize([]byte(original))
	require.NoError(t, err)
	require.NotEqual(t, original, string(anon),
		"a populated frozen table must produce a different output")

	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, original, string(restored),
		"round-trip (ENG-03) must hold under a populated frozen table")

	// The allowlisted entry is never detected, hence never frozen, hence survives
	// Anonymize unchanged.
	assert.Contains(t, string(anon), "ci.mycompany.internal",
		"AllowlistAdditions entry is not detected → not frozen → survives Anonymize unchanged")
}
