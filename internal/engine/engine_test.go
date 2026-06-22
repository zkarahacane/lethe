// Package engine_test provides black-box tests for the engine package.
// Per CLAUDE.md: black-box tests use the _test package suffix.
package engine_test

import (
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// testSecret is the fixed non-zero secret used across the test suite.
// Defined as a string constant per RESEARCH.md Pitfall 6 (never use empty or
// zero secrets in tests — gofakeit.New(0) switches to crypto/rand).
const testSecret = "test-secret-for-determinism"

// helperTB captures the intersection of *testing.T and *rapid.T that the
// test helpers below consume. rapid.T does NOT implement testing.TB (it
// lacks Helper, TempDir, Attr, Setenv, etc.), so this narrower interface is
// the portable way to share a single helper between standard tests and
// rapid.Check closures.
//
// require.NoError accepts require.TestingT (Errorf + FailNow). Any value
// satisfying helperTB therefore satisfies the require contract.
type helperTB interface {
	Cleanup(func())
	Errorf(format string, args ...any)
	FailNow()
	Fatalf(format string, args ...any)
}

// tempDir creates a fresh temporary directory and registers its removal via
// tb.Cleanup. *testing.T.TempDir does this natively; rapid.T does not expose
// TempDir, so this shim is the portable equivalent across both types.
func tempDir(tb helperTB) string {
	dir, err := os.MkdirTemp("", "lethe-engine-test-*")
	if err != nil {
		tb.Fatalf("create temp dir: %v", err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// newTestStore opens a temporary bbolt store for use in tests.
// The store is closed via tb.Cleanup when the test (or rapid iteration) completes.
//
// Accepts helperTB rather than *testing.T so rapid.T can drive per-iteration
// engine creation inside rapid.Check closures.
func newTestStore(tb helperTB) *mapping.BoltStore {
	store, err := mapping.Open(tempDir(tb) + "/engine-test.db")
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })
	return store
}

// newTestEngine creates an engine backed by a fresh temporary bbolt store.
// One temp file is used per Engine — callers needing two independent engines
// (e.g. TestDeterminism) must call newTestEngine twice.
//
// Accepts helperTB so the helper can be reused inside rapid.Check closures.
func newTestEngine(tb helperTB) *engine.Engine {
	store := newTestStore(tb)
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(tb, err)
	return eng
}

// -----------------------------------------------------------------------------
// Engine constructor (D-08) — pre-existing tests (kept verbatim).
// -----------------------------------------------------------------------------

// TestNewRejectsEmptySecret verifies that Engine.New() returns an error
// when the secret is empty — enforcing the D-08 requirement.
func TestNewRejectsEmptySecret(t *testing.T) {
	store := newTestStore(t)

	_, err := engine.New([]byte{}, store)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret must not be empty")
}

// TestNewRejectsNilSecret verifies that Engine.New() returns an error
// when the secret is nil.
func TestNewRejectsNilSecret(t *testing.T) {
	store := newTestStore(t)

	_, err := engine.New(nil, store)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret must not be empty")
}

// TestNewSucceedsWithSecret verifies that Engine.New() succeeds
// when a non-empty secret is provided.
func TestNewSucceedsWithSecret(t *testing.T) {
	store := newTestStore(t)

	eng, err := engine.New([]byte("test-secret"), store)
	require.NoError(t, err)
	assert.NotNil(t, eng)
}

// TestNewEngineRejectsEmptySecret is the integration-test alias requested by
// Plan 01-04 acceptance criteria. It exercises both nil and empty-slice
// secrets in a single test for explicit coverage of the D-08 contract.
func TestNewEngineRejectsEmptySecret(t *testing.T) {
	store := newTestStore(t)

	for _, sec := range [][]byte{nil, {}} {
		_, err := engine.New(sec, store)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "secret must not be empty")
	}
}

// TestCategoryConstants verifies that the engine-exported category constants
// match the expected string values.
func TestCategoryConstants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// Use rapid to select one of the categories — this ensures rapid is exercised
		// and the import is not dead.
		cats := []engine.Category{
			engine.CategoryFQDN,
			engine.CategoryIPv4,
			engine.CategoryNamespace,
			engine.CategoryHostname,
		}
		idx := rapid.IntRange(0, len(cats)-1).Draw(t, "idx")
		cat := cats[idx]
		assert.NotEmpty(t, string(cat))
	})
}

