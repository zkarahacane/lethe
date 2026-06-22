package inspect_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
)

// TestTokenize_NamespaceDelimiters verifies that hyphen-delimited namespace
// values split correctly, record delimiters, and round-trip to the original.
func TestTokenize_NamespaceDelimiters(t *testing.T) {
	s := inspect.Tokenize("payment-service-prod", engine.CategoryNamespace)
	require.Len(t, s.Tokens, 3)
	assert.Equal(t, "payment", s.Tokens[0].Text)
	assert.Equal(t, byte('-'), s.Tokens[0].Delim)
	assert.False(t, s.Tokens[0].IsNumeric)

	assert.Equal(t, "service", s.Tokens[1].Text)
	assert.Equal(t, byte('-'), s.Tokens[1].Delim)

	assert.Equal(t, "prod", s.Tokens[2].Text)
	assert.Equal(t, byte(0), s.Tokens[2].Delim) // last token has no delimiter

	// Round-trip: rebuild from shape == original
	assert.Equal(t, "payment-service-prod", rebuild(s))
}

// TestTokenize_FQDNDepth verifies dot-delimited FQDN values record FQDNDepth
// and round-trip correctly.
func TestTokenize_FQDNDepth(t *testing.T) {
	s := inspect.Tokenize("payment.prod.internal", engine.CategoryFQDN)
	require.Len(t, s.Tokens, 3)
	assert.Equal(t, byte('.'), s.Tokens[0].Delim)
	assert.Equal(t, byte('.'), s.Tokens[1].Delim)
	assert.Equal(t, byte(0), s.Tokens[2].Delim)
	assert.Equal(t, 3, s.FQDNDepth)
	assert.Equal(t, engine.CategoryFQDN, s.Category)
	assert.Equal(t, "payment.prod.internal", rebuild(s))
}

// TestTokenize_NumericIndex verifies that a trailing numeric token is flagged
// IsNumeric and preserved verbatim (it is an index, not a word to rename).
func TestTokenize_NumericIndex(t *testing.T) {
	s := inspect.Tokenize("payment-db-03", engine.CategoryHostname)
	require.Len(t, s.Tokens, 3)
	assert.Equal(t, "payment", s.Tokens[0].Text)
	assert.Equal(t, "db", s.Tokens[1].Text)
	assert.Equal(t, "03", s.Tokens[2].Text)
	assert.True(t, s.Tokens[2].IsNumeric, "trailing numeric token must be flagged IsNumeric")
	assert.False(t, s.Tokens[0].IsNumeric)
	assert.False(t, s.Tokens[1].IsNumeric)
	assert.Equal(t, "payment-db-03", rebuild(s))
}

// TestTokenize_SingleToken verifies a bare, delimiter-free label produces a
// degenerate shape with exactly one token and still round-trips.
func TestTokenize_SingleToken(t *testing.T) {
	s := inspect.Tokenize("payment", engine.CategoryNamespace)
	require.Len(t, s.Tokens, 1)
	assert.Equal(t, "payment", s.Tokens[0].Text)
	assert.Equal(t, byte(0), s.Tokens[0].Delim)
	assert.Equal(t, "payment", rebuild(s))
}

// TestTokenize_MixedDelimiters verifies that mixed delimiter types are each
// recorded correctly so the rebuild recovers the original byte-for-byte.
func TestTokenize_MixedDelimiters(t *testing.T) {
	// A value mixing both dot and hyphen delimiters.
	value := "payment-svc.prod"
	s := inspect.Tokenize(value, engine.CategoryFQDN)
	assert.Equal(t, value, rebuild(s), "round-trip must be byte-for-byte identical")
}

// TestTokenize_UnderscoreDelimiter verifies underscore delimiter is recorded
// and round-trips correctly.
func TestTokenize_UnderscoreDelimiter(t *testing.T) {
	value := "payment_service_prod"
	s := inspect.Tokenize(value, engine.CategoryNamespace)
	assert.Equal(t, value, rebuild(s))
}

// TestTokenize_RoundTripProperty tests that the rebuild-from-shape invariant
// holds for a variety of representative infrastructure identifier values.
func TestTokenize_RoundTripProperty(t *testing.T) {
	cases := []struct {
		value    string
		category engine.Category
	}{
		{"payment-service-prod", engine.CategoryNamespace},
		{"payment.prod.internal", engine.CategoryFQDN},
		{"payment-db-03", engine.CategoryHostname},
		{"worker-node-03.dc2", engine.CategoryHostname},
		{"app.prod.company.internal", engine.CategoryFQDN},
		{"ns", engine.CategoryNamespace},
		{"payment", engine.CategoryNamespace},
		{"svc-42", engine.CategoryHostname},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			s := inspect.Tokenize(tc.value, tc.category)
			got := rebuild(s)
			assert.Equal(t, tc.value, got, "rebuild must equal original for %q", tc.value)
		})
	}
}

// TestTokenize_CategoryRecorded verifies the Category field on Shape is
// set to the input category.
func TestTokenize_CategoryRecorded(t *testing.T) {
	s := inspect.Tokenize("payment-prod", engine.CategoryNamespace)
	assert.Equal(t, engine.CategoryNamespace, s.Category)
}

