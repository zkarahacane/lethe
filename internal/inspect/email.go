// Package inspect — email.go
//
// Email-domain extraction (REQ-24-2): an email address user@DOMAIN contributes
// DOMAIN as an FQDN candidate. Today `jean.dupont@orgcorp.ch` yields zero
// candidates while the same domain in a URL is detected — a confirmed org leak.
//
// Design (CONTEXT decision 4 — pure recall, zero precision cost):
//
//   - A stdlib `regexp` RFC5322-ish matcher captures the DOMAIN part of an
//     address. The regexp is anchored so it only fires when a plausible local
//     part precedes the '@' — this rejects npm scopes (`@org/pkg`) and
//     decorators/annotations (`@Component`, `@Override`) which have no local
//     part before the '@'.
//   - The domain must contain at least one dot (`org.example`, `orgcorp.ch`):
//     `user@localhost` is intentionally NOT surfaced (no dotted host signal).
//   - stdlib regexp is RE2 (linear-time, no catastrophic backtracking) — safe on
//     adversarial repo content (T-24-01). No dependency is added (REQ-24-9).
//
// Every surfaced domain is tagged engine.CategoryFQDN so it flows through the
// SAME aggregate→classify→cluster→name→score pipeline as a URL-borne FQDN.
package inspect

import (
	"regexp"
	"strings"

	"github.com/zkarahacane/lethe/internal/engine"
)

// reEmailDomain captures the DOMAIN part of a user@DOMAIN email address.
//
//   - Local part: at least one local-part character must precede '@'. This is
//     what distinguishes a real address from an npm scope `@org/pkg` or an
//     annotation `@Component` (both of which begin with '@' and have no local
//     part), so those never match.
//   - The preceding boundary `(?:^|[^A-Za-z0-9._%+\-@])` ensures we start at the
//     true beginning of the local part and never treat an annotation/scope '@'
//     as the address separator.
//   - Domain: one or more dot-separated labels followed by an alphabetic TLD of
//     length ≥ 2. The required final `\.[A-Za-z]{2,}` enforces the
//     "must contain a dot" rule, so `user@localhost` does not match.
var reEmailDomain = regexp.MustCompile(
	`(?:^|[^A-Za-z0-9._%+\-@])[A-Za-z0-9._%+\-]+@([A-Za-z0-9](?:[A-Za-z0-9\-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9\-]*[A-Za-z0-9])?)*\.[A-Za-z]{2,})`,
)

// extractEmailDomains scans content for user@DOMAIN email addresses and returns
// one harvestCand per distinct domain, tagged engine.CategoryFQDN (REQ-24-2).
//
// Determinism: domains are de-duplicated and the result preserves first-seen
// order across the (ordered) regexp matches — there is no map-iteration in the
// emit path, so the output is stable for identical input.
func extractEmailDomains(content string) []harvestCand {
	matches := reEmailDomain.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return nil
	}

	var out []harvestCand
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		// m[1] is the captured DOMAIN. Normalize trailing dot / case-insensitive
		// dedup but surface the value as matched (lower-cased for stability).
		domain := strings.ToLower(strings.TrimSuffix(m[1], "."))
		if domain == "" {
			continue
		}
		if _, ok := seen[domain]; ok {
			continue
		}
		seen[domain] = struct{}{}
		out = append(out, harvestCand{value: domain, category: engine.CategoryFQDN})
	}
	return out
}