// -----------------------------------------------------------------------------
// Core Anonymization (ENG-01) — per-category integration tests.
// -----------------------------------------------------------------------------

// TestAnonymize_FQDN verifies that an internal-TLD FQDN is replaced and the
// fake retains the .internal TLD (D-02 — internal suffix preserved).
//
// Phase 26 ("the vanne"): Anonymize is a pure store-driven forward sweep, so a
// FQDN is only substituted once it is FROZEN in the table. The FQDN *detection*
// contract (the regex) lives in Detect (covered by detect_test.go); here we
// freeze the FQDN and assert the table is applied at every occurrence, with the
// surrounding bytes preserved.
func TestAnonymize_FQDN(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"app.prod.company.internal": "atlas.north.horizon.internal",
	})
	input := "connecting to app.prod.company.internal on port 443"

	out, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	output := string(out)
	assert.NotContains(t, output, "app.prod.company.internal", "frozen FQDN must be replaced")
	assert.Contains(t, output, "atlas.north.horizon.internal", "the frozen fake is spliced in")
	assert.Contains(t, output, "connecting to ", "non-matched prefix preserved")
	assert.Contains(t, output, " on port 443", "non-matched suffix preserved")
}

// -----------------------------------------------------------------------------
// NF-1: FQDN detector must not flag Go selector expressions.
//
// A dotted Go selector chain ending in an internal-TLD word (e.g.
// `m.XMLName.Local`) matches the FQDN regexp but is source code, not an
// infrastructure identifier. The guard rejects any FQDN candidate with an
// uppercase ASCII label, since real infra FQDNs are lowercase by DNS convention.
//
// Phase 26: this guard is a *detection-time* concern (it shapes what inspect
// surfaces as a suggestion). With the clone now a pure table-applier, NF-1 is
// asserted through Detect, not Anonymize. (Detect retains the full regex +
// filter chain verbatim; see detect.go.)
// -----------------------------------------------------------------------------

// TestDetect_NF1_GoSelectorNotFlagged is the eureka reproduction from
// prometheus: the field-access selector chain must NOT surface as an FQDN
// Occurrence.
func TestDetect_NF1_GoSelectorNotFlagged(t *testing.T) {
	eng := newTestEngine(t)
	input := "ln := strutil.SanitizeLabelName(m.XMLName.Local)"

	occ, err := eng.Detect([]byte(input))
	require.NoError(t, err)
	for _, o := range occ {
		assert.NotContains(t, o.Value, "XMLName.Local",
			"Go selector chain must not be flagged as an FQDN (NF-1)")
	}
}

// TestDetect_NF1_RealFQDNStillFlagged guards against regression: a real,
// all-lowercase internal-TLD FQDN must still be detected.
func TestDetect_NF1_RealFQDNStillFlagged(t *testing.T) {
	eng := newTestEngine(t)
	input := "endpoint app.prod.company.internal here"

	occ, err := eng.Detect([]byte(input))
	require.NoError(t, err)
	assert.True(t, occContainsValue(occ, "app.prod.company.internal"),
		"all-lowercase internal FQDN must still be detected")
}

// TestDetect_NF1_ClusterLocalStillFlagged verifies a real all-lowercase
// 2-leading-label FQDN (cluster.local) is still detected.
func TestDetect_NF1_ClusterLocalStillFlagged(t *testing.T) {
	eng := newTestEngine(t)
	input := "svc.cluster.local resolves internally"

	occ, err := eng.Detect([]byte(input))
	require.NoError(t, err)
	assert.True(t, occContainsValue(occ, "svc.cluster.local"),
		"all-lowercase cluster.local FQDN must still be detected")
}

