// Audit log for the gateway push path (D-15).
//
// WriteAuditLine emits a single grep-friendly line per completed push with
// the fixed prefix "lethe: push " so operators can filter audit entries with
// `grep '^lethe: push '` (distinct from the access-log lines emitted by
// accessLog in middleware.go).
//
// Two log-discipline invariants are enforced here:
//
//   - The raw upstream URL NEVER appears: the upstream field is recorded as
//     shortHash(upstream) (8 hex chars), mirroring middleware.go:137-140 and
//     cache/cache.go's shortHash discipline.
//   - The client field is user-controlled (it originates from the reverse
//     proxy's X-Forwarded-User header at the trust boundary) and is passed
//     through sanitizeAuditField before formatting, mitigating Landmine 8
//     (log injection). The refs field is sanitized too as defense-in-depth.
package gateway

import (
	"log"
	"strings"
	"time"
)

// AuditFields carries the values for one D-15 audit line. All fields are
// simple value types — no pointer/nil discipline required.
type AuditFields struct {
	ReqID    string        // X-Request-Id correlation value
	Client   string        // user-controlled client identity (sanitized before logging)
	Upstream string        // raw upstream URL — short-hashed before logging, never logged verbatim
	Refs     string        // pre-formatted refs summary, e.g. "name,old:7->new:7,..."
	Verdict  string        // "accepted" or "rejected:<category>"
	Duration time.Duration // push processing duration
}

// WriteAuditLine writes exactly one audit log line via a single
// logger.Printf call, in the D-15 field order:
//
//	lethe: push req_id=<id> client=<sanitized> upstream=<8-hex> refs=<sanitized> verdict=<v> duration_ms=<ms>
//
// The "lethe: push " prefix is hard-coded so audit entries are greppable.
// The upstream URL is short-hashed; the client and refs fields are
// sanitized against log injection.
func WriteAuditLine(logger *log.Logger, f AuditFields) {
	logger.Printf("lethe: push req_id=%s client=%s upstream=%s refs=%s verdict=%s duration_ms=%d",
		f.ReqID,
		sanitizeAuditField(f.Client),
		shortHash(f.Upstream),
		sanitizeAuditField(f.Refs),
		f.Verdict,
		f.Duration.Milliseconds(),
	)
}

// sanitizeAuditField strips control bytes < 0x20 and replaces \n, \r, \t
// with single spaces. Prevents log injection via the reverse proxy's
// X-Forwarded-User header (Landmine 8): a hostile client value can not
// forge a second "lethe: push" line because every newline is collapsed to
// a space.
func sanitizeAuditField(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\n', '\r', '\t':
			b.WriteByte(' ')
		default:
			if r < 0x20 {
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}
