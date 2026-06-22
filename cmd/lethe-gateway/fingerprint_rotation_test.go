// fingerprint_rotation_test.go — Phase 26 Plan 02, Task 3. A focused unit
// assertion that proves the per-repo cache fingerprint ROTATES when a synthetic
// entry is frozen into the per-tenant store, which is exactly what forces the
// on-disk patterns.fp sentinel to mismatch and the cache to rebuild on the next
// clone (FRONT 1 of RUNTIME-INSPECT-DIAGNOSIS.md, closed end-to-end).
//
// It exercises the SAME building blocks the fingerprintForRepo closure in main.go
// uses (computeFingerprint over the resolved PatternSet + computeStoreTag over the
// per-tenant store List), via a tiny in-memory fake engine.Store — without
// standing up a full gateway HTTP server. The closure's logic is: derive secret →
// resolve PatternSet → read store.List() → computeStoreTag → computeFingerprint.
// This test pins the store-tag→fingerprint half of that chain (the half this plan
// added), reusing computeStoreTag/computeFingerprint from store_tag_test.go.
//
// Synthetic placeholders ONLY (Orgcorp / orgcorp / zorg) — never a real client
// token. (A grep guard in the acceptance criteria enforces this.)
package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// fakeFingerprintStore is a minimal in-memory engine.Store whose List() returns a
// fixed set of entries — enough to drive computeStoreTag the way the per-repo
// fingerprint closure reads the real per-tenant store. Only List + Put are
// meaningful; the rest satisfy the interface and are unused by the fingerprint
// path.
type fakeFingerprintStore struct {
	entries []engine.Entry
}

func (f *fakeFingerprintStore) List() ([]engine.Entry, error) { return f.entries, nil }

func (f *fakeFingerprintStore) Get(string) (string, bool, error) { return "", false, nil }

func (f *fakeFingerprintStore) GetReverse(string) (string, bool, error) { return "", false, nil }

func (f *fakeFingerprintStore) Put(original, fake string, category engine.Category) error {
	f.entries = append(f.entries, engine.Entry{Original: original, Fake: fake, Category: category})
	return nil
}

func (f *fakeFingerprintStore) Export() (map[string]engine.Entry, error) { return nil, nil }

func (f *fakeFingerprintStore) Close() error { return nil }

// fingerprintForStore reproduces the store-tag→fingerprint computation the
// per-repo fingerprint closure (cmd/lethe-gateway/main.go fingerprintForRepo)
// performs once the secret + resolved PatternSet are known: read store.List(),
// compute the content tag, and fold it into the pattern fingerprint. A List error
// fails CLOSED (mirrors the closure's fail-closed discipline, T-26.2-05).
func fingerprintForStore(t *testing.T, secret []byte, set engine.PatternSet, store engine.Store) string {
	t.Helper()
	entries, err := store.List()
	require.NoError(t, err, "store List must not error in this unit assertion")
	return computeFingerprint(secret, set, computeStoreTag(entries))
}

// TestFingerprintRotation_FreezeRotatesPerRepoFingerprint proves the core
// invariant of this plan: with the SAME secret + SAME resolved PatternSet, the
// per-repo fingerprint computed over an EMPTY store DIFFERS from the fingerprint
// computed over a store holding ONE frozen synthetic entry (Orgcorp → a fake).
// A differing fingerprint guarantees the on-disk patterns.fp sentinel will
// mismatch and the cache will rebuild on the next clone — i.e. a freeze takes
// effect (APPLY-01 SC#1/SC#6, FRONT 1).
func TestFingerprintRotation_FreezeRotatesPerRepoFingerprint(t *testing.T) {
	secret := []byte("fingerprint-rotation-test-secret")
	// A resolved PatternSet a real per-repo clone might use (the value is irrelevant
	// to the assertion — what matters is it is held CONSTANT across before/after).
	set := engine.PatternSet{ExtraFQDNTLDs: []string{"internal"}}

	empty := &fakeFingerprintStore{}
	frozen := &fakeFingerprintStore{entries: []engine.Entry{
		{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm},
	}}

	fpEmpty := fingerprintForStore(t, secret, set, empty)
	fpFrozen := fingerprintForStore(t, secret, set, frozen)

	require.NotEqual(t, fpEmpty, fpFrozen,
		"freezing one synthetic entry MUST rotate the per-repo fingerprint "+
			"(so the patterns.fp sentinel mismatches and the next clone rebuilds)")

	// And the empty-store fingerprint equals today's computePatternsFP byte-for-byte
	// (an un-frozen repo keeps its cache warm — backward compatibility).
	assert.Equal(t, computePatternsFP(secret, set), fpEmpty,
		"an empty table must reproduce today's fingerprint (warm-cache backward-compat)")
}

// TestFingerprintRotation_MintMutatesThenRotates proves the rotation also holds
// when the entry is added through the store's own write path (Put), modelling a
// freeze writing into the live per-tenant store: the same store, fingerprinted
// before and after a Put, yields two different fingerprints.
func TestFingerprintRotation_MintMutatesThenRotates(t *testing.T) {
	secret := []byte("fingerprint-rotation-test-secret")
	set := engine.PatternSet{}

	store := &fakeFingerprintStore{}
	fpBefore := fingerprintForStore(t, secret, set, store)

	require.NoError(t, store.Put("orgcorp.internal", "zorg.local", engine.CategoryFQDN))
	fpAfter := fingerprintForStore(t, secret, set, store)

	assert.NotEqual(t, fpBefore, fpAfter,
		"a freeze (store Put) on the same store MUST rotate its fingerprint")
}
