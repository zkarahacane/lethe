// mapping.go — the Phase-17 management-plane mapping surface (D-02/D-07/D-08/D-09).
//
// Seven handlers, all admin-gated (requireAdmin runs immediately after principal,
// BEFORE any data fetch — a member never reaches an original):
//
//   - handleListMappings         GET    /repos/{id}/mappings              (D-07)
//   - handleRevealMapping        POST   /repos/{id}/mappings/{entryId}/reveal (D-08)
//   - handleMappingPreview       POST   /repos/{id}/mapping/preview       (D-09)
//   - handleGetRepoMappingConfig GET    /repos/{id}/mapping/config        (D-02)
//   - handleSetRepoMappingConfig PUT    /repos/{id}/mapping/config        (MAPCFG-02)
//   - handleGetOrgDefaults       GET    /mapping/defaults                 (MAPCFG-01)
//   - handleSetOrgDefaults       PUT    /mapping/defaults                 (MAPCFG-01)
//
// SECURITY — the anonymization thesis is enforced at the TYPE level:
// mappingEntryDTO carries NO original field. The masked list renders "••••••••"
// for every entry and the wire object can never carry a real value (UI-15/D-07,
// the same DTO-omission discipline as tokenDTO omitting TokenHash). The ONLY type
// that carries one original is revealMappingResponse, returned by the admin-only
// reveal endpoint, which additionally records mapping.reveal to the audit store
// (fail-open, D-08). The dry-run preview path masks originals too — it never emits
// a real value — and runs over a THROWAWAY engine so the production bijection is
// never written (no Put, SC#5).
package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/inspect"
	"github.com/zkarahacane/lethe/internal/mapcfg"
	"github.com/zkarahacane/lethe/internal/types"
)

// maskedValue is the fixed placeholder the masked list (and every preview match)
// shows in place of a real original. It is a constant so the "the wire never
// carries an original" guarantee is a single, greppable token.
const maskedValue = "••••••••"

// toggleableCategories is the set of infrastructure categories an operator may
// disable per-repo / org-wide (the four structured detectors; CategoryTerm is not
// user-toggleable). It gates handleSet* validation so an unknown category name is
// a 400 rather than a silently-ignored no-op.
var toggleableCategories = map[string]bool{
	string(types.CategoryFQDN):      true,
	string(types.CategoryIPv4):      true,
	string(types.CategoryNamespace): true,
	string(types.CategoryHostname):  true,
}

// ---------------------------------------------------------------------------
// DTOs
// ---------------------------------------------------------------------------

// mappingEntryDTO is the masked wire representation of one bijection entry.
//
// SECURITY (UI-15/D-07): it DELIBERATELY OMITS the original — the wire object
// NEVER carries it, exactly as tokenDTO omits TokenHash and repoDTO omits the
// credential. Masked is always maskedValue; the real value is reachable only
// through the admin-only reveal endpoint (revealMappingResponse). ID is the
// entry's Fake value: it is globally unique (the mappings UNIQUE(fake)
// constraint), stable, and non-sensitive, so it needs no schema change and the
// reveal endpoint resolves it via GetReverse.
type mappingEntryDTO struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Fake     string `json:"fake"`
	Masked   string `json:"masked"`
}

// revealMappingResponse is the ONLY type that carries a real original. It is
// returned exclusively by the admin-only reveal endpoint, whose handler records
// mapping.reveal to the audit store on success (D-08).
type revealMappingResponse struct {
	Original string `json:"original"`
}

