package inspect

import (
	"unicode"

	"github.com/zkarahacane/lethe/internal/engine"
)

// Token is one sub-word element of an infrastructure identifier value.
//
// Edge-case rules (documented for round-trip correctness):
//
//   - Delimiters (`.`, `-`, `_`): each token records the delimiter that
//     follows it in the original string (Delim = byte value; 0 for the last
//     token). This allows rebuild to recover the exact original byte sequence.
//
//   - Numeric-only tokens ("03", "42"): flagged IsNumeric and NEVER renamed
//     by the Namer — they are positional indices (matches generateHostname
//     keeping the -NN suffix). Digit-only runs are split off from preceding
//     alphabetic runs (e.g. "node03" → ["node", "03"]).
//
//   - CamelCase (D-04): a delimiter-free run is additionally split on a
//     lower→upper case boundary so compound identifiers decompose
//     ("OrgcorpBilling"→["Orgcorp","Billing"]). The acronym rule is the
//     standard Go-identifier one: an uppercase RUN followed by a lowercase
//     letter belongs to the next word, so the boundary falls BEFORE the last
//     uppercase letter of the run ("XMLParser"→["XML","Parser"]). The split is
//     INTERNAL (Delim=0, no structural delimiter injected), exactly like the
//     digit boundary, so the round-trip rebuild stays byte-identical.
//
//   - IsConvention: filled later by the Classifier, not by Tokenize.
type Token struct {
	Text         string
	Delim        byte // delimiter FOLLOWING this token; 0 for the last token
	IsNumeric    bool
	IsConvention bool // set by heuristicClassifier.Keep, not by Tokenize
}

// Shape is the structural record of an infrastructure identifier value after
// splitting. It carries enough information to rebuild the original byte-for-byte
// (round-trip property) and to support shape-preserving substitution by the Namer.
//
// FQDNDepth is set only for CategoryFQDN inputs and equals the number of
// dot-separated labels (len(Tokens) when all separators are dots). It is used
// by the Namer to generate a fake FQDN with the same label count.
type Shape struct {
	Tokens    []Token
	Category  engine.Category
	FQDNDepth int // label count; set only for CategoryFQDN
}

// Tokenize splits value into tokens on `.`, `-`, `_` delimiters, and on
// digit boundaries within each delimiter-free run. The structural Shape is
// returned; it contains enough information to rebuild the original exactly.
//
// Tokenize is pure (no I/O) and deterministic.
//
// Design decisions:
//   - Delimiter-free runs are further split on digit boundaries AND on
//     lower→upper camelCase boundaries (D-04), so compound identifiers
//     ("OrgcorpBilling") decompose into their org segments. Both boundary
//     kinds are internal (Delim=0): no structural delimiter is injected, so
//     the round-trip rebuild remains byte-identical.
//   - Numeric-only tokens (IsNumeric=true) are preserved verbatim by the
//     Namer as positional indices.
//   - FQDNDepth is set to len(Tokens) for CategoryFQDN; it counts dot-labels.
//     Note: mixed-delimiter FQDN values (e.g. "payment-svc.prod") still get
//     FQDNDepth set based on the label count (tokens), not just dot count.
func Tokenize(value string, cat engine.Category) Shape {
	tokens := splitWithDelimiters(value)
	if cat == engine.CategoryFQDN {
		return Shape{
			Tokens:    tokens,
			Category:  cat,
			FQDNDepth: len(tokens),
		}
	}
	return Shape{
		Tokens:   tokens,
		Category: cat,
	}
}

// splitWithDelimiters splits value on '.', '-', '_' delimiters, recording each
// delimiter in the preceding token's Delim field. Within each delimiter-free
// run, it additionally splits on digit/alpha boundaries. Numeric-only tokens
// are flagged IsNumeric.
func splitWithDelimiters(value string) []Token {
	if value == "" {
		return []Token{}
	}

	var tokens []Token

	// Walk the string, collecting runs separated by delimiter bytes.
	start := 0
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == '.' || b == '-' || b == '_' {
			// Emit the run [start, i) followed by delimiter b.
			run := value[start:i]
			subTokens := splitDigitBoundary(run, b)
			tokens = append(tokens, subTokens...)
			start = i + 1
		}
	}
	// Emit the final run (no trailing delimiter → Delim=0 on last token).
	if start < len(value) {
		run := value[start:]
		subTokens := splitDigitBoundary(run, 0)
		tokens = append(tokens, subTokens...)
	}

	// Patch up: the delimiter b was assigned to the last sub-token of each run.
	// For all sub-tokens within a run except the last, the delimiter is 0
	// (they are joined within the same run, not by a structural delimiter).
	// The last sub-token of each run carries the structural delimiter.
	// This is already handled correctly by splitDigitBoundary which assigns
	// the delimiter only to its last token.

	return tokens
}

