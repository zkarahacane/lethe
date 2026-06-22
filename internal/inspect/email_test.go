package inspect

import (
	"testing"

	"github.com/zkarahacane/lethe/internal/engine"
)

// TestEmailDomains_Extraction covers REQ-24-2: an email address user@DOMAIN
// contributes DOMAIN as an FQDN candidate, while a non-email "@" (a decorator
// or annotation) yields nothing. Pure recall — zero precision cost.
func TestEmailDomains_Extraction(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string // expected candidate values (domains), order-insensitive
	}{
		{
			name:    "simple email surfaces domain",
			content: "contact: a.b@org.example",
			want:    []string{"org.example"},
		},
		{
			name:    "dotted-local email surfaces domain",
			content: "jean.dupont@orgcorp.ch please reply",
			want:    []string{"orgcorp.ch"},
		},
		{
			name:    "multiple emails surface each domain",
			content: "from alice@xyz.example to bob@portefeuille.internal",
			want:    []string{"xyz.example", "portefeuille.internal"},
		},
		{
			name:    "decorator @Component is not an email",
			content: "@Component\npublic class X {}",
			want:    nil,
		},
		{
			name:    "npm scope @org is not an email",
			content: `import x from "@org/pkg"`,
			want:    nil,
		},
		{
			name:    "bare at-sign with no domain dot yields nothing",
			content: "user@localhost",
			want:    nil,
		},
		{
			name:    "no at-sign yields nothing",
			content: "just some prose with org.example mentioned",
			want:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractEmailDomains(tt.content)

			// Every returned candidate must be tagged CategoryFQDN.
			gotVals := make([]string, 0, len(got))
			for _, c := range got {
				if c.category != engine.CategoryFQDN {
					t.Fatalf("email candidate %q: category = %v, want CategoryFQDN", c.value, c.category)
				}
				gotVals = append(gotVals, c.value)
			}

			if !sameSet(gotVals, tt.want) {
				t.Fatalf("extractEmailDomains(%q) values = %v, want %v", tt.content, gotVals, tt.want)
			}
		})
	}
}

// sameSet reports whether a and b contain the same elements (ignoring order and
// duplicates). Test-only helper.
func sameSet(a, b []string) bool {
	am := map[string]struct{}{}
	for _, v := range a {
		am[v] = struct{}{}
	}
	bm := map[string]struct{}{}
	for _, v := range b {
		bm[v] = struct{}{}
	}
	if len(am) != len(bm) {
		return false
	}
	for k := range am {
		if _, ok := bm[k]; !ok {
			return false
		}
	}
	return true
}
