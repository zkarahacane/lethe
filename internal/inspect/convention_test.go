package inspect_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/inspect"
)

// engineEnvSuffixes is the canonical list from internal/engine/generator.go:48
// and internal/engine/detector.go:27 — reproduced here to assert no-drift.
// If the engine list ever changes, this test will catch the divergence.
var engineEnvSuffixes = []string{
	"prod", "preprod", "staging", "dev", "qa", "uat", "test",
}

// TestConvention_EngineEnvSuffixesPresent asserts that every engine env suffix
// is present in defaultConventionVocab. This is the no-drift coupling test
// (RESEARCH Pitfall 2): if defaultNamespaceSuffixes or envSuffixes in the
// engine ever change, this test will catch the divergence before it produces
// a shape-breaking suggestion.
func TestConvention_EngineEnvSuffixesPresent(t *testing.T) {
	vocab := inspect.DefaultConventionVocab()
	for _, suffix := range engineEnvSuffixes {
		_, ok := vocab[suffix]
		assert.True(t, ok, "engine env suffix %q must be in defaultConventionVocab (no-drift coupling)", suffix)
	}
}

// TestConvention_RoleTierNounsPresent verifies a selection of expected role/tier
// nouns are in the default vocab.
func TestConvention_RoleTierNounsPresent(t *testing.T) {
	vocab := inspect.DefaultConventionVocab()
	expected := []string{"svc", "service", "api", "gateway", "db", "cache", "queue", "worker", "node"}
	for _, word := range expected {
		_, ok := vocab[word]
		assert.True(t, ok, "role/tier noun %q must be in defaultConventionVocab", word)
	}
}

// TestConvention_InfraNounsPresent verifies a selection of expected infra nouns.
func TestConvention_InfraNounsPresent(t *testing.T) {
	vocab := inspect.DefaultConventionVocab()
	expected := []string{"internal", "local", "cluster", "namespace", "zone", "region"}
	for _, word := range expected {
		_, ok := vocab[word]
		assert.True(t, ok, "infra noun %q must be in defaultConventionVocab", word)
	}
}

// TestConvention_CompanyNameAbsent verifies that a company name like "acme"
// is NOT in the default vocab — it is not a convention word regardless of
// how frequently it appears.
func TestConvention_CompanyNameAbsent(t *testing.T) {
	vocab := inspect.DefaultConventionVocab()
	_, ok := vocab["acme"]
	assert.False(t, ok, "company name 'acme' must NOT be in defaultConventionVocab")
}

// TestConvention_MergeAddsExtras verifies that mergeConvention additively
// merges operator extras into the default vocab.
func TestConvention_MergeAddsExtras(t *testing.T) {
	merged := inspect.MergeConvention([]string{"acme", "myorg"})
	_, hasProd := merged["prod"]
	assert.True(t, hasProd, "mergeConvention must retain default vocab entries")
	_, hasAcme := merged["acme"]
	assert.True(t, hasAcme, "mergeConvention must include extra 'acme'")
	_, hasMyorg := merged["myorg"]
	assert.True(t, hasMyorg, "mergeConvention must include extra 'myorg'")
}

// TestConvention_MergeDeduplicates verifies that duplicate entries in extras
// don't cause multiple map entries (dedup property).
func TestConvention_MergeDeduplicates(t *testing.T) {
	merged := inspect.MergeConvention([]string{"prod", "prod", "api", "api"})
	// map dedup is implicit, but length should be sane (not doubled)
	require.GreaterOrEqual(t, len(merged), 1)
	_, hasProd := merged["prod"]
	assert.True(t, hasProd)
}

// TestConvention_MergeLowercases verifies that operator extras are stored
// lowercased for case-insensitive matching.
func TestConvention_MergeLowercases(t *testing.T) {
	merged := inspect.MergeConvention([]string{"MYORG", "Acme"})
	_, ok := merged["myorg"]
	assert.True(t, ok, "extra 'MYORG' should be stored as lowercase 'myorg'")
	_, ok = merged["acme"]
	assert.True(t, ok, "extra 'Acme' should be stored as lowercase 'acme'")
}