// splitDigitBoundary breaks a delimiter-free run into sub-tokens on digit/alpha
// boundaries AND on lower→upper camelCase boundaries (D-04). The trailingDelim
// is assigned to the Delim field of the LAST sub-token; all others get Delim=0
// (the boundaries are INTERNAL — no structural delimiter is injected, so the
// rebuild is byte-identical).
//
// Boundary rules (ASCII only, deterministic):
//
//  1. digit↔alpha transition ("node03" → ["node","03"]).
//  2. lower→upper camelCase ("OrgcorpBilling" → ["Orgcorp","Billing"]).
//  3. acronym rule: an uppercase RUN followed by a lowercase letter splits
//     BEFORE the run's last uppercase letter ("XMLParser" → ["XML","Parser"]).
//     This is the standard Go-identifier camelCase rule.
//
// Examples:
//
//	"payment",        '-' → [{Text:"payment", Delim:'-'}]
//	"db",             '.' → [{Text:"db",      Delim:'.'}]
//	"03",             0   → [{Text:"03",      Delim:0, IsNumeric:true}]
//	"node03",         '-' → [{Text:"node", Delim:0}, {Text:"03", Delim:'-', IsNumeric:true}]
//	"OrgcorpBilling", 0   → [{Text:"Orgcorp", Delim:0}, {Text:"Billing", Delim:0}]
//	"XMLParser",      0   → [{Text:"XML",     Delim:0}, {Text:"Parser",  Delim:0}]
//	"",               '-' → [{Text:"", Delim:'-'}] (empty run — preserve delimiter)
func splitDigitBoundary(run string, trailingDelim byte) []Token {
	if run == "" {
		// Empty run (e.g. leading delimiter or consecutive delimiters).
		// Return a single empty token to preserve the delimiter in the rebuild.
		// Actually for round-trip correctness we need to emit the delimiter
		// somewhere. We attach it to a zero-length token.
		//
		// In practice legitimate infra identifiers don't start with or have
		// consecutive delimiters, but we handle it defensively.
		return []Token{{Text: "", Delim: trailingDelim}}
	}

	var sub []Token
	segStart := 0
	bs := []byte(run) // run is ASCII for infra identifiers; byte indexing is safe

	for i := 1; i < len(bs); i++ {
		if isSubTokenBoundary(bs, i) {
			seg := run[segStart:i]
			sub = append(sub, Token{
				Text:      seg,
				Delim:     0, // internal boundary, no structural delimiter
				IsNumeric: isNumericOnly(seg),
			})
			segStart = i
		}
	}
	// Emit the last segment with the trailing delimiter.
	lastSeg := run[segStart:]
	sub = append(sub, Token{
		Text:      lastSeg,
		Delim:     trailingDelim,
		IsNumeric: isNumericOnly(lastSeg),
	})

	return sub
}

// isSubTokenBoundary reports whether index i (0 < i < len(bs)) begins a new
// sub-token within a delimiter-free run. It is the deterministic, pure predicate
// implementing the three boundary rules in splitDigitBoundary.
func isSubTokenBoundary(bs []byte, i int) bool {
	prev, cur := bs[i-1], bs[i]

	// Rule 1: digit↔alpha transition (in either direction).
	if isDigitByte(prev) != isDigitByte(cur) {
		return true
	}

	// Rules 2 & 3 apply only between two letters.
	if !isAlphaByte(prev) || !isAlphaByte(cur) {
		return false
	}

	// Rule 2: lower→upper camelCase boundary ("...gBi..." in OrgcorpBilling).
	if isLowerByte(prev) && isUpperByte(cur) {
		return true
	}

	// Rule 3: acronym boundary — an uppercase RUN followed by a lowercase letter
	// splits BEFORE the run's LAST uppercase letter, so the trailing capital
	// starts the next word ("XMLParser" → ["XML","Parser"], boundary before "P").
	// At index i the boundary holds when: bs[i-1] is upper (run continues),
	// bs[i] is upper (the candidate last-capital), and bs[i+1] is lower (the
	// next word begins). i.e. cur is the capital that opens the next word.
	if isUpperByte(prev) && isUpperByte(cur) && i+1 < len(bs) && isLowerByte(bs[i+1]) {
		return true
	}

	return false
}

// isDigitRune reports whether r is an ASCII digit. We restrict to ASCII digits
// for infra identifiers (DNS labels, namespaces, hostnames are ASCII).
func isDigitRune(r rune) bool {
	return r >= '0' && r <= '9'
}

// isDigitByte / isAlphaByte / isLowerByte / isUpperByte are ASCII-only byte
// classifiers used by the sub-token boundary predicate. ASCII is sufficient for
// infra identifiers (DNS labels, namespaces, hostnames, Go identifiers).
func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }
func isLowerByte(b byte) bool { return b >= 'a' && b <= 'z' }
func isUpperByte(b byte) bool { return b >= 'A' && b <= 'Z' }
func isAlphaByte(b byte) bool { return isLowerByte(b) || isUpperByte(b) }

// isNumericOnly reports whether s consists entirely of Unicode digits.
// Used to flag positional index tokens (e.g. "03", "42") that should be
// preserved verbatim by the Namer.
func isNumericOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}
