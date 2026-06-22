// Package mapcfg is the per-repo mapping-configuration service (Phase 17).
//
// It owns two concerns, both keyed on (tenant_id, repo_id):
//
//   - The persisted per-repo / org-default mapping Config (the mapping_config
//     table) and the 3-level inheritance merge that resolves a repo's EFFECTIVE
//     config (resolve.go) — repo override → org default → compiled engine
//     defaults. The "using org defaults" indicator (SC#1) is driven by repo-row
//     PRESENCE, not by comparing field values.
//   - The per-repo substitution Stats (the mapping_stats table), upserted once
//     per git operation with an atomic additive increment.
//
// SECURITY (the Phase-17 thesis): nothing in this package can delete a mapping
// row. Toggling a category off is a DETECT-TIME gate in the engine
// (engine.PatternSet.DisabledCategories) — the bijection store stays append-only
// so a previously-anonymized value still deanonymizes after its category is
// disabled. mapcfg only stores config + stats; it never touches the mappings
// bijection (which has no repo dimension — the per-tenant store view is shared).
package mapcfg

import "time"

// Config is the per-repo (or org-default) mapping configuration that serializes
// to the mapping_config.config JSONB column. A nil/zero Config means "no
// override expressed" — every field is additive on top of the engine defaults
// when resolved.
//
// The JSON keys are stable wire names; downstream waves (the API DTOs + the SPA)
// mirror them, so they must not be renamed without updating those consumers.
//
//   - DisabledCategories names the toggleable categories that are turned OFF for
//     this scope (engine category names: "fqdn", "ipv4", "namespace",
//     "hostname"). Empty/nil disables nothing.
//   - Scope is the anonymization scope hint (e.g. "internal-tlds-only"); it is
//     carried verbatim for the API/SPA and does not change the resolver's merge.
//   - Allowlist / ExtraFQDNTLDs / ExtraNamespaceSuffixes are additive operator
//     extensions that map straight onto the corresponding engine.PatternSet
//     fields when resolved.
type Config struct {
	DisabledCategories     []string `json:"disabled_categories,omitempty"`
	Scope                  string   `json:"scope,omitempty"`
	Allowlist              []string `json:"allowlist,omitempty"`
	ExtraFQDNTLDs          []string `json:"extra_fqdn_tlds,omitempty"`
	ExtraNamespaceSuffixes []string `json:"extra_namespace_suffixes,omitempty"`
}

// Stats mirrors a mapping_stats row: the total substitution count, the per-type
// counts (keyed by engine category name), and the last clone timestamp. As an
// UpsertStats DELTA argument the fields are the increments to apply; as a
// GetStats result they are the accumulated values.
type Stats struct {
	Total       int64            `json:"total"`
	Counts      map[string]int64 `json:"counts"`
	LastCloneAt *time.Time       `json:"last_clone_at,omitempty"`
}

// ResolvedConfig is the EFFECTIVE merged config the resolver returns (resolve.go).
// It is the single input the engine.PatternSet is built from for a repo.
//
// Inherited reports whether this repo is using the org defaults — it is true
// exactly when no per-repo override row exists (driven by row presence, D-02/SC#1),
// NOT by comparing the resolved fields to the defaults.
type ResolvedConfig struct {
	DisabledCategories     []string
	Scope                  string
	Allowlist              []string
	ExtraFQDNTLDs          []string
	ExtraNamespaceSuffixes []string

	// Inherited is true when the repo has no override row and is therefore
	// running on the org-default (or compiled engine) configuration (SC#1).
	Inherited bool
}
