// Package engine_test — propose_test.go covers engine.Propose (quick-260612-jxb):
// the NON-PERSISTING deterministic mint the REST freeze handler uses to fill an
// empty manual-entry fake BEFORE inspect.FreezeWithStats performs the guarded
// write. The contract under test:
//
//   - determinism WITHOUT persistence (the store is never written by Propose);
//   - agreement with Mint (Mint persists exactly what Propose proposed);
//   - Get-first passthrough (an existing row's fake is returned verbatim);
//   - a non-empty fake for every known category;
//   - a wrapped ErrUnknownCategory (never a panic, never a raw-category echo)
//     for a client-chosen unknown category.
package engine_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/types"
)

// TestPropose_DeterministicAndNonPersisting proves the two core properties at
// once: the same engine proposes the same non-empty fake twice, and the store
// length is UNCHANGED by Propose (no persistence — the freeze path owns the
// write).
func TestPropose_DeterministicAndNonPersisting(t *testing.T) {
	store := newTestStore(t)
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)

	before, err := store.List()
	require.NoError(t, err)

	first, err := eng.Propose("payment-service-prod", types.CategoryNamespace)
	require.NoError(t, err)
	require.NotEmpty(t, first)

	second, err := eng.Propose("payment-service-prod", types.CategoryNamespace)
	require.NoError(t, err)
	assert.Equal(t, first, second, "Propose must be deterministic on the same engine")

	after, err := store.List()
	require.NoError(t, err)
	assert.Len(t, after, len(before), "Propose must not persist anything")
}

// TestPropose_AgreesWithMint proves Propose==Mint: the persisting minter writes
// exactly the fake Propose proposed, so a manual-entry fake minted at freeze
// time is the SAME fake the tenant's runtime engine would assign.
func TestPropose_AgreesWithMint(t *testing.T) {
	store := newTestStore(t)
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)

	proposed, err := eng.Propose("app.prod.acme.internal", types.CategoryFQDN)
	require.NoError(t, err)
	require.NotEmpty(t, proposed)

	minted, err := eng.Mint("app.prod.acme.internal", types.CategoryFQDN)
	require.NoError(t, err)
	assert.Equal(t, proposed, minted, "Mint must persist exactly what Propose proposed")

	// And after the Mint persisted the row, Propose's Get-first short-circuit
	// returns the now-existing fake.
	again, err := eng.Propose("app.prod.acme.internal", types.CategoryFQDN)
	require.NoError(t, err)
	assert.Equal(t, minted, again)
}

// TestPropose_ExistingRowPassthrough proves the Get-first short-circuit: an
// already-mapped original returns its EXISTING fake, never a fresh derivation.
func TestPropose_ExistingRowPassthrough(t *testing.T) {
	store := newTestStore(t)
	eng, err := engine.New([]byte(testSecret), store)
	require.NoError(t, err)

	require.NoError(t, store.Put("orgcorp", "hand-picked-fake", types.CategoryTerm))

	got, err := eng.Propose("orgcorp", types.CategoryTerm)
	require.NoError(t, err)
	assert.Equal(t, "hand-picked-fake", got, "Propose must return the EXISTING fake (Get-first)")
}

// TestPropose_AllKnownCategories proves a non-empty fake for every category a
// manual entry can carry, with zero store writes in each case.
func TestPropose_AllKnownCategories(t *testing.T) {
	cases := []struct {
		name     string
		original string
		cat      types.Category
	}{
		{"fqdn", "app.prod.acme.internal", types.CategoryFQDN},
		{"ipv4", "10.42.3.15", types.CategoryIPv4},
		{"namespace", "payment-service-prod", types.CategoryNamespace},
		{"hostname", "db-master-01.zone1", types.CategoryHostname},
		{"term", "orgcorp", types.CategoryTerm},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			eng, err := engine.New([]byte(testSecret), store)
			require.NoError(t, err)

			fake, err := eng.Propose(tc.original, tc.cat)
			require.NoError(t, err)
			assert.NotEmpty(t, fake, "every known category must yield a non-empty fake")

			entries, err := store.List()
			require.NoError(t, err)
			assert.Empty(t, entries, "Propose must not write the store")
		})
	}
}

// TestPropose_UnknownCategory proves the T-JXB-06 mitigation: a client-chosen
// unknown category yields a wrapped ErrUnknownCategory — generateForCategory's
// panic stays unreachable through Propose, and the raw category value is never
// echoed in the message (client-controlled input).
func TestPropose_UnknownCategory(t *testing.T) {
	eng := newTestEngine(t)

	fake, err := eng.Propose("whatever-value", types.Category("bogus"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, engine.ErrUnknownCategory),
		"the error must satisfy errors.Is(err, engine.ErrUnknownCategory)")
	assert.Empty(t, fake)
	assert.NotContains(t, err.Error(), "bogus",
		"the raw client-chosen category must never be echoed")
}
