// Package engine_test provides black-box tests for the engine.Detect accessor,
// engine.SeedForRoot method, and engine.SanitizeLabel re-export.
package engine_test

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// -----------------------------------------------------------------------------
// Task 1: engine.Detect — parity vs Anonymize + binary gate
// -----------------------------------------------------------------------------

// TestDetect_DecoupledFromAnonymize proves the Phase 26 decoupling ("the
// vanne"): Detect surfaces candidates (read-only, mints nothing) but Anonymize
// no longer masks them automatically — a candidate is masked ONLY once it is
// FROZEN into the store. This replaces the old TestDetect_Parity, which pinned
// the now-removed coupling "everything Detect finds, Anonymize masks".
func TestDetect_DecoupledFromAnonymize(t *testing.T) {
	store := newTestStore(t)
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)

	// Input with one FQDN, one IPv4, one K8s namespace, and one hostname.
	input := []byte(
		"# config\n" +
			"endpoint: app.prod.company.internal\n" +
			"ip: 10.42.3.15\n" +
			"namespace: payment-service-prod\n" +
			"host: worker-node-03.dc2\n",
	)

	// Detect surfaces candidates without touching the store.
	occurrences, err := eng.Detect(input)
	require.NoError(t, err)
	require.NotEmpty(t, occurrences, "expected at least one occurrence")

	entries, err := store.List()
	require.NoError(t, err)
	assert.Empty(t, entries, "Detect must mint no mappings — store must remain empty")

	// Anonymize over the EMPTY store leaves every detected value in clear (the
	// locked accepted consequence: nothing is anonymized until frozen).
	anonymized, err := eng.Anonymize(input)
	require.NoError(t, err)
	assert.Equal(t, input, anonymized,
		"with an empty table, Anonymize must leave all detected candidates in clear (no auto-mask)")

	// Freeze every detected candidate with a fake that does NOT contain the
	// original as a substring (so the NotContains assertion is meaningful), then
	// Anonymize masks them all — proving the freeze→clone bridge is what makes
	// detection take effect.
	for i, occ := range occurrences {
		require.NoError(t, store.Put(occ.Value, fmt.Sprintf("REDACTED-%d", i), occ.Category))
	}
	masked, err := eng.Anonymize(input)
	require.NoError(t, err)
	maskedStr := string(masked)
	for _, occ := range occurrences {
		assert.NotContains(t, maskedStr, occ.Value,
			"once frozen, candidate %q must be masked by the forward sweep", occ.Value)
	}
}

// TestDetect_Binary verifies that Detect on binary content (a NUL byte)
// returns (nil, nil), mirroring Anonymize's ENG-05 gate.
func TestDetect_Binary(t *testing.T) {
	eng := newTestEngine(t)

	binary := []byte("some text\x00 with a NUL byte")
	occurrences, err := eng.Detect(binary)
	require.NoError(t, err)
	assert.Nil(t, occurrences, "Detect on binary content must return nil (ENG-05 gate)")
}

// TestDetect_AllowlistFiltered verifies that an allowlisted value (k8s.io)
// does not appear as an Occurrence — the same filter Anonymize applies.
func TestDetect_AllowlistFiltered(t *testing.T) {
	eng := newTestEngine(t)

	// k8s.io is in the default allowlist — must not be returned.
	input := []byte(`import "k8s.io/api/core/v1"` + "\n")
	occurrences, err := eng.Detect(input)
	require.NoError(t, err)

	for _, occ := range occurrences {
		assert.NotEqual(t, "k8s.io", occ.Value,
			"allowlisted value must not appear in Detect output")
	}
}

// TestDetect_ImportPathFiltered verifies that a Go import path FQDN that
// sits inside an import context does not yield an FQDN Occurrence — mirrors
// the filterImportPathContext guard Anonymize applies.
func TestDetect_ImportPathFiltered(t *testing.T) {
	eng := newTestEngine(t)

	// A Go import path using an .internal TLD would match the FQDN regexp
	// but the import-path-context filter should suppress it.
	input := []byte("import \"mymodule.internal/pkg/util\"\n")
	occurrences, err := eng.Detect(input)
	require.NoError(t, err)

	for _, occ := range occurrences {
		if occ.Category == engine.CategoryFQDN {
			assert.NotContains(t, occ.Value, "mymodule.internal",
				"import-path FQDN must be filtered out")
		}
	}
}