// TestTokenize_CamelCaseSplit verifies D-04: a delimiter-free camelCase compound
// identifier decomposes into its segments on the lower→upper case boundary, with
// NO structural delimiter injected (the boundary keeps Delim=0, exactly like the
// digit boundary), so the round-trip rebuild stays byte-identical.
func TestTokenize_CamelCaseSplit(t *testing.T) {
	t.Run("two-segment compound decomposes", func(t *testing.T) {
		s := inspect.Tokenize("OrgcorpBilling", engine.CategoryTerm)
		require.Len(t, s.Tokens, 2)
		assert.Equal(t, "Orgcorp", s.Tokens[0].Text)
		assert.Equal(t, byte(0), s.Tokens[0].Delim, "internal camelCase boundary injects NO delimiter")
		assert.Equal(t, "Billing", s.Tokens[1].Text)
		assert.Equal(t, byte(0), s.Tokens[1].Delim)
		assert.Equal(t, "OrgcorpBilling", rebuild(s), "camelCase split must round-trip byte-identically")
	})

	t.Run("three-segment compound decomposes", func(t *testing.T) {
		s := inspect.Tokenize("OrgcorpBillingService", engine.CategoryTerm)
		require.Len(t, s.Tokens, 3)
		assert.Equal(t, "Orgcorp", s.Tokens[0].Text)
		assert.Equal(t, "Billing", s.Tokens[1].Text)
		assert.Equal(t, "Service", s.Tokens[2].Text)
		assert.Equal(t, "OrgcorpBillingService", rebuild(s))
	})

	t.Run("acronym-adjacent boundary: upper-run yields its own token then Title", func(t *testing.T) {
		// Chosen acronym rule (pinned): an uppercase RUN that is immediately
		// followed by a lowercase letter belongs to the NEXT word — the boundary
		// falls before the last uppercase letter of the run. "XMLParser" → the
		// "XML" run is followed by "Parser", so the boundary is before the final
		// "P": ["XML", "Parser"]. This is the standard Go-identifier camelCase
		// rule (an acronym keeps its uppercase run, the trailing capital starts
		// the next word).
		s := inspect.Tokenize("XMLParser", engine.CategoryTerm)
		require.Len(t, s.Tokens, 2)
		assert.Equal(t, "XML", s.Tokens[0].Text)
		assert.Equal(t, byte(0), s.Tokens[0].Delim)
		assert.Equal(t, "Parser", s.Tokens[1].Text)
		assert.Equal(t, "XMLParser", rebuild(s))
	})

	t.Run("camelCase combines with digit and delimiter boundaries", func(t *testing.T) {
		// A run mixing camelCase, a digit boundary, and a delimiter must split on
		// all three and still rebuild byte-identically.
		s := inspect.Tokenize("OrgcorpDB03.prod", engine.CategoryFQDN)
		// OrgcorpDB03 → ["Orgcorp","DB","03"] ; then ".prod"
		require.Len(t, s.Tokens, 4)
		assert.Equal(t, "Orgcorp", s.Tokens[0].Text)
		assert.Equal(t, byte(0), s.Tokens[0].Delim)
		assert.Equal(t, "DB", s.Tokens[1].Text)
		assert.Equal(t, byte(0), s.Tokens[1].Delim)
		assert.Equal(t, "03", s.Tokens[2].Text)
		assert.True(t, s.Tokens[2].IsNumeric)
		assert.Equal(t, byte('.'), s.Tokens[2].Delim, "the digit segment carries the structural '.' delimiter")
		assert.Equal(t, "prod", s.Tokens[3].Text)
		assert.Equal(t, "OrgcorpDB03.prod", rebuild(s))
	})

	t.Run("all-lowercase DNS identifiers are UNCHANGED (no false splits)", func(t *testing.T) {
		s := inspect.Tokenize("payment-service-prod", engine.CategoryNamespace)
		require.Len(t, s.Tokens, 3)
		assert.Equal(t, "payment", s.Tokens[0].Text)
		assert.Equal(t, "service", s.Tokens[1].Text)
		assert.Equal(t, "prod", s.Tokens[2].Text)
		assert.Equal(t, "payment-service-prod", rebuild(s))
	})

	t.Run("single capitalized token does not split", func(t *testing.T) {
		// One leading capital with the rest lowercase has no lower→upper boundary.
		s := inspect.Tokenize("Orgcorp", engine.CategoryTerm)
		require.Len(t, s.Tokens, 1)
		assert.Equal(t, "Orgcorp", s.Tokens[0].Text)
		assert.Equal(t, "Orgcorp", rebuild(s))
	})
}

// rebuild reconstructs the original value from a Shape by joining tokens
// with their recorded delimiters. This is the round-trip property test helper.
func rebuild(s inspect.Shape) string {
	var b strings.Builder
	for _, tok := range s.Tokens {
		b.WriteString(tok.Text)
		if tok.Delim != 0 {
			b.WriteByte(tok.Delim)
		}
	}
	return b.String()
}