// TestDetect_NF1_UppercaseLabelGuard contrasts a mixed-case candidate (NOT
// flagged — uppercase label) with its all-lowercase twin (flagged).
func TestDetect_NF1_UppercaseLabelGuard(t *testing.T) {
	t.Run("mixed_case_not_flagged", func(t *testing.T) {
		eng := newTestEngine(t)
		occ, err := eng.Detect([]byte("value Foo.Bar.local end"))
		require.NoError(t, err)
		assert.False(t, occContainsValue(occ, "Foo.Bar.local"),
			"mixed-case Foo.Bar.local must not be flagged (uppercase label guard)")
	})

	t.Run("lowercase_twin_flagged", func(t *testing.T) {
		eng := newTestEngine(t)
		occ, err := eng.Detect([]byte("value foo.bar.local end"))
		require.NoError(t, err)
		assert.True(t, occContainsValue(occ, "foo.bar.local"),
			"all-lowercase foo.bar.local must still be flagged")
	})
}

// TestAnonymize_IPv4 verifies that a FROZEN private IPv4 is substituted by the
// store-driven sweep. The /8-prefix-preserving GEN-02 generator is exercised by
// generator_test.go and FakeIPv4 (detect_test.go); here we only prove the table
// is applied and the surrounding bytes survive.
func TestAnonymize_IPv4(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"10.42.3.15": "10.91.7.22",
	})
	input := "server at 10.42.3.15 is down"

	out, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	output := string(out)
	assert.NotContains(t, output, "10.42.3.15", "frozen IPv4 must be replaced")
	assert.Contains(t, output, "10.91.7.22", "the frozen fake IP is spliced in")
	assert.Contains(t, output, "server at ", "non-matched prefix preserved")
	assert.Contains(t, output, " is down", "non-matched suffix preserved")
}

// TestAnonymize_Namespace verifies that a FROZEN K8s namespace is substituted.
func TestAnonymize_Namespace(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"payment-service-prod": "river-cascade-prod",
	})
	input := "deploy payment-service-prod namespace"

	out, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	output := string(out)
	assert.NotContains(t, output, "payment-service-prod", "frozen namespace must be replaced")
	assert.Contains(t, output, "river-cascade-prod", "the frozen fake namespace is spliced in")
	assert.Contains(t, output, "deploy ", "non-matched prefix preserved")
	assert.Contains(t, output, " namespace", "non-matched suffix preserved")
}

// TestAnonymize_Hostname verifies that a FROZEN worker-NN.zoneN hostname is
// substituted.
func TestAnonymize_Hostname(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"worker-node-03.dc2": "maple-leaf-07.zone4",
	})
	input := "ssh worker-node-03.dc2"

	out, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	output := string(out)
	assert.NotContains(t, output, "worker-node-03.dc2", "frozen hostname must be replaced")
	assert.Contains(t, output, "maple-leaf-07.zone4", "the frozen fake hostname is spliced in")
	assert.Contains(t, output, "ssh ", "non-matched prefix preserved")
}

// TestAnonymize_MixedContent verifies that all 4 frozen pattern types are
// replaced when present in the same input — the longest-match-first sweep must
// not drop any non-overlapping frozen entry.
func TestAnonymize_MixedContent(t *testing.T) {
	rows := map[string]string{
		"app.prod.company.internal": "atlas.north.horizon.internal",
		"10.42.3.15":                "10.91.7.22",
		"payment-service-prod":      "river-cascade-prod",
		"worker-node-03.dc2":        "maple-leaf-07.zone4",
	}
	eng, _ := newFrozenEngine(t, rows)
	input := "FQDN=app.prod.company.internal IP=10.42.3.15 NS=payment-service-prod HOST=worker-node-03.dc2"

	out, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	output := string(out)

	for original := range rows {
		assert.NotContains(t, output, original, "frozen original %q must be replaced", original)
	}

	assert.Contains(t, output, "FQDN=", "key labels preserved")
	assert.Contains(t, output, "IP=", "key labels preserved")
	assert.Contains(t, output, "NS=", "key labels preserved")
	assert.Contains(t, output, "HOST=", "key labels preserved")
}