// TestDetect_NoMappingMinted confirms that calling Detect multiple times
// never populates the store, even when the same infra identifiers appear.
func TestDetect_NoMappingMinted(t *testing.T) {
	store := newTestStore(t)
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)

	input := []byte("endpoint: app.prod.company.internal\n")

	for i := 0; i < 3; i++ {
		_, err = eng.Detect(input)
		require.NoError(t, err)
	}

	entries, err := store.List()
	require.NoError(t, err)
	assert.Empty(t, entries, "repeated Detect calls must never mint mappings")
}

// TestDetect_OccurrenceFields verifies that returned Occurrences have
// non-empty Value, a known Category, and plausible byte spans.
func TestDetect_OccurrenceFields(t *testing.T) {
	eng := newTestEngine(t)

	input := []byte("host: app.prod.company.internal\n")
	occurrences, err := eng.Detect(input)
	require.NoError(t, err)
	require.NotEmpty(t, occurrences)

	for _, occ := range occurrences {
		assert.NotEmpty(t, occ.Value, "Occurrence.Value must not be empty")
		assert.NotEmpty(t, string(occ.Category), "Occurrence.Category must not be empty")
		assert.GreaterOrEqual(t, occ.Start, 0, "Occurrence.Start must be >= 0")
		assert.Greater(t, occ.End, occ.Start, "Occurrence.End must be > Start")
		// The Value must appear verbatim at [Start:End] in the input.
		assert.Equal(t, occ.Value, string(input[occ.Start:occ.End]),
			"Occurrence byte span must match the detected Value")
	}
}

// -----------------------------------------------------------------------------
// Task 2: (*Engine).SeedForRoot + SanitizeLabel
// -----------------------------------------------------------------------------

// TestSeedForRoot_Deterministic verifies that repeated calls to SeedForRoot
// with the same root return the same uint64.
func TestSeedForRoot_Deterministic(t *testing.T) {
	eng := newTestEngine(t)

	root := "payment"
	seed1 := eng.SeedForRoot(root)
	seed2 := eng.SeedForRoot(root)
	assert.Equal(t, seed1, seed2, "SeedForRoot must be deterministic for the same root")
}

// TestSeedForRoot_SecretParticipates verifies that two engines built with
// different secrets produce different seeds for the same root.
func TestSeedForRoot_SecretParticipates(t *testing.T) {
	store1 := newTestStore(t)
	eng1, err := engine.New([]byte("secret-alpha"), store1)
	require.NoError(t, err)

	store2 := newTestStore(t)
	eng2, err := engine.New([]byte("secret-beta"), store2)
	require.NoError(t, err)

	root := "payment"
	seed1 := eng1.SeedForRoot(root)
	seed2 := eng2.SeedForRoot(root)
	assert.NotEqual(t, seed1, seed2,
		"SeedForRoot must differ across engines with different secrets")
}

// TestSeedForRoot_NonZero verifies that SeedForRoot never returns 0 for
// reasonable inputs (gofakeit.New(0) would switch to crypto/rand — non-deterministic).
func TestSeedForRoot_NonZero(t *testing.T) {
	eng := newTestEngine(t)

	roots := []string{"payment", "acme", "internal", "cluster", "prod"}
	for _, root := range roots {
		seed := eng.SeedForRoot(root)
		assert.NotZero(t, seed, "SeedForRoot(%q) must not return 0", root)
	}
}

// TestSeedForRoot_DifferentRoots verifies that distinct root values produce
// distinct seeds (no trivial collision on common infrastructure tokens).
func TestSeedForRoot_DifferentRoots(t *testing.T) {
	eng := newTestEngine(t)

	roots := []string{"payment", "billing", "gateway", "api", "worker"}
	seeds := make(map[uint64]string, len(roots))
	for _, root := range roots {
		seed := eng.SeedForRoot(root)
		existing, collision := seeds[seed]
		assert.False(t, collision,
			"SeedForRoot(%q) collides with SeedForRoot(%q): both yield %d", root, existing, seed)
		seeds[seed] = root
	}
}

