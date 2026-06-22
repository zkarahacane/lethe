// store_tag_test.go — Phase 26 Plan 02 Task 1. Locks the store-content tag that
// is folded into the per-tenant/per-repo cache fingerprint so a freeze (which
// writes original→fake rows into the per-tenant store) ROTATES the fingerprint,
// and the existing patterns.fp sentinel-mismatch → os.RemoveAll → rebuild path
// re-anonymizes on the next clone (FRONT 1 of RUNTIME-INSPECT-DIAGNOSIS.md).
//
// Package main, in-package, so it can call the unexported computeStoreTag /
// computeFingerprint / computePatternsFP directly — mirroring patterns_test.go.
//
// Synthetic placeholders ONLY (Orgcorp / orgcorp / zorg). No real client token.
package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestStoreTag_OrderIndependent proves the tag is computed over a SORTED view of
// the store entries, so two stores holding the SAME entries in different
// List()-iteration orders produce the SAME tag (the bijection store gives no
// ordering guarantee; the fingerprint must not thrash on iteration order).
func TestStoreTag_OrderIndependent(t *testing.T) {
	a := []engine.Entry{
		{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm},
		{Original: "orgcorp.internal", Fake: "zorg.local", Category: engine.CategoryFQDN},
		{Original: "orgcorp-prod", Fake: "zorg-staging", Category: engine.CategoryNamespace},
	}
	// Same entries, shuffled order.
	b := []engine.Entry{
		{Original: "orgcorp-prod", Fake: "zorg-staging", Category: engine.CategoryNamespace},
		{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm},
		{Original: "orgcorp.internal", Fake: "zorg.local", Category: engine.CategoryFQDN},
	}

	assert.Equal(t, computeStoreTag(a), computeStoreTag(b),
		"computeStoreTag must be independent of entry iteration order (sort before hashing)")
}

// TestStoreTag_AddingEntryRotates proves that adding ONE more frozen entry
// changes the tag — this is the lever that makes a freeze invalidate the cache.
func TestStoreTag_AddingEntryRotates(t *testing.T) {
	base := []engine.Entry{
		{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm},
	}
	plusOne := []engine.Entry{
		{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm},
		{Original: "orgcorp.internal", Fake: "zorg.local", Category: engine.CategoryFQDN},
	}

	assert.NotEqual(t, computeStoreTag(base), computeStoreTag(plusOne),
		"adding one frozen entry MUST rotate the store tag (a freeze must be observable)")
}

// TestStoreTag_EmptyIsFixed proves an empty (and a nil) store contribute the
// SAME fixed empty-tag — the constant the fingerprint appends as a no-op so an
// empty table reproduces today's fingerprint byte-for-byte.
func TestStoreTag_EmptyIsFixed(t *testing.T) {
	assert.Equal(t, computeStoreTag(nil), computeStoreTag([]engine.Entry{}),
		"a nil store and an empty store must contribute the same fixed empty-tag")
	assert.Equal(t, emptyStoreTag, computeStoreTag(nil),
		"an empty store must contribute the documented fixed empty-tag constant")
}

// TestStoreTag_DistinctFakeRotates proves the tag folds the Fake (and Category)
// too, not just the Original — re-freezing the SAME original to a DIFFERENT fake
// must rotate the tag (the on-disk anonymized mirror would differ).
func TestStoreTag_DistinctFakeRotates(t *testing.T) {
	one := []engine.Entry{{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm}}
	two := []engine.Entry{{Original: "Orgcorp", Fake: "patrol", Category: engine.CategoryTerm}}

	assert.NotEqual(t, computeStoreTag(one), computeStoreTag(two),
		"the same original mapped to a different fake MUST rotate the store tag")
}

// TestStoreTag_OneWayHash proves the tag output is an opaque hex digest, never a
// raw entry value — the tag is folded into patterns.fp on disk and must never
// leak a real infrastructure value (T-26.2-01).
func TestStoreTag_OneWayHash(t *testing.T) {
	entries := []engine.Entry{
		{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm},
	}
	tag := computeStoreTag(entries)

	assert.Len(t, tag, 64, "the store tag must be a sha256 hex digest (64 hex chars)")
	assert.NotContains(t, tag, "Orgcorp", "the store tag must never contain a raw original")
	assert.NotContains(t, tag, "zorg", "the store tag must never contain a raw fake")
}

// TestFingerprint_EmptyTagIsBackwardCompatible proves computeFingerprint with the
// empty-tag equals today's computePatternsFP(secret, set) BYTE-FOR-BYTE — an
// empty table keeps every existing mapping-less cache warm (append-last
// discipline, exactly like CustomTerms / DisabledCategories before it).
func TestFingerprint_EmptyTagIsBackwardCompatible(t *testing.T) {
	secret := []byte("test-secret-for-store-tag-fingerprint")
	set := engine.PatternSet{
		ExtraFQDNTLDs:      []string{"corp", "internal"},
		AllowlistAdditions: []string{"example.com"},
	}

	legacy := computePatternsFP(secret, set)
	withEmptyTag := computeFingerprint(secret, set, computeStoreTag(nil))

	assert.Equal(t, legacy, withEmptyTag,
		"an EMPTY store tag must reproduce today's computePatternsFP output byte-for-byte (warm-cache backward-compat)")
}

// TestFingerprint_StoreContentRotates proves two fingerprints over the SAME
// (secret, set) but stores differing by one frozen entry are DIFFERENT strings —
// this is the end-to-end lever: a freeze rotates the fingerprint, the patterns.fp
// sentinel mismatches, and the next clone rebuilds from the new table.
func TestFingerprint_StoreContentRotates(t *testing.T) {
	secret := []byte("test-secret-for-store-tag-fingerprint")
	set := engine.PatternSet{ExtraFQDNTLDs: []string{"internal"}}

	before := []engine.Entry{}
	after := []engine.Entry{
		{Original: "Orgcorp", Fake: "zorg", Category: engine.CategoryTerm},
	}

	fpBefore := computeFingerprint(secret, set, computeStoreTag(before))
	fpAfter := computeFingerprint(secret, set, computeStoreTag(after))

	require.NotEqual(t, fpBefore, fpAfter,
		"a freeze (one new frozen entry) MUST rotate the per-repo fingerprint")
}
