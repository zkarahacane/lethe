// Package inspect — ipdetect.go
//
// RFC1918 / RFC5737 IPv4 literal detection for code+prose mode files (REQ-24-3),
// ported (reimplemented) from the scale-validated spike prototype.
//
// # Why this exists
//
// The phase-06.2 engine.Detect path already detects private IPv4 literals — but
// only inside the value positions it scans on IaC files, and `internal/engine`'s
// hot path must NOT be widened (TestNoHotPathImport). The SPEC scopes IP-in-code
// and IP-in-prose to the inspect layer (CONTEXT decision 5): a real repo such as
// vllm-project carries ~140 RFC1918 IPs in `.md` / `.py` / `.go` files that the
// IaC-shaped engine path never sees, producing `by_type.ip = 0` today. This file
// reimplements a small, self-contained RFC1918/RFC5737 matcher that the harvest
// stage runs on modeCode and modeProse files — additive, suggestion-only, never
// touching the engine.
//
// # Ranges accepted (everything else rejected)
//
//	RFC1918 private:   10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16
//	RFC5737 doc/TEST-NET: 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24
//
// Public addresses (8.8.8.8, 1.1.1.1) are rejected — Lethe only anonymizes
// internal infrastructure, never public IPs (mirrors engine.isValidPrivateIPv4).
//
// # Hard constraints (REQ-24-9)
//
//   - NO new dependency: stdlib regexp + strconv + strings only. The 4-octet
//     regex mirrors engine/detector.go::reIPv4 (RE2, linear-time, no
//     catastrophic backtracking — T-24-06).
//   - Determinism: regex matches are returned in left-to-right scan order; no
//     map iteration is involved.
//   - Additive / suggestion-only: every match becomes a CategoryIPv4 candidate
//     surfaced for review through the SAME aggregate→classify→cluster→name→score
//     pipeline; nothing is auto-applied.
package inspect

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// reInspectIPv4 matches exactly four dotted decimal octets, anchored with \b so a
// 3-octet semver string like "1.29.3" can never match a 4-octet pattern. This
// mirrors engine/detector.go::reIPv4 (DET-02): the regex is intentionally broad;
// the range validation lives in isInspectableIPv4.
var reInspectIPv4 = regexp.MustCompile(`\b(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\b`)

// isInspectableIPv4 reports whether a 4-octet dotted string is a private
// (RFC1918) OR documentation/test-net (RFC5737) IPv4 address that the inspect
// layer should surface. Every other value — public IPs, out-of-range octets,
// non-numeric segments — is rejected.
//
// Accepted ranges:
//
//	RFC1918: 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16
//	RFC5737: 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24
func isInspectableIPv4(val string) bool {
	parts := strings.Split(val, ".")
	if len(parts) != 4 {
		return false
	}
	octets := make([]int, 4)
	for i, p := range parts {
		// Reuse the package numeric guard: a non-digit segment is not an octet.
		if !isNumericOnly(p) {
			return false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return false
		}
		octets[i] = n
	}

	// --- RFC1918 private ranges (mirror engine.isValidPrivateIPv4) ---
	switch {
	case octets[0] == 10:
		// 10.0.0.0/8
		return true
	case octets[0] == 172 && octets[1] >= 16 && octets[1] <= 31:
		// 172.16.0.0/12
		return true
	case octets[0] == 192 && octets[1] == 168:
		// 192.168.0.0/16
		return true
	}

	// --- RFC5737 documentation / TEST-NET ranges (inspect-layer addition) ---
	switch {
	case octets[0] == 192 && octets[1] == 0 && octets[2] == 2:
		// 192.0.2.0/24 (TEST-NET-1)
		return true
	case octets[0] == 198 && octets[1] == 51 && octets[2] == 100:
		// 198.51.100.0/24 (TEST-NET-2)
		return true
	case octets[0] == 203 && octets[1] == 0 && octets[2] == 113:
		// 203.0.113.0/24 (TEST-NET-3)
		return true
	}

	return false
}

// detectIPv4Literals scans arbitrary text content (a code or prose file) for
// RFC1918/RFC5737 IPv4 literals and returns one CategoryIPv4 harvestCand per
// accepted match, in left-to-right scan order. It is invoked by the harvest
// stage for modeCode and modeProse files (CONTEXT decision 5).
//
// The matcher is structure-only — it does not interpret the surrounding code or
// prose; an IP literal in a Go string, a Python variable, or a Markdown sentence
// is treated identically. Public IPs and semver strings are rejected by
// isInspectableIPv4 / the 4-octet \b anchoring.
//
// Determinism: regexp.FindAllString returns matches in scan order; no map
// iteration is involved, so repeated calls on the same content are identical.
func detectIPv4Literals(content string) []harvestCand {
	matches := reInspectIPv4.FindAllString(content, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]harvestCand, 0, len(matches))
	for _, m := range matches {
		if isInspectableIPv4(m) {
			out = append(out, harvestCand{value: m, category: engine.CategoryIPv4})
		}
	}
	return out
}