// occContainsValue reports whether any Occurrence in occ has the given Value.
func occContainsValue(occ []engine.Occurrence, value string) bool {
	for _, o := range occ {
		if o.Value == value {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// Core Deanonymization (ENG-02).
// -----------------------------------------------------------------------------

// TestDeanonymize_RestoresOriginal verifies the byte-for-byte round trip across
// the full pipeline on a known input. Phase 26: Anonymize applies the frozen
// table, so we seed the four originals and prove Deanonymize∘Anonymize == X.
func TestDeanonymize_RestoresOriginal(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"app.prod.company.internal": "atlas.north.horizon.internal",
		"10.42.3.15":                "10.91.7.22",
		"payment-service-prod":      "river-cascade-prod",
		"worker-node-03.dc2":        "maple-leaf-07.zone4",
	})
	original := "FQDN=app.prod.company.internal IP=10.42.3.15 NS=payment-service-prod HOST=worker-node-03.dc2 (some trailing prose)"

	anon, err := eng.Anonymize([]byte(original))
	require.NoError(t, err)
	require.NotEqual(t, original, string(anon), "anonymize must produce a different output for an input that contains frozen entries")

	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, original, string(restored), "deanonymize must restore the original byte-for-byte")
}

// TestDeanonymize_EmptyStore verifies that Deanonymize on an empty store is a
// no-op — input is returned unchanged.
func TestDeanonymize_EmptyStore(t *testing.T) {
	eng := newTestEngine(t)
	input := "no patterns here, store is empty"

	out, err := eng.Deanonymize([]byte(input))
	require.NoError(t, err)
	assert.Equal(t, input, string(out))
}

// -----------------------------------------------------------------------------
// Round-Trip Property (ENG-03).
// -----------------------------------------------------------------------------

// TestRoundTrip is the property-based correctness backbone of the engine.
// For any string input, the engine MUST satisfy deanonymize(anonymize(X)) == X.
//
// Each rapid iteration uses a fresh engine (and fresh bbolt file) to ensure
// the property is tested on a clean store — accumulated fakes from a prior
// iteration could otherwise pollute the reverse pass with phantom matches.
func TestRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		input := rapid.String().Draw(t, "input")

		// Per-iteration engine on a fresh store: rapid.T implements testing.TB
		// (Helper/TempDir/Cleanup/Errorf/FailNow), so newTestEngine drives the
		// lifecycle correctly per iteration. Accumulating fakes across
		// iterations would risk phantom matches in the reverse pass.
		eng := newTestEngine(t)

		anonymized, err := eng.Anonymize([]byte(input))
		require.NoError(t, err)

		restored, err := eng.Deanonymize(anonymized)
		require.NoError(t, err)

		require.Equal(t, input, string(restored), "deanonymize(anonymize(X)) must equal X")
	})
}

// TestRoundTrip_WithInfraPatterns is a directed round-trip test that embeds
// each of the 4 detected pattern types inside randomly-generated surrounding
// prose. It exercises the splice/restore logic on real matches rather than
// relying on rapid happening to randomly produce matching substrings.
func TestRoundTrip_WithInfraPatterns(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// Generate harmless surrounding text — letters, digits, spaces only —
		// to avoid accidentally producing additional infrastructure patterns
		// from rapid.String() that would complicate failure diagnostics.
		filler := rapid.StringMatching(`[a-zA-Z0-9 ]{0,50}`).Draw(t, "filler")

		samples := []string{
			"app.prod.company.internal",
			"10.42.3.15",
			"payment-service-prod",
			"worker-node-03.dc2",
		}
		// Randomly pick which sample to embed.
		sampleIdx := rapid.IntRange(0, len(samples)-1).Draw(t, "sampleIdx")
		input := filler + " " + samples[sampleIdx] + " " + filler

		eng := newTestEngine(t)

		anonymized, err := eng.Anonymize([]byte(input))
		require.NoError(t, err)

		restored, err := eng.Deanonymize(anonymized)
		require.NoError(t, err)

		require.Equal(t, input, string(restored))
	})
}

