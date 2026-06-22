// Package engine_test provides black-box tests for the engine package.
// Per CLAUDE.md: black-box tests use the _test package suffix.
package engine_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// F1 (D-01) — oversized / binary blob pass-through.
//
// These three tests pin the D-01 contract that unblocks the kubernetes/kubernetes
// cold clone: a giant committed binary (the 64.1 MiB sample-device-plugin) and
// any oversized text blob must pass through Anonymize UNCHANGED instead of
// returning a fatal "exceeds limit" error. The binary gate runs FIRST, so a blob
// that is both binary AND oversized is skipped on the binary check and never
// reaches the size guard.
//
// Pass-through is bijection-safe: an oversized text blob mints no mappings, so
// Deanonymize (store-driven) returns it verbatim too — the round-trip is
// byte-identical in both directions.
// -----------------------------------------------------------------------------

// TestAnonymize_Oversize_PassThrough verifies that a text blob larger than the
// configured MaxInputSize passes through Anonymize unchanged with NO error
// (D-01: was a fatal "exceeds limit" error before the F1 reorder).
func TestAnonymize_Oversize_PassThrough(t *testing.T) {
	eng := newTestEngine(t)
	eng.MaxInputSize = 16 // tiny limit so we don't allocate megabytes in CI

	// Text (no NUL byte) and definitely larger than the 16-byte limit. The blob
	// contains a fake-shaped FQDN that WOULD be rewritten if the blob were
	// detected — proving the pass-through short-circuits before detection.
	input := []byte("endpoint: app.prod.company.internal is far past sixteen bytes")
	require.Greater(t, len(input), eng.MaxInputSize, "test blob must exceed the limit")

	out, err := eng.Anonymize(input)
	require.NoError(t, err, "oversized text must pass through, not error (D-01)")
	require.Equal(t, input, out, "oversized text must be returned byte-identical")
}

// TestAnonymize_BinaryBeforeSize verifies the gate ORDER: a blob that is BOTH
// binary (contains a NUL byte) AND larger than the limit passes through on the
// binary gate and never reaches the size guard. This test would FAIL against
// the pre-reorder code (size guard first → "exceeds limit" error on a >limit
// blob regardless of its binary nature).
func TestAnonymize_BinaryBeforeSize(t *testing.T) {
	eng := newTestEngine(t)
	eng.MaxInputSize = 16 // tiny limit

	// Binary (embedded NUL) AND > 16 bytes. If the size guard ran first this
	// would error; the binary gate must win.
	input := append([]byte("ELF\x00binary blob "), bytes.Repeat([]byte{0x00, 0x01}, 32)...)
	require.Greater(t, len(input), eng.MaxInputSize, "test blob must exceed the limit")
	require.Contains(t, string(input), "\x00", "test blob must contain a NUL byte")

	out, err := eng.Anonymize(input)
	require.NoError(t, err, "binary gate must fire before the size guard (D-01)")
	require.Equal(t, input, out, "binary-and-oversized blob must be returned byte-identical")
}

// TestAnonymize_Oversize_Roundtrip verifies bijection survives the pass-through:
// Anonymize an oversized text blob, then Deanonymize the result, and assert the
// final bytes equal the original input byte-for-byte. An oversized blob mints no
// mappings, so the store-driven Deanonymize returns it verbatim.
func TestAnonymize_Oversize_Roundtrip(t *testing.T) {
	eng := newTestEngine(t)
	eng.MaxInputSize = 16 // tiny limit

	input := []byte("namespace: payment-service-prod endpoint app.prod.company.internal")
	require.Greater(t, len(input), eng.MaxInputSize, "test blob must exceed the limit")

	anon, err := eng.Anonymize(input)
	require.NoError(t, err, "oversized text must pass through Anonymize")
	require.Equal(t, input, anon, "Anonymize pass-through must be byte-identical")

	out, err := eng.Deanonymize(anon)
	require.NoError(t, err, "Deanonymize of an oversized pass-through blob must not error")
	require.Equal(t, input, out, "round-trip through Anonymize∘Deanonymize must be byte-identical")
}