// mappingConfigDTO mirrors mapcfg.Config plus the resolved/effective inheritance
// view. It is the body of GET/PUT mapping/config and GET/PUT mapping/defaults.
//
// On GET it carries the EFFECTIVE (resolved) config — the 3-level merge of repo
// override → org default → engine defaults — and Inherited reports whether this
// repo is running on the org defaults (driven by repo-row PRESENCE, not a field
// compare; D-02/SC#1). On PUT it is decoded as the config to persist; Inherited is
// ignored on the write path (it is a read-only computed indicator).
type mappingConfigDTO struct {
	DisabledCategories     []string `json:"disabled_categories"`
	Scope                  string   `json:"scope"`
	Allowlist              []string `json:"allowlist"`
	ExtraFQDNTLDs          []string `json:"extra_fqdn_tlds"`
	ExtraNamespaceSuffixes []string `json:"extra_namespace_suffixes"`
	// Inherited is true when the repo has no override row and is running on the
	// org-default (or compiled engine) configuration (SC#1). Read-only: it is set
	// by the GET handler and ignored on PUT.
	Inherited bool `json:"inherited"`
}

// toConfigDTO renders a resolved config as the effective wire view. The list
// fields are normalized to non-nil so the JSON carries [] rather than null.
func toConfigDTO(rc mapcfg.ResolvedConfig) mappingConfigDTO {
	return mappingConfigDTO{
		DisabledCategories:     nonNilStrings(rc.DisabledCategories),
		Scope:                  rc.Scope,
		Allowlist:              nonNilStrings(rc.Allowlist),
		ExtraFQDNTLDs:          nonNilStrings(rc.ExtraFQDNTLDs),
		ExtraNamespaceSuffixes: nonNilStrings(rc.ExtraNamespaceSuffixes),
		Inherited:              rc.Inherited,
	}
}

