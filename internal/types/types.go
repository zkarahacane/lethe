// Package types defines shared types used across engine and mapping packages.
// This package exists to avoid import cycles — both internal/engine and internal/mapping
// need Category and Entry types, but engine cannot import mapping (that would be circular).
package types

// Category identifies which detector produced a match.
type Category string

const (
	CategoryFQDN      Category = "fqdn"
	CategoryIPv4      Category = "ipv4"
	CategoryNamespace Category = "namespace"
	CategoryHostname  Category = "hostname"
	// CategoryTerm is the category for operator-supplied literal terms masked
	// via PatternSet.CustomTerms. Unlike the four structured infrastructure
	// detectors, term entries are keyed on the exact matched substring
	// (case preserved) so the reverse pass restores casing byte-for-byte.
	CategoryTerm Category = "term"
)

// Entry is a single forward mapping record.
type Entry struct {
	Original string
	Fake     string
	Category Category
}
