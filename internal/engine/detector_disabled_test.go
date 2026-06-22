package engine_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
)

// snippetMixed carries one of each toggleable category so the per-category gate
// can be asserted independently:
//
//	IPv4:      10.42.3.15            (RFC1918 private)
//	FQDN:      app.prod.company.internal
//	namespace: payment-service-prod
//	hostname:  worker-node-03.dc2
const snippetMixed = "ip 10.42.3.15 fqdn app.prod.company.internal ns payment-service-prod host worker-node-03.dc2"

// newSharedStore opens a single bbolt store the test fully owns. Unlike
// newTestEngine (one store per engine), this lets two engines be built over the
// SAME store so the bijection-after-disable test can prove that disabling a
// category does NOT delete the store rows the other engine minted.
func newSharedStore(t *testing.T) *mapping.BoltStore {
	t.Helper()
	store, err := mapping.Open(t.TempDir() + "/disabled-test.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestDisabledCategory_IPv4_DetectGate — D-05/SC#2: with IPv4 disabled, the gate
// suppresses IPv4 from the DETECTION surface (so it is never offered as a
// suggestion to freeze) while FQDN/namespace/hostname are still detected. Phase
// 26: the disabled-category gate is a detect-time concern (the clone is a pure
// table-applier and never detects), so this is asserted via Detect.
func TestDisabledCategory_IPv4_DetectGate(t *testing.T) {
	store := newSharedStore(t)
	eng, err := engine.NewWithPatterns([]byte("disabled-test-secret"), store, engine.PatternSet{
		DisabledCategories: []engine.Category{engine.CategoryIPv4},
	})
	require.NoError(t, err)

	occ, err := eng.Detect([]byte(snippetMixed))
	require.NoError(t, err)

	var sawIPv4, sawFQDN, sawNS, sawHost bool
	for _, o := range occ {
		switch o.Category {
		case engine.CategoryIPv4:
			sawIPv4 = true
		case engine.CategoryFQDN:
			sawFQDN = true
		case engine.CategoryNamespace:
			sawNS = true
		case engine.CategoryHostname:
			sawHost = true
		}
	}
	assert.False(t, sawIPv4, "disabled IPv4 must be suppressed from Detect (no suggestion)")
	assert.True(t, sawFQDN, "FQDN still detected")
	assert.True(t, sawNS, "namespace still detected")
	assert.True(t, sawHost, "hostname still detected")
}

// TestDisabledCategory_BijectionAfterDisable_NoDelete — SC#2 SECURITY-CRITICAL:
// the no-delete proof. A FROZEN IPv4 row (minted while the category was enabled,
// at freeze time) must still DEANONYMIZE after a second engine over the SAME
// store disables IPv4. The disable gate is detect-time only; the store keeps the
// row, so the store-driven Anonymize/Deanonymize passes are unaffected.
//
// Phase 26: the row is seeded directly (Anonymize no longer mints), modelling a
// prior freeze. The invariant proven is identical: disabling a category must
// never delete or bypass an already-frozen row.
func TestDisabledCategory_BijectionAfterDisable_NoDelete(t *testing.T) {
	store := newSharedStore(t)
	const secret = "bijection-after-disable-secret"
	const ip = "10.42.3.15"
	const fake = "10.91.7.22"

	// A prior freeze wrote the IPv4 row while the category was enabled.
	require.NoError(t, store.Put(ip, fake, engine.CategoryIPv4))

	// E2: same store, IPv4 DISABLED at detect time.
	e2, err := engine.NewWithPatterns([]byte(secret), store, engine.PatternSet{
		DisabledCategories: []engine.Category{engine.CategoryIPv4},
	})
	require.NoError(t, err)

	// The frozen row is still applied at clone time — disabling a category does
	// NOT remove an already-frozen mapping from the store-driven forward sweep.
	anon, err := e2.Anonymize([]byte(ip))
	require.NoError(t, err)
	assert.Equal(t, fake, string(anon),
		"an already-frozen IPv4 row is still applied after IPv4 is disabled (no-delete, SC#2)")

	// No-delete proof: the fake still deanonymizes — the store row survived.
	restored, err := e2.Deanonymize([]byte(fake))
	require.NoError(t, err)
	assert.Equal(t, ip, string(restored),
		"a prior IPv4 fake MUST still deanonymize after IPv4 is disabled (no-delete, SC#2)")
}

// TestDisabledCategory_DetectHonorsGate — the dry-run path (Detect) inherits the
// same gate: a disabled category yields no Occurrence for that category.
func TestDisabledCategory_DetectHonorsGate(t *testing.T) {
	store := newSharedStore(t)
	eng, err := engine.NewWithPatterns([]byte("detect-gate-secret"), store, engine.PatternSet{
		DisabledCategories: []engine.Category{engine.CategoryIPv4},
	})
	require.NoError(t, err)

	occ, err := eng.Detect([]byte(snippetMixed))
	require.NoError(t, err)

	var sawIPv4, sawFQDN bool
	for _, o := range occ {
		if o.Category == engine.CategoryIPv4 {
			sawIPv4 = true
		}
		if o.Category == engine.CategoryFQDN {
			sawFQDN = true
		}
	}
	assert.False(t, sawIPv4, "Detect must not emit an Occurrence for a disabled category")
	assert.True(t, sawFQDN, "Detect still emits enabled categories")
}

// TestDisabledCategory_EmptySet_ByteIdentical — an empty DisabledCategories
// behaves exactly like an engine built without the field (no regression).
func TestDisabledCategory_EmptySet_ByteIdentical(t *testing.T) {
	plainStore := newSharedStore(t)
	plain, err := engine.New([]byte("identity-secret"), plainStore)
	require.NoError(t, err)
	plainOut, err := plain.Anonymize([]byte(snippetMixed))
	require.NoError(t, err)

	emptyStore := newSharedStore(t)
	withEmpty, err := engine.NewWithPatterns([]byte("identity-secret"), emptyStore, engine.PatternSet{
		DisabledCategories: nil,
	})
	require.NoError(t, err)
	emptyOut, err := withEmpty.Anonymize([]byte(snippetMixed))
	require.NoError(t, err)

	assert.Equal(t, string(plainOut), string(emptyOut),
		"empty DisabledCategories must be byte-identical to engine.New")
}