// toConfig maps a decoded DTO onto the mapcfg.Config persisted value. Inherited is
// intentionally dropped — it is a read-only computed indicator, never stored.
func (d mappingConfigDTO) toConfig() mapcfg.Config {
	return mapcfg.Config{
		DisabledCategories:     d.DisabledCategories,
		Scope:                  d.Scope,
		Allowlist:              d.Allowlist,
		ExtraFQDNTLDs:          d.ExtraFQDNTLDs,
		ExtraNamespaceSuffixes: d.ExtraNamespaceSuffixes,
	}
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// validateDisabledCategories rejects any disabled-category name outside the four
// toggleable detectors, writing a 400 and returning false on the first bad value.
func (s *server) validateDisabledCategories(w http.ResponseWriter, cats []string) bool {
	for _, c := range cats {
		if !toggleableCategories[c] {
			writeError(w, s.deps.Logger, http.StatusBadRequest,
				`disabled_categories may only contain "fqdn", "ipv4", "namespace", or "hostname"`)
			return false
		}
	}
	return true
}

// requireMappingService is the nil-guard for the OPTIONAL mapping seam. When
// Deps.MappingConfig is nil the mapping plane is not wired into this build, so the
// endpoint fails CLEANLY with 503 (never a panic). It is called AFTER the auth +
// admin gates so an unauthenticated/non-admin caller still gets 401/403.
func (s *server) requireMappingService(w http.ResponseWriter) bool {
	if s.deps.MappingConfig == nil {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "mapping service is not configured")
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Masked list + reveal (D-07/D-08)
// ---------------------------------------------------------------------------

// handleListMappings returns the caller-repo's bijection entries with every
// original MASKED (D-07/UI-15). Admin-only (requireAdmin runs before the data
// fetch, the audit-list precedent) and tenant-scoped (loadRepoScoped → 404
// cross-tenant). The handler NEVER copies Entry.Original into the response — each
// entry becomes a mappingEntryDTO whose Masked is the fixed placeholder, so the
// wire body structurally cannot leak a real value. Empty → [].
func (s *server) handleListMappings(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireMappingService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	entries, err := s.deps.MappingConfig.ListEntries(r.Context(), p.Tenant.ID, repo.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]mappingEntryDTO, 0, len(entries))
	for _, e := range entries {
		out = append(out, mappingEntryDTO{
			ID:       e.Fake,
			Category: string(e.Category),
			Fake:     e.Fake,
			Masked:   maskedValue,
			// NOTE: e.Original is deliberately NOT copied here. The wire object has
			// no original field and this handler never reads the real value.
		})
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, out)
}

// handleRevealMapping resolves ONE fake back to its original (the admin-only
// reveal, D-08). Guard order: principal → requireAdmin → loadRepoScoped (404
// cross-tenant) — a member never reaches the data fetch. On success it records
// mapping.reveal to the audit store (fail-open: an audit outage never blocks the
// response) and returns the single original in revealMappingResponse, the only
// type carrying a real value.
func (s *server) handleRevealMapping(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireMappingService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	// {entryId} is the fake value (the list's stable, non-sensitive id).
	fake := r.PathValue("entryId")
	original, found, err := s.deps.MappingConfig.RevealEntry(r.Context(), p.Tenant.ID, repo.ID, fake)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !found {
		s.notFound(w)
		return
	}
	// Record the reveal BEFORE returning — fail-open so an audit-store outage never
	// blocks the response, but every successful reveal attempts the record (D-08).
	s.recordAudit(r.Context(), p, "mapping.reveal", repo.ID+"/"+fake, audit.ResultOK)
	writeJSON(w, s.deps.Logger, http.StatusOK, revealMappingResponse{Original: original})
}

// ---------------------------------------------------------------------------
// Per-repo config + org defaults (D-02 / MAPCFG-01 / MAPCFG-02)
// ---------------------------------------------------------------------------

// resolveRepoConfig fetches the repo override row + the org-default row and folds
// them into the effective ResolvedConfig (D-02). Inherited is driven by repo-row
// PRESENCE. Both fetches are tolerant of a missing row (found=false → nil *Config),
// which mapcfg.Resolve treats as "no override at that level".
func (s *server) resolveRepoConfig(w http.ResponseWriter, r *http.Request, p *auth.Principal, repoID string) (mapcfg.ResolvedConfig, bool) {
	repoRow, _, err := s.deps.MappingConfig.GetConfig(r.Context(), p.Tenant.ID, &repoID)
	if err != nil {
		s.fail(w, err)
		return mapcfg.ResolvedConfig{}, false
	}
	orgRow, _, err := s.deps.MappingConfig.GetConfig(r.Context(), p.Tenant.ID, nil)
	if err != nil {
		s.fail(w, err)
		return mapcfg.ResolvedConfig{}, false
	}
	return mapcfg.Resolve(repoRow, orgRow), true
}

// handleGetRepoMappingConfig returns the repo's EFFECTIVE mapping config (D-02).
// Admin-only, tenant-scoped. Inherited=true means the repo has no override row and
// is running on the org defaults (the "using org defaults" indicator, SC#1).
func (s *server) handleGetRepoMappingConfig(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireMappingService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	resolved, ok := s.resolveRepoConfig(w, r, p, repo.ID)
	if !ok {
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, toConfigDTO(resolved))
}

// handleSetRepoMappingConfig persists a per-repo mapping-config override
// (MAPCFG-02). Guard order: principal → requireAdmin → requireActiveTenant
// (suspended-org write → 403) → loadRepoScoped (404 cross-tenant). The decoded
// disabled_categories must be within the four toggleable detectors. On success the
// repo's GET reports inherited=false. Echoes the effective config back.
func (s *server) handleSetRepoMappingConfig(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	if !s.requireMappingService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	var req mappingConfigDTO
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if !s.validateDisabledCategories(w, req.DisabledCategories) {
		return
	}
	repoID := repo.ID
	if err := s.deps.MappingConfig.UpsertConfig(r.Context(), p.Tenant.ID, &repoID, req.toConfig()); err != nil {
		s.fail(w, err)
		return
	}
	s.recordAudit(r.Context(), p, "mapping.config.updated", repo.ID, audit.ResultOK)
	// Re-resolve so the response reflects the new effective config (inherited now
	// false — the override row exists).
	resolved, ok := s.resolveRepoConfig(w, r, p, repo.ID)
	if !ok {
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, toConfigDTO(resolved))
}

// handleGetOrgDefaults returns the org-default mapping config (MAPCFG-01). Same
// admin-gate as the repo config but WITHOUT loadRepoScoped (org-level, repoID=nil).
// When no org-default row exists it returns the compiled engine defaults (every
// list empty) with inherited=true.
func (s *server) handleGetOrgDefaults(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireMappingService(w) {
		return
	}
	orgRow, found, err := s.deps.MappingConfig.GetConfig(r.Context(), p.Tenant.ID, nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	// Resolve with no repo row: the result is the org defaults (or compiled engine
	// defaults when absent). Inherited reflects org-row presence here — true when no
	// org-default row exists yet.
	resolved := mapcfg.Resolve(nil, orgRow)
	resolved.Inherited = !found
	writeJSON(w, s.deps.Logger, http.StatusOK, toConfigDTO(resolved))
}

// handleSetOrgDefaults persists the org-default mapping config (MAPCFG-01). Guard
// order: principal → requireAdmin → requireActiveTenant (suspended-org write →
// 403). org-level, so no loadRepoScoped. Echoes the effective org config back.
func (s *server) handleSetOrgDefaults(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	if !s.requireMappingService(w) {
		return
	}
	var req mappingConfigDTO
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if !s.validateDisabledCategories(w, req.DisabledCategories) {
		return
	}
	if err := s.deps.MappingConfig.UpsertConfig(r.Context(), p.Tenant.ID, nil, req.toConfig()); err != nil {
		s.fail(w, err)
		return
	}
	s.recordAudit(r.Context(), p, "mapping.defaults.updated", p.Tenant.ID, audit.ResultOK)
	orgRow, found, err := s.deps.MappingConfig.GetConfig(r.Context(), p.Tenant.ID, nil)
	if err != nil {
		s.fail(w, err)
		return
	}
	resolved := mapcfg.Resolve(nil, orgRow)
	resolved.Inherited = !found
	writeJSON(w, s.deps.Logger, http.StatusOK, toConfigDTO(resolved))
}

// ---------------------------------------------------------------------------
// Dry-run preview (D-09 / SC#5)
// ---------------------------------------------------------------------------

// previewMaxLines is the dry-run snippet line cap. A snippet with MORE than this
// many lines is rejected with 413 BEFORE any anonymization runs (the gate-before-
// work discipline mirroring decodeJSON's MaxBytesReader pre-gate). The body cap
// (decodeJSON's MaxBytesReader) bounds bytes; this bounds lines — together they
// keep an adversarial snippet from consuming unbounded CPU/memory (T-17-11).
const previewMaxLines = 50

type mappingPreviewRequest struct {
	Snippet string `json:"snippet"`
}

type mappingPreviewResponse struct {
	Anonymized string         `json:"anonymized"`
	Matches    []previewMatch `json:"matches"`
}

// previewMatch is one detected identifier in the dry-run. OriginalMasked is ALWAYS
// maskedValue — the real original never appears on the preview path (the preview
// is advisory; the reveal endpoint is the only place an original is returned).
// Anonymized is the throwaway fake. Allowlisted reports whether the value was
// passed through by the allowlist/import-path filter (true) rather than substituted
// (false). A substituted value is allowlisted=false.
type previewMatch struct {
	Type           string `json:"type"`
	OriginalMasked string `json:"original_masked"`
	Anonymized     string `json:"anonymized"`
	Allowlisted    bool   `json:"allowlisted"`
}

// handleMappingPreview runs a stateless dry-run over a THROWAWAY engine (D-09).
//
// Guard order: principal → requireAdmin → loadRepoScoped (404 cross-tenant).
//
// PRE-GATE (SC#5/D-09 — BEFORE any processing): after decoding the body, the only
// work performed is counting the snippet's lines. A snippet with > previewMaxLines
// lines returns 413 immediately — no Detect, no generation, no Put. This is the
// gate-before-work order the test asserts (the production store is untouched on the
// 413 path).
//
// STATELESS PASS (D-09 — NO Put on the production bijection): the repo's effective
// PatternSet is resolved (GetConfig repo + org → Resolve → PatternSet) and a
// THROWAWAY engine is built over an in-memory, non-persisting store. Anonymize runs
// on the throwaway engine, so every fake is minted into the THROWAWAY store and the
// production per-tenant store is NEVER written. Detect (which touches no store)
// supplies the match set; the matches are masked. The throwaway store is discarded
// when the request returns.
func (s *server) handleMappingPreview(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireMappingService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	var req mappingPreviewRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}

	// PRE-GATE: the ONLY work before the gate fires is the line count. A snippet
	// over the cap is rejected with 413 here, before any Detect/Anonymize runs.
	if countLines(req.Snippet) > previewMaxLines {
		writeError(w, s.deps.Logger, http.StatusRequestEntityTooLarge, "snippet exceeds 50 lines")
		return
	}

	// Resolve the repo's effective PatternSet (3-level merge → engine.PatternSet).
	resolved, ok := s.resolveRepoConfig(w, r, p, repo.ID)
	if !ok {
		return
	}
	patternSet := resolved.PatternSet()

	// Build a THROWAWAY engine over a non-persisting in-memory store. The secret is
	// the per-tenant derivation of the master (so the illustrative fakes agree with
	// the gateway) when MappingPreviewSecret is threaded; otherwise a fixed
	// throwaway secret keeps the preview deterministic. EITHER way the store is
	// in-memory and discarded after this request — the production bijection is never
	// touched (SC#5/T-17-12).
	secret := s.previewSecret(p.Tenant.ID)
	throwaway := newMemStore()
	eng, err := engine.NewWithPatterns(secret, throwaway, patternSet)
	if err != nil {
		// A malformed PatternSet is the only NewWithPatterns failure; surface it as
		// a 500 (it is server-side config, not client input). The throwaway store is
		// untouched.
		s.fail(w, err)
		return
	}

	content := []byte(req.Snippet)
	// Detect supplies the surviving match set (post allowlist/import-path filter);
	// it touches no store. Every surviving match is a value the engine WOULD
	// substitute IF frozen, so allowlisted=false for it (an allowlisted/dropped
	// value never appears in the Detect set).
	occ, err := eng.Detect(content)
	if err != nil {
		s.fail(w, err)
		return
	}
	// Phase 26 ("the vanne") + Phase 27 (D-02 / API-01): Anonymize is a pure
	// store-driven sweep and no longer mints per detected span. To preview the
	// anonymization EFFECT FAITHFULLY, seed the THROWAWAY store (never the
	// production one) with the SAME decomposed rows a freeze would write — the
	// compound row PLUS the gated bare org-root rows derived by inspect.PreviewRows
	// — then run the store-driven Anonymize over that seeded table. Driving the
	// preview from the freeze-shape rows (not a single Detect span) makes the
	// preview show what the next clone actually produces: a compound org identifier
	// is pseudonymized in EVERY segment (preview == clone, T-27-08 mitigation).
	// api/ is NOT a hot-path package (TestNoHotPathImport guards gateway/cache/
	// pipeline only), so importing inspect here is permitted; the decomposition
	// stays off the clone path.
	for _, o := range occ {
		rows, rErr := inspect.PreviewRows(eng, o.Value, o.Category)
		if rErr != nil {
			s.fail(w, fmt.Errorf("api: preview rows: %w", rErr))
			return
		}
		for original, fake := range rows {
			if pErr := throwaway.Put(original, fake, o.Category); pErr != nil {
				s.fail(w, fmt.Errorf("api: preview seed: %w", pErr))
				return
			}
		}
	}
	anonBytes, err := eng.Anonymize(content)
	if err != nil {
		s.fail(w, err)
		return
	}

	matches := make([]previewMatch, 0, len(occ))
	for _, o := range occ {
		// Resolve the fake for this original from the throwaway store (seeded above
		// from the freeze-shape rows). A miss is defensive — fall back to empty
		// rather than leak. The match reports the compound row's fake (the value's
		// own row); the bare rows additionally clean concatenated/URL forms in the
		// anonymized body.
		fake, _, _ := throwaway.Get(o.Value)
		matches = append(matches, previewMatch{
			Type:           string(o.Category),
			OriginalMasked: maskedValue,
			Anonymized:     fake,
			Allowlisted:    false, // a surviving (substituted) match is never allowlisted
		})
	}

	writeJSON(w, s.deps.Logger, http.StatusOK, mappingPreviewResponse{
		Anonymized: string(anonBytes),
		Matches:    matches,
	})
}

// previewSecret returns the secret for the throwaway preview engine: the
// per-tenant derivation of the threaded master when present, else a fixed
// throwaway secret. It NEVER touches or logs the production secret beyond the
// derivation; the derived bytes seed only the discarded preview engine.
func (s *server) previewSecret(tenantID string) []byte {
	if len(s.deps.MappingPreviewSecret) > 0 {
		if derived, err := engine.DeriveTenantSecret(s.deps.MappingPreviewSecret, tenantID); err == nil {
			return derived
		}
		// Derivation failure is non-fatal for an advisory preview: fall through to
		// the fixed throwaway secret so the dry-run still works (no persistence).
	}
	return []byte("lethe-preview-throwaway-secret")
}

// countLines counts the number of lines in s. An empty string is 0 lines; a
// non-empty string has (number of '\n') + 1 lines unless it ends in a newline.
// The exact convention only matters at the 50/51 boundary the gate enforces; we
// use a simple newline count + 1 for any non-empty content, which makes a snippet
// of N newline-separated lines report N (the common editor convention).
func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	// A trailing newline does not add an empty final line for the purpose of the
	// gate (so exactly 50 newline-terminated lines == 50, not 51).
	if strings.HasSuffix(s, "\n") {
		return n
	}
	return n + 1
}

