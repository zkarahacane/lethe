// Package config defines the YAML-bound configuration types for the Lethe gateway.
// Parsed once at startup; immutable after Load returns.
//
// Layered configuration design (D-03 from 02-CONTEXT.md):
//   - global.yaml (maintained by org security team): custom detection patterns,
//     allowlist additions, forced real→fake overrides.
//   - <repo>.yaml (maintained per upstream by tech lead): project-local pattern
//     extensions, allowlist additions, forced overrides.
//   - Merge at gateway startup: global first, per-repo overlays on top.
//   - Forced overrides are written into the global bbolt mapping subject to the
//     bijection check (MAP-04).
//
// DET-05 deferral: AllowlistAdditions (and the rest of PatternConfig) is loaded
// and persisted in this Phase but NOT wired into the running engine detector.
// Phase 3 consumes Config.Global.Patterns.AllowlistAdditions to extend the
// engine's allowlist at gateway boot time.
//
// repos.yaml allowlist (D-05): unknown inbound paths return 404 (fail-closed).
// The Config.Repos field is the authoritative routing table for Phase 3 onwards.
package config

// ReposConfig is the top-level structure of repos.yaml.
// It maps inbound gateway paths to upstream URLs.
// D-05: fail-closed — unknown path returns 404.
type ReposConfig struct {
	Repos []RepoEntry `yaml:"repos"`
}

// RepoEntry maps one inbound gateway path to one upstream URL.
// Path is the URL-path suffix the gateway matches (e.g. "payments/api").
// Upstream is the HTTPS URL of the real Git repository.
type RepoEntry struct {
	Path     string `yaml:"path"`
	Upstream string `yaml:"upstream"`
}

// GlobalConfig is the top-level structure of global.yaml.
// Maintained by the org security team.
// D-03: merged first; per-repo overlays are merged on top.
type GlobalConfig struct {
	// Patterns holds optional extra detection knobs.
	// DET-05: persisted here; wired to the engine in Phase 3.
	Patterns PatternConfig `yaml:"patterns"`

	// Overrides maps real infrastructure values to their forced fake substitutes.
	// These are written into the global bbolt at startup (MAP-04 / D-03).
	// Key: real value (e.g. "payment-service-prod").
	// Value: forced fake (e.g. "azure-cascade-staging").
	Overrides map[string]string `yaml:"overrides"`
}

// PatternConfig holds optional extra detection knobs that extend the four
// built-in detectors (FQDN, IPv4, K8s namespace, hostname).
// DET-05 deferral: Phase 2 parses and persists these fields; Phase 3 wires
// them into the running engine detector.
type PatternConfig struct {
	// ExtraFQDNTLDs adds TLD suffixes beyond .internal/.local/.corp/.lan/.priv.
	// Example: [".myco", ".internal-dc2"]
	ExtraFQDNTLDs []string `yaml:"extra_fqdn_tlds"`

	// AllowlistAdditions adds patterns that must never be anonymized.
	// Example: ["ci.mycompany.com"]
	AllowlistAdditions []string `yaml:"allowlist_additions"`

	// ExtraNamespaceSuffixes adds environment suffixes beyond the built-in set.
	// Example: ["-perf", "-loadtest"]
	ExtraNamespaceSuffixes []string `yaml:"extra_namespace_suffixes"`

	// CustomTerms is the operator-supplied list of literal words to mask
	// everywhere they appear (word-boundary, case-insensitive). Each term folds
	// through mergePatterns into engine.PatternSet.CustomTerms and is masked via
	// the CategoryTerm detector, keyed on the exact matched substring so the
	// reverse pass round-trips byte-for-byte (D-06). Example: ["prometheus", "acme"]
	CustomTerms []string `yaml:"custom_terms"`
}

// RepoOverlay represents one per-repo <slug>.yaml file.
// Shape mirrors GlobalConfig (PatternConfig + Overrides) so the merge logic
// is uniform. D-03: overlay fields are merged on top of global at startup.
// Slug = strings.ReplaceAll(RepoEntry.Path, "/", "-").
type RepoOverlay struct {
	// Patterns holds per-repo extra detection knobs.
	// DET-05 deferral: parsed and stored; Phase 3 wires to the engine.
	Patterns PatternConfig `yaml:"patterns"`

	// Overrides maps real values to forced fakes for this specific repo.
	// Written into the global bbolt at startup (MAP-04 / D-03).
	Overrides map[string]string `yaml:"overrides"`
}

// Config is the merged result of all configuration files, ready for gateway use.
// Produced by LoadAndInject; immutable after it returns.
//
// Global holds the merged GlobalConfig (from global.yaml).
// Repos holds the parsed ReposConfig (from repos.yaml).
// Overlays maps each repo path to its per-repo overlay (from repos/<slug>.yaml).
// Phase 3 consumes Overlays to apply per-repo pattern extensions at request time.
type Config struct {
	Global   GlobalConfig
	Repos    ReposConfig
	Overlays map[string]RepoOverlay
}
