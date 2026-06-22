package inspect

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestStructuredNaming_SWN is the REQ-24-4 acceptance: an ENV-CODE-ROLE-NN value
// surfaces the org acronym segment (XYZ) as a CategoryTerm candidate.
func TestStructuredNaming_SWN(t *testing.T) {
	iac := map[string][]string{
		"infra/main.tf": {"P-XYZ-RG-REACT-01"},
	}
	got := detectStructuredNaming(iac, nil)
	values := candValuesLower(got)
	assert.Containsf(t, values, "xyz",
		"P-XYZ-RG-REACT-01 must surface 'XYZ'; got %v", values)
	// Every surfaced candidate is a CategoryTerm (bare org token).
	for _, c := range got {
		assert.Equal(t, engine.CategoryTerm, c.category,
			"structured-naming candidate %q must be CategoryTerm", c.value)
	}
}

// TestStructuredNaming_DropsPrefixAndIndex asserts the leading env/prefix segment
// and the trailing numeric index are NOT surfaced (only inner code/role segments).
func TestStructuredNaming_DropsPrefixAndIndex(t *testing.T) {
	got := structuredSegments("P-XYZ-RG-REACT-01")
	// inner = XYZ, RG, REACT — prefix "P" and index "01" dropped.
	assert.Equal(t, []string{"XYZ", "RG", "REACT"}, got)
}

// TestStructuredNaming_NonTemplateIgnored asserts an ordinary kebab-case
// identifier (payment-service-prod) is NOT treated as a structured resource code
// — it has no index-terminated shape, so it yields no structured segments.
func TestStructuredNaming_NonTemplateIgnored(t *testing.T) {
	assert.Nil(t, structuredSegments("payment-service-prod"),
		"a plain kebab namespace must not match the resource-code template")
	assert.Nil(t, structuredSegments("acme-staging"),
		"a two-segment kebab value must not match the resource-code template")
}

// TestStructuredNaming_DictGuard asserts a dictionary word recurring inside a
// template is NOT surfaced as an org code. "production"/"service" are word-like
// and must stay out of the structured-org-code surfacing (REQ-24-4 dict guard).
func TestStructuredNaming_DictGuard(t *testing.T) {
	// A template whose inner segments are dictionary words must surface NOTHING.
	iac := map[string][]string{
		"infra/a.tf": {"D-PRODUCTION-SERVICE-GESTION-02"},
	}
	got := detectStructuredNaming(iac, nil)
	values := candValuesLower(got)
	assert.NotContains(t, values, "production", "dict word must not be surfaced as org code")
	assert.NotContains(t, values, "service", "dict word must not be surfaced as org code")
	assert.NotContains(t, values, "gestion", "FR dict word must not be surfaced as org code")
}

// TestRepeatedToken_Threshold asserts a non-dict, non-ecosystem, acronym-shaped
// token recurring across ≥ recurrenceThreshold distinct files is surfaced, while
// the same token below the threshold is not.
func TestRepeatedToken_Threshold(t *testing.T) {
	// "xyz" appears in exactly recurrenceThreshold files → surfaced.
	atThreshold := map[string]string{}
	for i := 0; i < recurrenceThreshold; i++ {
		atThreshold[fileName(i)] = "resource xyz-bucket-" + itoa(i) + "\n"
	}
	got := detectStructuredNaming(nil, atThreshold)
	assert.Containsf(t, candValuesLower(got), "xyz",
		"a token in %d files (>= threshold) must be surfaced; got %v",
		recurrenceThreshold, candValuesLower(got))

	// Below threshold → NOT surfaced.
	below := map[string]string{}
	for i := 0; i < recurrenceThreshold-1; i++ {
		below[fileName(i)] = "resource xyz-bucket-" + itoa(i) + "\n"
	}
	got2 := detectStructuredNaming(nil, below)
	assert.NotContainsf(t, candValuesLower(got2), "xyz",
		"a token in %d files (< threshold) must NOT be surfaced; got %v",
		recurrenceThreshold-1, candValuesLower(got2))
}