// ---------------------------------------------------------------------------
// Throwaway in-memory store (dry-run only — NEVER persisted)
// ---------------------------------------------------------------------------

// memStore is a tiny, non-persisting engine.Store used ONLY by the dry-run
// preview. It satisfies engine.Store so a throwaway engine can mint fakes without
// touching the production per-tenant bijection. It is constructed per preview
// request and discarded when the request returns — it has no disk, no Close cost,
// and no cross-request state (SC#5/T-17-12). It is deliberately NOT exported.
type memStore struct {
	fwd map[string]types.Entry // original -> entry
	rev map[string]string      // fake -> original
}

func newMemStore() *memStore {
	return &memStore{fwd: map[string]types.Entry{}, rev: map[string]string{}}
}

func (m *memStore) Get(original string) (string, bool, error) {
	e, ok := m.fwd[original]
	if !ok {
		return "", false, nil
	}
	return e.Fake, true, nil
}

func (m *memStore) GetReverse(fake string) (string, bool, error) {
	original, ok := m.rev[fake]
	return original, ok, nil
}

func (m *memStore) Put(original, fake string, category types.Category) error {
	m.fwd[original] = types.Entry{Original: original, Fake: fake, Category: category}
	m.rev[fake] = original
	return nil
}

func (m *memStore) List() ([]types.Entry, error) {
	out := make([]types.Entry, 0, len(m.fwd))
	for _, e := range m.fwd {
		out = append(out, e)
	}
	return out, nil
}

func (m *memStore) Export() (map[string]types.Entry, error) {
	out := make(map[string]types.Entry, len(m.fwd))
	for k, v := range m.fwd {
		out[k] = v
	}
	return out, nil
}

func (m *memStore) Close() error { return nil }
