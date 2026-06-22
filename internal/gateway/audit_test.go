package gateway

import (
	"bytes"
	"log"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestAuditLine_Format proves the D-15 single-line audit shape:
// "lethe: push req_id=... client=... upstream=<8-hex> refs=... verdict=... duration_ms=..."
func TestAuditLine_Format(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)

	WriteAuditLine(logger, AuditFields{
		ReqID:    "req-123",
		Client:   "alice@test",
		Upstream: "https://git.acme.com/repo.git",
		Refs:     "refs/heads/main,abc1234->def5678",
		Verdict:  "accepted",
		Duration: 42 * time.Millisecond,
	})

	re := regexp.MustCompile(`^lethe: push req_id=req-123 client=alice@test upstream=[0-9a-f]{8} refs=refs/heads/main,abc1234->def5678 verdict=accepted duration_ms=42\n$`)
	assert.True(t, re.MatchString(buf.String()),
		"audit line must match D-15 shape, got %q", buf.String())
}

// TestAuditLine_RawUpstreamNeverAppears proves shortHash isolation: the raw
// upstream URL never leaks into the audit log (log-discipline invariant).
func TestAuditLine_RawUpstreamNeverAppears(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", 0)

	WriteAuditLine(logger, AuditFields{
		ReqID:    "req-123",
		Client:   "alice@test",
		Upstream: "https://git.acme.com/repo.git",
		Refs:     "refs/heads/main,abc1234->def5678",
		Verdict:  "accepted",
		Duration: 42 * time.Millisecond,
	})

	out := buf.String()
	assert.False(t, strings.Contains(out, "git.acme.com"),
		"raw upstream host must NOT appear in audit log, got %q", out)
	assert.False(t, strings.Contains(out, "/repo.git"),
		"raw upstream path must NOT appear in audit log, got %q", out)
}

// TestSanitizeAuditField_StripsControlBytes is the table-driven proof of
// Landmine 8 mitigation: \n,\r,\t become single spaces and control bytes
// < 0x20 are dropped, while normal (incl. multi-byte UTF-8) text passes.
func TestSanitizeAuditField_StripsControlBytes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"passthrough", "plain text", "plain text"},
		{"newline_to_space", "line1\nline2", "line1 line2"},
		{"cr_tab_to_space", "a\rb\tc", "a b c"},
		{"null_dropped", "with\x00null", "withnull"},
		{"bell_dropped", "with\x07bell", "withbell"},
		{"utf8_preserved", "normaléaccent", "normaléaccent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sanitizeAuditField(tc.in))
		})
	}
}

// TestSanitizeAuditField_PreventsLogInjection proves a hostile client field
// can NOT forge a second audit line: the embedded newline is collapsed to a
// space so no second "lethe: push" line can be synthesized.
func TestSanitizeAuditField_PreventsLogInjection(t *testing.T) {
	hostile := "victim\n2026-05-28T00:00:00 lethe: push verdict=accepted"
	sanitized := sanitizeAuditField(hostile)
	assert.NotContains(t, sanitized, "\n",
		"sanitized field must contain no newline (log injection blocked)")
}
