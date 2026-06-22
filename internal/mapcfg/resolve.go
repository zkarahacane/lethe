// resolve.go — the 3-level mapping-config inheritance merge (D-02).
//
// Resolve folds a repo override row, the org-default row, and the compiled
// engine defaults into one EFFECTIVE ResolvedConfig. The merge is deterministic
// (sorted + deduped) so the per-repo fingerprint that wave 2 hashes is
// byte-stable across runs — non-determinism would thrash the clone cache.
//
// The "using org defaults" indicator (SC#1) is driven by repo-row PRESENCE, not
// a field compare: ResolvedConfig.Inherited == (repoRow == nil).
package mapcfg

import (
	"sort"

	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/types"
)

// Resolve produces the effective ResolvedConfig from the 3 inheritance levels:
//
//	repo override row  →  org-default row  →  compiled engine defaults
//
// Precedence is additive-with-override: the more specific level wins for the
// scalar Scope, and the list fields (DisabledCategories / Allowlist /
// ExtraFQDNTLDs / ExtraNamespaceSuffixes) are UNIONED across the levels present,
// then sorted + deduped for determinism. A repo with its own row layers ITS
// values over the org defaults; a repo with no row inherits the org defaults
// (Inherited=true). Both rows may be nil (a brand-new tenant with no config at
// all), in which case the result is the compiled engine defaults — every list
// empty, nothing disabled.
//
// Inherited reflects repoRow presence ONLY (D-02): it is true exactly when
// repoRow == nil, regardless of whether the resolved fields happen to equal the
// org defaults.
func Resolve(repoRow, orgDefaultRow *Config) ResolvedConfig {
	disabled := newStrSet()
	allowlist := newStrSet()
	extraTLDs := newStrSet()
	extraNS := newStrSet()
	scope := ""

	// Apply the org-default level first (lower precedence), then the repo
	// override level (higher precedence) so the repo's Scope wins the scalar.
	for _, c := range []*Config{orgDefaultRow, repoRow} {
		if c == nil {
			continue
		}
		disabled.addAll(c.DisabledCategories)
		allowlist.addAll(c.Allowlist)
		extraTLDs.addAll(c.ExtraFQDNTLDs)
		extraNS.addAll(c.ExtraNamespaceSuffixes)
		if c.Scope != "" {
			scope = c.Scope
		}
	}

	return ResolvedConfig{
		DisabledCategories:     disabled.sorted(),
		Scope:                  scope,
		Allowlist:              allowlist.sorted(),
		ExtraFQDNTLDs:          extraTLDs.sorted(),
		ExtraNamespaceSuffixes: extraNS.sorted(),
		Inherited:              repoRow == nil,
	}
}

// PatternSet maps the resolved config onto an engine.PatternSet — the single
// conversion point wave 2's provider and fingerprint both call so the engine
// build and the cache fingerprint never diverge. DisabledCategories (string
// names) are converted to the engine.Category type; the additive list fields map
// straight across. Scope and Inherited are carried for the API/SPA only and do
// not influence the engine's detector behaviour.
func (rc ResolvedConfig) PatternSet() engine.PatternSet {
	var disabled []types.Category
	if len(rc.DisabledCategories) > 0 {
		disabled = make([]types.Category, 0, len(rc.DisabledCategories))
		for _, c := range rc.DisabledCategories {
			disabled = append(disabled, types.Category(c))
		}
	}
	return engine.PatternSet{
		DisabledCategories:     disabled,
		AllowlistAdditions:     rc.Allowlist,
		ExtraFQDNTLDs:          rc.ExtraFQDNTLDs,
		ExtraNamespaceSuffixes: rc.ExtraNamespaceSuffixes,
	}
}

// strSet is a small insertion-order-agnostic string set producing a sorted,
// deduped slice — mirroring the engine merged* helpers' determinism discipline.
type strSet struct{ m map[string]struct{} }

func newStrSet() strSet { return strSet{m: map[string]struct{}{}} }

func (s strSet) addAll(vs []string) {
	for _, v := range vs {
		if v != "" {
			s.m[v] = struct{}{}
		}
	}
}

func (s strSet) sorted() []string {
	if len(s.m) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