// TestRepeatedToken_DictGuard asserts a recurring DICTIONARY word is never
// surfaced by the recurrence arm even far above the threshold.
func TestRepeatedToken_DictGuard(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < recurrenceThreshold*3; i++ {
		// "production" and "service" recur everywhere — both are dict words.
		files[fileName(i)] = "namespace: production-service\n"
	}
	got := detectStructuredNaming(nil, files)
	values := candValuesLower(got)
	assert.NotContains(t, values, "production", "recurring dict word must not be surfaced")
	assert.NotContains(t, values, "service", "recurring dict word must not be surfaced")
}

// TestRepeatedToken_EcosystemGuard asserts a recurring ECOSYSTEM token (e.g.
// prometheus) is not surfaced as an org code.
func TestRepeatedToken_EcosystemGuard(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < recurrenceThreshold*2; i++ {
		files[fileName(i)] = "image: prometheus\nname: argocd\n"
	}
	got := detectStructuredNaming(nil, files)
	values := candValuesLower(got)
	assert.NotContains(t, values, "prometheus", "ecosystem token must not be surfaced")
	assert.NotContains(t, values, "argocd", "ecosystem token must not be surfaced")
}

// TestStructuredNaming_Deterministic asserts the detector output is stable across
// repeated invocations (no map-iteration-dependent ordering). Run by the package
// at -count=5; this test additionally asserts in-process stability.
func TestStructuredNaming_Deterministic(t *testing.T) {
	iac := map[string][]string{
		"z-infra/main.tf": {"P-XYZ-RG-REACT-01", "P-ZRG-DB-API-02"},
		"a-infra/main.tf": {"D-XQL-NET-CORE-09"},
	}
	files := map[string]string{}
	for i := 0; i < recurrenceThreshold; i++ {
		files[fileName(i)] = "resource xyz-bucket\nresource xql-db\n"
	}
	first := candValuesLower(detectStructuredNaming(iac, files))
	for i := 0; i < 8; i++ {
		got := candValuesLower(detectStructuredNaming(iac, files))
		assert.Equalf(t, first, got, "structured-naming output must be deterministic (run %d)", i)
	}
}

// --- isStructuredOrgCode unit coverage --------------------------------------

func TestIsStructuredOrgCode(t *testing.T) {
	cases := []struct {
		tok  string
		want bool
	}{
		{"xyz", true},         // acronym-shaped, non-dict, non-ecosystem
		{"xql", true},         // acronym-shaped
		{"01", false},         // numeric
		{"", false},           // empty
		{"prometheus", false}, // ecosystem
		{"production", false}, // dict (FR/EN)
		{"service", false},    // dict + ecosystem
		{"react", false},      // ecosystem (covered via ecosystemAllow/codeNoiseRoots set)
	}
	for _, tc := range cases {
		assert.Equalf(t, tc.want, isStructuredOrgCode(tc.tok),
			"isStructuredOrgCode(%q)", tc.tok)
	}
}

// TestIsStructuredOrgCode_MinLengthFloor (quick-260612-hyz FIX 2b): 1-2 rune
// tokens carry too little signal to ever be a reviewable org code — they are
// rejected by the hard >=3-rune floor BEFORE any dictionary/gazetteer check,
// in BOTH detector arms (the floor lives in the shared isStructuredOrgCode
// chokepoint). This changes the old contract that surfaced "RG".
func TestIsStructuredOrgCode_MinLengthFloor(t *testing.T) {
	for _, tok := range []string{"p", "d", "q", "rg", "ab"} {
		assert.Falsef(t, isStructuredOrgCode(tok),
			"%q (<3 runes) must never surface as a structured org code", tok)
	}
	// 3+ rune synthetic org tokens still surface (recall preserved).
	assert.True(t, isStructuredOrgCode("xyz"), "3-rune org acronym must still surface")
	assert.True(t, isStructuredOrgCode("zorg"), "synthetic org token must still surface")
}

