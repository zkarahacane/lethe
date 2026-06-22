// csv.go — text-sanitization helpers for the audit surface.
//
// Two sibling scrubbers guard the free-text fields that flow into audit records
// and the CSV export:
//
//   - sanitizeAuditText strips control bytes (< 0x20) and collapses \n / \r / \t
//     to a single space, mirroring gateway.sanitizeAuditField (D-04). It is the
//     re-declared, package-local sibling of that gateway scrubber — the gateway
//     symbol lives in package gateway and is not importable cleanly into api, so
//     the DISCIPLINE is reused (CLAUDE.md: reuse the behavior, not necessarily
//     the symbol). Applied to actor/resource before a Record and before export so
//     a hostile X-Forwarded-User / email cannot forge a second log line (T-16-08).
//
//   - sanitizeCSVField prefixes a single quote onto any field whose first byte is
//     a spreadsheet formula trigger (= + - @ \t \r), so a CSV opened in Excel /
//     Sheets / LibreOffice never evaluates an injected formula (D-16, SC#3,
//     T-16-07). The trigger set is FIXED by the success criterion — do not widen
//     or narrow it.
//
// On the export path BOTH run, control-byte scrub first then formula prefix, so
// the cell is both log-injection-safe and formula-injection-safe.
package api

import "strings"

// sanitizeAuditText strips control bytes < 0x20 and replaces \n, \r, \t with a
// single space. It is the package-local sibling of gateway.sanitizeAuditField
// (D-04): identical behavior, re-declared because the gateway symbol is not in
// this package. Used on free-text audit fields (actor, resource) before Record
// and before CSV/JSON export so a hostile client value cannot inject a control
// byte or forge a second line.
func sanitizeAuditText(s string) string {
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

// sanitizeCSVField prefixes a leading spreadsheet-formula trigger with a single
// quote so a spreadsheet application does not evaluate the cell as a formula
// (D-16, SC#3 — the trigger set { = + - @ \t \r } is fixed by the success
// criterion). A field that does not begin with a trigger is returned unchanged.
// encoding/csv still handles comma/quote escaping; this only neutralizes the
// formula-injection vector (T-16-07).
func sanitizeCSVField(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}