// -----------------------------------------------------------------------------
// Binary Gate (ENG-05).
// -----------------------------------------------------------------------------

// TestBinaryGate_Anonymize verifies that content containing a NUL byte is
// returned unchanged by Anonymize — no regexp work is performed (ENG-05).
func TestBinaryGate_Anonymize(t *testing.T) {
	eng := newTestEngine(t)
	input := []byte("hello\x00world 10.42.3.15 app.prod.company.internal")

	out, err := eng.Anonymize(input)
	require.NoError(t, err)
	assert.Equal(t, input, out, "binary content must pass through Anonymize unchanged")
}

// TestBinaryGate_Deanonymize verifies that content containing a NUL byte is
// returned unchanged by Deanonymize.
func TestBinaryGate_Deanonymize(t *testing.T) {
	eng := newTestEngine(t)
	// Seed the store with a known mapping so Deanonymize has something it
	// would otherwise replace.
	_, err := eng.Anonymize([]byte("10.42.3.15"))
	require.NoError(t, err)

	input := []byte("hello\x00world 10.42.3.15")
	out, err := eng.Deanonymize(input)
	require.NoError(t, err)
	assert.Equal(t, input, out, "binary content must pass through Deanonymize unchanged")
}

// TestBinaryGate_NoNUL verifies the negative case: regular text without a NUL
// byte IS processed by Anonymize (a FROZEN value in the input must be replaced).
// Phase 26: substitution is store-driven, so the value is frozen first.
func TestBinaryGate_NoNUL(t *testing.T) {
	eng, _ := newFrozenEngine(t, map[string]string{
		"10.42.3.15": "10.91.7.22",
	})
	input := []byte("regular text 10.42.3.15")

	out, err := eng.Anonymize(input)
	require.NoError(t, err)
	assert.NotEqual(t, input, out, "non-binary content containing a frozen value must be anonymized")
	assert.NotContains(t, string(out), "10.42.3.15")
}

// -----------------------------------------------------------------------------
// Input size guard (T-01-12).
// -----------------------------------------------------------------------------

// TestAnonymize_PassesThroughOversizedInput verifies that Anonymize returns
// oversized input UNCHANGED with no error (D-01: the size guard is a memory
// bound that skips detection allocation, not a fatal rejection). The dedicated
// F1 contract tests live in oversize_test.go; this case guards the legacy
// call-site that previously asserted the now-overturned "exceeds limit" error.
func TestAnonymize_PassesThroughOversizedInput(t *testing.T) {
	eng := newTestEngine(t)
	eng.MaxInputSize = 16 // tiny limit so we don't allocate megabytes in CI

	input := []byte("this payload is definitely larger than sixteen bytes")
	out, err := eng.Anonymize(input)
	require.NoError(t, err, "oversized input must pass through, not error (D-01)")
	assert.Equal(t, input, out, "oversized input must be returned byte-identical")
}

// TestAnonymize_DefaultLimitAllowsTypicalInputs verifies the default 50 MiB
// limit is not hit by any reasonably-sized input — guards against an accidental
// regression that would set the default too low.
func TestAnonymize_DefaultLimitAllowsTypicalInputs(t *testing.T) {
	eng := newTestEngine(t)
	assert.Equal(t, engine.DefaultMaxInputSize, eng.MaxInputSize,
		"New() must initialise MaxInputSize to DefaultMaxInputSize")

	// 1 MiB of harmless ASCII is well below the 50 MiB default.
	input := make([]byte, 1024*1024)
	for i := range input {
		input[i] = 'a'
	}
	_, err := eng.Anonymize(input)
	require.NoError(t, err, "1 MiB input must be accepted under the default limit")
}

