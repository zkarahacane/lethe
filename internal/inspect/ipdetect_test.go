package inspect

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestDetectIPv4_RFC1918 covers the three RFC1918 private ranges in both code-
// and prose-shaped content (REQ-24-3). Each accepted literal must surface as a
// CategoryIPv4 candidate.
func TestDetectIPv4_RFC1918(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string // the single IP expected to surface
	}{
		{"go-10/8", `addr := "10.20.30.40"`, "10.20.30.40"},
		{"go-172.16/12", `host = "172.16.0.5"`, "172.16.0.5"},
		{"go-172.31-upper-bound", `host = "172.31.255.254"`, "172.31.255.254"},
		{"go-192.168/16", `ip := "192.168.1.1"`, "192.168.1.1"},
		{"prose-md", "node at 192.168.1.5 in the rack", "192.168.1.5"},
		{"python-string", `IP = "10.0.0.1"  # internal`, "10.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectIPv4Literals(tc.content)
			values := candValues(got)
			assert.Containsf(t, values, tc.want,
				"expected IP %q surfaced from %q; got %v", tc.want, tc.content, values)
			// Every surfaced candidate is tagged CategoryIPv4.
			for _, c := range got {
				assert.Equal(t, engine.CategoryIPv4, c.category,
					"IP candidate %q must be tagged CategoryIPv4", c.value)
			}
		})
	}
}

// TestDetectIPv4_RFC5737 covers the documentation / TEST-NET ranges, which the
// engine's RFC1918-only validator rejects but the inspect layer must surface.
func TestDetectIPv4_RFC5737(t *testing.T) {
	cases := []struct {
		content string
		want    string
	}{
		{`example := "192.0.2.10"`, "192.0.2.10"},      // TEST-NET-1
		{`doc at 198.51.100.7 here`, "198.51.100.7"},   // TEST-NET-2
		{`see 203.0.113.9 for details`, "203.0.113.9"}, // TEST-NET-3
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			got := detectIPv4Literals(tc.content)
			values := candValues(got)
			assert.Containsf(t, values, tc.want,
				"expected RFC5737 IP %q surfaced from %q; got %v", tc.want, tc.content, values)
		})
	}
}

// TestDetectIPv4_RejectPublic asserts public / non-private IPs are NOT surfaced —
// Lethe never anonymizes public addresses.
func TestDetectIPv4_RejectPublic(t *testing.T) {
	for _, content := range []string{
		`dns := "8.8.8.8"`,
		`cf := "1.1.1.1"`,
		`google "8.8.4.4"`,
		// out-of-private-but-adjacent: 172.15.x and 172.32.x are NOT in /12.
		`edge "172.15.0.1"`,
		`edge "172.32.0.1"`,
		// 192.0.3.x is just outside TEST-NET-1 (192.0.2.0/24).
		`x "192.0.3.1"`,
		// 0.0.0.0 is not a private literal we surface.
		`bind "0.0.0.0"`,
	} {
		got := detectIPv4Literals(content)
		assert.Emptyf(t, got, "public/non-private IP in %q must NOT surface; got %v",
			content, candValues(got))
	}
}

// TestDetectIPv4_RejectSemver asserts a 3-octet semver-shaped string never
// matches the 4-octet \b-anchored pattern.
func TestDetectIPv4_RejectSemver(t *testing.T) {
	for _, content := range []string{
		`version "1.29.3"`,
		`v = "10.20.30"`, // 3-octet — even with a private-looking head, not 4 octets.
		`ver: 2.0.1`,
	} {
		got := detectIPv4Literals(content)
		assert.Emptyf(t, got, "semver-shaped %q must NOT surface an IP; got %v",
			content, candValues(got))
	}
}

// TestDetectIPv4_RejectOutOfRangeOctet asserts an octet > 255 is rejected.
func TestDetectIPv4_RejectOutOfRangeOctet(t *testing.T) {
	for _, content := range []string{
		`bad "10.256.0.1"`,
		`bad "999.1.2.3"`,
	} {
		got := detectIPv4Literals(content)
		assert.Emptyf(t, got, "out-of-range octet in %q must NOT surface; got %v",
			content, candValues(got))
	}
}

// TestDetectIPv4_Multiple asserts multiple IPs on one line are all surfaced in
// scan order (determinism).
func TestDetectIPv4_Multiple(t *testing.T) {
	content := `peers = ["10.0.0.1", "192.168.0.2", "8.8.8.8", "203.0.113.5"]`
	got := detectIPv4Literals(content)
	values := candValues(got)
	// public 8.8.8.8 dropped; the three private/doc IPs surface in scan order.
	assert.Equal(t, []string{"10.0.0.1", "192.168.0.2", "203.0.113.5"}, values)
}

// candValues is a small test helper extracting the .value field of a harvestCand
// slice in order.
func candValues(cs []harvestCand) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.value)
	}
	return out
}
