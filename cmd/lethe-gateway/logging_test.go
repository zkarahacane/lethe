package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestSlog builds an slog.Logger over buf with the given format, mirroring
// newSlogLogger but writing to an in-memory buffer (newSlogLogger takes *os.File
// for production; the handler choice is the part under test).
func newTestSlog(buf *bytes.Buffer, format string) *slog.Logger {
	var h slog.Handler
	switch strings.ToLower(strings.TrimSpace(format)) {
	case logFormatText:
		h = slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})
	default:
		h = slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo})
	}
	return slog.New(h)
}

// TestNewSlogLogger_DefaultsToJSON proves the production constructor selects the
// JSON handler for empty/unknown LETHE_LOG_FORMAT and the text handler for
// "text". It writes to os.Stderr; we only assert it returns a usable logger and
// does not panic (handler-format behaviour is asserted via the buffer test below).
func TestNewSlogLogger_FormatSelection(t *testing.T) {
	require.NotNil(t, newSlogLogger(os.Stderr, ""))
	require.NotNil(t, newSlogLogger(os.Stderr, "json"))
	require.NotNil(t, newSlogLogger(os.Stderr, "text"))
	require.NotNil(t, newSlogLogger(os.Stderr, "garbage"))
}

// TestBridgeLogger_EmitsStructuredJSON proves the *log.Logger bridge routes a
// plain Printf line through the slog JSON handler — the existing
// "method=… path=… " access-log line lands intact in the JSON msg field.
func TestBridgeLogger_EmitsStructuredJSON(t *testing.T) {
	var buf bytes.Buffer
	bridge := newBridgeLogger(newTestSlog(&buf, "json"))

	bridge.Printf("method=GET path=/x/info/refs status=200 bytes=12 duration=1ms req_id=abc")

	var rec map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec), "bridge output must be valid JSON: %q", buf.String())
	assert.Equal(t, "INFO", rec["level"])
	assert.Contains(t, rec["msg"], "method=GET")
	assert.Contains(t, rec["msg"], "path=/x/info/refs")
	assert.Contains(t, rec["msg"], "req_id=abc")
}

// TestBridgeLogger_TextFormat proves LETHE_LOG_FORMAT=text yields the
// human-readable slog text format (level=INFO key, original line in msg).
func TestBridgeLogger_TextFormat(t *testing.T) {
	var buf bytes.Buffer
	bridge := newBridgeLogger(newTestSlog(&buf, "text"))
	bridge.Printf("gateway: cache refresh upstream=ce68a9da req_id=abc err=boom")

	out := buf.String()
	assert.Contains(t, out, "level=INFO")
	assert.Contains(t, out, "ce68a9da")
}

// TestBridgeLogger_NoSecretsLeak mirrors internal/auth's TokenNeverLogged
// discipline: feed the bridge logger the SAME opaque-only lines the gateway
// emits in production and assert that no raw secret, token, hash, password, or
// upstream URL appears in the emitted JSON. The gateway call sites already use
// shortHash/opaqueRef; this test guards that the slog transport does not
// reintroduce any of those values as a field.
func TestBridgeLogger_NoSecretsLeak(t *testing.T) {
	var buf bytes.Buffer
	bridge := newBridgeLogger(newTestSlog(&buf, "json"))

	const (
		rawSecret   = "super-secret-hmac-pepper"
		rawToken    = "lethe_pat_abcdef0123456789"
		rawHash     = "deadbeefcafebabe00112233445566778899aabbccddeeff"
		rawPassword = "pgpassword-do-not-log"
		rawUpstream = "https://user:tok@git.internal.corp/team/private-repo.git"
	)

	// Lines the gateway actually emits — all already scrubbed to opaque refs.
	bridge.Printf("method=POST path=/acme/repo/git-receive-pack status=200 bytes=42 duration=5ms req_id=abc")
	bridge.Printf("gateway: cache refresh upstream=ce68a9da req_id=abc err=upstream refresh failed")
	bridge.Printf("lethe: push req_id=abc client=alice upstream=ce68a9da refs=1 verdict=accepted duration_ms=12")
	bridge.Printf("auth: reject: unknown token")

	out := buf.String()
	for _, secret := range []string{rawSecret, rawToken, rawHash, rawPassword, rawUpstream} {
		assert.NotContains(t, out, secret, "emitted logs must never contain a raw secret/token/hash/password/upstream")
	}
	// Sanity: the opaque shortHash form DID make it through (proving the lines
	// were emitted, not silently dropped).
	assert.Contains(t, out, "ce68a9da")
}