// TestAnonymize_NegativeLimitDisablesCheck verifies the documented escape hatch
// where setting MaxInputSize < 0 disables the guard for tests that legitimately
// need to feed huge inputs through.
func TestAnonymize_NegativeLimitDisablesCheck(t *testing.T) {
	eng := newTestEngine(t)
	eng.MaxInputSize = -1

	// Bigger than DefaultMaxInputSize would be wasteful in CI; a 2 MiB payload
	// is plenty to demonstrate the check is bypassed without burning RAM.
	input := make([]byte, 2*1024*1024)
	for i := range input {
		input[i] = 'b'
	}
	_, err := eng.Anonymize(input)
	require.NoError(t, err, "negative MaxInputSize must disable the size check")
}

// -----------------------------------------------------------------------------
// Determinism (MAP-02 / cross-engine).
// -----------------------------------------------------------------------------

// TestDeterminism verifies that two independent engines sharing the same
// secret produce byte-identical anonymized output for the same input. This
// is the cross-session determinism guarantee (MAP-02): the mapping is a pure
// function of (secret, original_value) and not of database history.
func TestDeterminism(t *testing.T) {
	store1, err := mapping.Open(t.TempDir() + "/d1.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store1.Close() })

	store2, err := mapping.Open(t.TempDir() + "/d2.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store2.Close() })

	eng1, err := engine.New([]byte(testSecret), store1)
	require.NoError(t, err)
	eng2, err := engine.New([]byte(testSecret), store2)
	require.NoError(t, err)

	input := []byte("connect app.prod.company.internal IP=10.42.3.15 ns=payment-service-prod host=worker-node-03.dc2")

	out1, err := eng1.Anonymize(input)
	require.NoError(t, err)
	out2, err := eng2.Anonymize(input)
	require.NoError(t, err)

	assert.Equal(t, string(out1), string(out2), "two engines sharing the same secret must produce identical anonymized output")
}

// TestDeterminismDifferentSecret verifies the contrapositive: different secrets
// MUST derive different fakes — otherwise the HMAC seed derivation is broken.
//
// Phase 26: Anonymize no longer mints, so the secret no longer influences clone
// output (the clone applies the frozen table verbatim). The secret's role moved
// to *generation* (freeze time), which the engine exposes via SeedForRoot. This
// test asserts the contrapositive at its new home: two engines with different
// secrets derive different seeds for the same root.
func TestDeterminismDifferentSecret(t *testing.T) {
	store1, err := mapping.Open(t.TempDir() + "/ds1.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store1.Close() })

	store2, err := mapping.Open(t.TempDir() + "/ds2.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store2.Close() })

	eng1, err := engine.New([]byte("secret-A-for-determinism"), store1)
	require.NoError(t, err)
	eng2, err := engine.New([]byte("secret-B-for-determinism"), store2)
	require.NoError(t, err)

	const root = "app.prod.company.internal"
	assert.NotEqual(t, eng1.SeedForRoot(root), eng2.SeedForRoot(root),
		"different secrets must derive different generation seeds for the same root")
}

// -----------------------------------------------------------------------------
// Concurrency (T-01-13).
// -----------------------------------------------------------------------------

// TestConcurrency100Goroutines spawns 100 goroutines that all call Anonymize
// on the same input concurrently. The test must run cleanly under -race and
// every goroutine must produce the same output — the engine holds no mutable
// state beyond the store, and bbolt is single-writer.
//
// Run with: go test -race -run TestConcurrency100Goroutines ./internal/engine/
func TestConcurrency100Goroutines(t *testing.T) {
	eng := newTestEngine(t)
	input := []byte("FQDN=app.prod.company.internal IP=10.42.3.15 NS=payment-service-prod HOST=worker-node-03.dc2")

	// First, anonymize once to seed the store. This avoids the cold-start race
	// in which 100 goroutines all race to be the first writer for the same
	// original — bbolt would serialize them but the mapping invariant is
	// already proved by other tests; here we focus on the happy path of
	// concurrent reads + Get-cache-hit returns.
	expected, err := eng.Anonymize(input)
	require.NoError(t, err)

	const N = 100
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		outputs = make([][]byte, 0, N)
	)
	wg.Add(N)
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			out, err := eng.Anonymize(input)
			if err != nil {
				t.Errorf("goroutine got error: %v", err)
				return
			}
			mu.Lock()
			outputs = append(outputs, out)
			mu.Unlock()
		}()
	}
	wg.Wait()

	require.Len(t, outputs, N)
	for i, out := range outputs {
		assert.Equal(t, string(expected), string(out), "goroutine %d produced divergent output", i)
	}
}

// -----------------------------------------------------------------------------
// False-positive surface (Pitfall 1).
// -----------------------------------------------------------------------------

// TestZeroFalsePositivesOnGoImports ensures Go import paths are never
// anonymized — the primary usability risk identified in RESEARCH.md Pitfall 1.
// All public TLDs in import paths (.com, .io, .org) are outside the internal
// TLD whitelist (internal, local, corp, lan, priv), and the allowlist catches
// the well-known Go ecosystem domains for an extra layer of defence.
func TestZeroFalsePositivesOnGoImports(t *testing.T) {
	eng := newTestEngine(t)
	imports := `import (
	"k8s.io/client-go/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"go.etcd.io/bbolt"
	"pkg.go.dev/something"
	"gopkg.in/yaml.v3"
)`

	out, err := eng.Anonymize([]byte(imports))
	require.NoError(t, err)
	assert.Equal(t, imports, string(out), "Go import paths must never be anonymized")
}

// TestAnonymize_ImportPathSegmentNotMasked is the black-box proof of the
// kubernetes/kubernetes SC-1 fix: a namespace/FQDN/hostname-shaped segment
// inside a Go import-path / package / module context must survive Anonymize
// BYTE-FOR-BYTE, so the anonymized clone still compiles. Without the
// filterImportPathContext guard, the namespace detector would mask `csi-test`,
// `csi-test-proxy`, etc. inside the import string while leaving the on-disk
// directory name unchanged, desyncing the import from its directory.
func TestAnonymize_ImportPathSegmentNotMasked(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "csi-test inside import literal",
			input: `import "k8s.io/kubernetes/test/e2e/storage/drivers/csi-test/mock/service"`,
		},
		{
			name:  "csi-test-proxy trailing segment",
			input: `import "k8s.io/kubernetes/test/images/agnhost/csi-test-proxy"`,
		},
		{
			name: "import block with env-suffix segment",
			input: `import (
	"k8s.io/kubernetes/x/bunch-coldness-test/mock"
)`,
		},
		{
			name:  "package clause",
			input: "package billing-test\n",
		},
		{
			name:  "go.mod module line",
			input: "module github.com/acme/billing-prod\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newTestEngine(t)
			out, err := eng.Anonymize([]byte(tc.input))
			require.NoError(t, err)
			assert.Equalf(t, tc.input, string(out),
				"import-path/package/module context must survive Anonymize byte-for-byte (would otherwise break the build)")
		})
	}
}