// TestSanitizeLabel_DNSSafe verifies that SanitizeLabel returns a lowercase
// DNS-safe label, matching the behaviour of the unexported sanitizeLabel.
func TestSanitizeLabel_DNSSafe(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"Prairie Dog", "prairie-dog"},
		{"FireAnt", "fireant"},
		{"hello world", "hello-world"},
		{"UPPER_CASE", "upper-case"},
		{"multi--hyphen", "multi-hyphen"},
		{"-leading", "leading"},
		{"trailing-", "trailing"},
		{"a.b.c", "abc"},
		{"hello", "hello"},
	}

	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			got := engine.SanitizeLabel(tc.input)
			assert.Equal(t, tc.want, got,
				"SanitizeLabel(%q) = %q, want %q", tc.input, got, tc.want)
		})
	}
}

// TestSanitizeLabel_NonEmpty verifies that SanitizeLabel always returns a
// non-empty string, even for degenerate inputs.
func TestSanitizeLabel_NonEmpty(t *testing.T) {
	degenerate := []string{"!!!", "---", "   ", ""}
	for _, s := range degenerate {
		t.Run(s, func(t *testing.T) {
			got := engine.SanitizeLabel(s)
			assert.NotEmpty(t, got, "SanitizeLabel(%q) must not return empty string", s)
		})
	}
}

// -----------------------------------------------------------------------------
// (*Engine).FakeIPv4 — GEN-02 structure-preserving private-IP accessor
// -----------------------------------------------------------------------------

// TestFakeIPv4_PreservesPrefixAndAnonymizes verifies that FakeIPv4 keeps the
// private /8 first octet, produces a valid 4-octet IPv4, and changes the value
// (no passthrough) — the inspect Namer relies on this for IPv4 anonymization.
func TestFakeIPv4_PreservesPrefixAndAnonymizes(t *testing.T) {
	eng := newTestEngine(t)

	cases := []struct {
		original   string
		wantPrefix string
	}{
		{"10.42.3.15", "10"},
		{"192.168.1.1", "192"},
		{"172.16.0.1", "172"},
		{"10.0.0.1", "10"},
	}
	for _, tc := range cases {
		t.Run(tc.original, func(t *testing.T) {
			fake := eng.FakeIPv4(tc.original, 0)

			// Valid IPv4: parses and is a 4-octet form.
			ip := net.ParseIP(fake)
			require.NotNil(t, ip, "FakeIPv4(%q) = %q must be a valid IP", tc.original, fake)
			require.NotNil(t, ip.To4(), "FakeIPv4(%q) = %q must be a 4-octet IPv4", tc.original, fake)
			require.Len(t, strings.Split(fake, "."), 4, "FakeIPv4 must preserve 4-octet count")

			// First octet preserved.
			assert.Equal(t, tc.wantPrefix, strings.Split(fake, ".")[0],
				"FakeIPv4(%q) must preserve the private /8 first octet", tc.original)

			// Anonymized: differs from original (no silent passthrough).
			assert.NotEqual(t, tc.original, fake,
				"FakeIPv4(%q) must differ from the original (no passthrough)", tc.original)
		})
	}
}

// TestFakeIPv4_Deterministic verifies that FakeIPv4 is a pure deterministic
// function of (secret, original, probe).
func TestFakeIPv4_Deterministic(t *testing.T) {
	eng := newTestEngine(t)
	for _, ip := range []string{"10.42.3.15", "192.168.7.7", "172.20.1.2"} {
		r1 := eng.FakeIPv4(ip, 0)
		r2 := eng.FakeIPv4(ip, 0)
		assert.Equal(t, r1, r2, "FakeIPv4(%q, 0) must be deterministic", ip)
	}
}

// TestFakeIPv4_ProbeShifts verifies that the probe offset changes the output,
// matching the collision-retry contract of FakeRoot.
func TestFakeIPv4_ProbeShifts(t *testing.T) {
	eng := newTestEngine(t)
	r0 := eng.FakeIPv4("10.42.3.15", 0)
	r1 := eng.FakeIPv4("10.42.3.15", 1)
	assert.NotEqual(t, r0, r1, "FakeIPv4 probe offset must shift the result")
}