// TestIsStructuredOrgCode_GazetteerUnion (quick-260612-hyz FIX 2c+2d): the
// structured-naming gate consults the FULL gazetteer union via
// lookupGazetteerSet — Azure CAF resource abbreviations (vnet, snet, nsg, pep)
// and any package/protocol/file-ext/keyword/code-root token are rejected, while
// unknown org tokens still pass (strict widening, never a recall narrowing).
func TestIsStructuredOrgCode_GazetteerUnion(t *testing.T) {
	for _, tok := range []string{"vnet", "snet", "nsg", "pep", "vmss", "ampls"} {
		assert.Falsef(t, isStructuredOrgCode(tok),
			"CAF abbreviation %q must be gazetteer-rejected", tok)
	}
	// Non-CAF gazetteer members (other sets) are also rejected via the union.
	assert.False(t, isStructuredOrgCode("mqtt"), "protocol abbrev must be rejected via the union")
	assert.False(t, isStructuredOrgCode("boto3"), "package short-name must be rejected via the union")
	// Unknown org tokens still pass.
	assert.True(t, isStructuredOrgCode("zorg"), "unknown org token must still surface")
}

// TestStructuredNaming_ShortSegmentsNotSurfaced (quick-260612-hyz FIX 2b):
// neither arm may surface a 1-2 char token. The template arm drops "RG" from
// P-XYZ-RG-REACT-01 (new contract) and the recurring arm drops recurring
// single-letter tokens even far above the threshold.
func TestStructuredNaming_ShortSegmentsNotSurfaced(t *testing.T) {
	iac := map[string][]string{
		"infra/main.tf": {"P-XYZ-RG-REACT-01"},
	}
	got := candValuesLower(detectStructuredNaming(iac, nil))
	assert.Contains(t, got, "xyz", "the org acronym XYZ must still surface")
	assert.NotContains(t, got, "rg", "2-char RG must no longer surface (>=3-rune floor)")

	files := map[string]string{}
	for i := 0; i < recurrenceThreshold*2; i++ {
		files[fileName(i)] = "resource p-bucket\nvar d = q\n"
	}
	got2 := candValuesLower(detectStructuredNaming(nil, files))
	for _, tok := range []string{"p", "d", "q"} {
		assert.NotContainsf(t, got2, tok,
			"recurring 1-char token %q must never surface (>=3-rune floor)", tok)
	}
}

// TestDictWord_EmbeddedFloor (quick-260612-hyz FIX 2a): the embedded EN
// wordlist floor makes dictionary rejection identical with or without a system
// wordlist. Built against a NONEXISTENT system path (simulated container
// absence), the dict still rejects English words — including web2-absent
// plural forms (tags) via the singular fallback — while org tokens pass.
func TestDictWord_EmbeddedFloor(t *testing.T) {
	dict := buildENDict("/nonexistent/path/to/words")
	assert.GreaterOrEqual(t, len(dict), 100000,
		"the embedded floor must populate the EN dict without a system wordlist")

	for _, w := range []string{"graph", "tags", "cluster", "billing"} {
		ok, _ := dictWordIn(dict, w)
		assert.Truef(t, ok, "%q must be a dict word under the embedded floor", w)
	}
	for _, tok := range []string{"zorg", "orgcorp", "xql"} {
		ok, _ := dictWordIn(dict, tok)
		assert.Falsef(t, ok, "org token %q must NOT be a dict word", tok)
	}
}

// --- small test helpers ------------------------------------------------------

func candValuesLower(cs []harvestCand) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, strings.ToLower(c.value))
	}
	return out
}

func fileName(i int) string { return "infra/f" + itoa(i) + ".tf" }

// itoa is a tiny base-10 int→string helper to avoid importing strconv in the
// test for a single use.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}