// TestDetect_NamespaceInImportPathButStandaloneElsewhere proves the import-path
// guard is surgical at DETECTION time: the SAME token is NOT flagged inside an
// import path but IS flagged when it appears standalone as a config value in the
// same blob. (Phase 26: the clone is a pure table-applier and no longer carries
// this guard — it lives at scan/freeze time, where it keeps import-path segments
// out of the suggestion set so the operator does not freeze a build-breaking
// token. The Detect surface retains the filterImportPathContext guard verbatim.)
func TestDetect_NamespaceInImportPathButStandaloneElsewhere(t *testing.T) {
	eng := newTestEngine(t)
	input := `import "k8s.io/kubernetes/x/payment-service-prod/mock"
namespace: payment-service-prod`

	occ, err := eng.Detect([]byte(input))
	require.NoError(t, err)

	// Exactly one occurrence of payment-service-prod is flagged: the standalone
	// YAML value. The import-path occurrence is suppressed by the guard.
	var flagged int
	for _, o := range occ {
		if o.Value == "payment-service-prod" {
			flagged++
			// The flagged span must be the standalone value, NOT inside the
			// import literal (which ends before the newline at the first line).
			assert.Greater(t, o.Start, len(`import "k8s.io/kubernetes/x/payment-service-prod/mock"`),
				"the flagged occurrence must be the standalone value, not the import-path segment")
		}
	}
	assert.Equal(t, 1, flagged,
		"only the standalone namespace value is flagged; the import-path segment is suppressed")
}

// TestRoundTrip_ImportPathBlob confirms the round-trip property holds for a
// realistic Go-source blob containing import-path segments that the structural
// detectors would otherwise flag.
func TestRoundTrip_ImportPathBlob(t *testing.T) {
	eng := newTestEngine(t)
	input := `package main

import (
	"k8s.io/kubernetes/test/e2e/storage/drivers/csi-test/mock/service"
	"k8s.io/kubernetes/test/images/agnhost/csi-test-proxy"
)

// deploy target namespace: payment-service-prod
const endpoint = "app.prod.company.internal"
`
	anon, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	restored, err := eng.Deanonymize(anon)
	require.NoError(t, err)
	assert.Equal(t, input, string(restored), "deanonymize(anonymize(X)) must equal X for an import-path blob")
}

// TestZeroFalsePositivesOnPublicIP verifies that public IPs (e.g. 8.8.8.8)
// are not touched — Lethe only anonymizes RFC 1918 private addresses (D-03).
func TestZeroFalsePositivesOnPublicIP(t *testing.T) {
	eng := newTestEngine(t)
	input := "dns 8.8.8.8 cloudflare 1.1.1.1 quad9 9.9.9.9"

	out, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	assert.Equal(t, input, string(out), "public IPs must not be anonymized")
}

// TestZeroFalsePositivesOnSemver verifies that semantic version strings
// (e.g. "v1.29.3") are not matched by the IPv4 detector — semver has only 3
// numeric components, while a valid IPv4 needs exactly 4.
func TestZeroFalsePositivesOnSemver(t *testing.T) {
	eng := newTestEngine(t)
	input := "go 1.25.3 kubernetes v1.29.3 helm 3.14.2"

	out, err := eng.Anonymize([]byte(input))
	require.NoError(t, err)
	assert.Equal(t, input, string(out), "semver strings must not match the IPv4 detector")
}

// -----------------------------------------------------------------------------
// Idempotence / consistency under repeated calls.
// -----------------------------------------------------------------------------

// TestAnonymizeIsConsistentAcrossCalls verifies that calling Anonymize twice
// on the same input with the same engine produces the same output — the
// store.Get cache hit path must return the same fake.
func TestAnonymizeIsConsistentAcrossCalls(t *testing.T) {
	eng := newTestEngine(t)
	input := []byte("server at 10.42.3.15 talks to app.prod.company.internal")

	out1, err := eng.Anonymize(input)
	require.NoError(t, err)
	out2, err := eng.Anonymize(input)
	require.NoError(t, err)
	assert.Equal(t, string(out1), string(out2), "Anonymize must be deterministic across calls on the same engine")
}

// TestDeanonymizeDoesNotTouchUnknownFakes verifies that strings that look
// plausible but have never been produced by this engine are not touched.
// The store is the sole source of truth — Deanonymize must NOT do regexp
// matching.
func TestDeanonymizeDoesNotTouchUnknownFakes(t *testing.T) {
	eng := newTestEngine(t)
	// A plausible-looking but never-anonymized FQDN. The store is empty.
	input := []byte("foo.bar.internal is just text 10.1.2.3 nothing-staging")

	out, err := eng.Deanonymize(input)
	require.NoError(t, err)
	assert.Equal(t, string(input), string(out), "unknown fakes must not be replaced")
}
