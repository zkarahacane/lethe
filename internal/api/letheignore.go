// letheignore.go — the per-repo "letheignore" management surface: the persisted
// set of glob patterns the mapping-suggestion (inspect) pipeline SKIPS during
// analysis (vendored deps, lockfiles, Dockerfiles, generated code).
//
// Two admin-gated, tenant-scoped handlers, mirroring the mapping-config pair
// (handleGet/SetRepoMappingConfig — same RBAC, scoping, and audit discipline):
//
//   - handleGetLetheignore GET /repos/{id}/letheignore
//     Returns the repo's sorted analysis-purpose pattern set. Empty → [].
//
//   - handleSetLetheignore PUT /repos/{id}/letheignore
//     PUT-REPLACE: the body's `patterns` array becomes the new COMPLETE set.
//     Admin-only, tenant-scoped, blocked for a suspended org, input-validated
//     (count + per-pattern length caps, control-char rejection), and audited
//     ("letheignore.updated") on success. Echoes the saved set back.
//
// v1 only ever reads/writes purpose='analysis' (letheignore.PurposeAnalysis); the
// purpose column exists for future extension but is never exposed on the wire.
//
// The IgnoreService seam is OPTIONAL on Deps (nil-tolerant like Audit / Mapping /
// Suggest): a nil service fails the two endpoints CLEANLY with 503, never a panic.
package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/letheignore"
)

// IgnoreService is the consumer-defined seam between the API and the per-repo
// letheignore store (the repo_ignore_rules table). *letheignore.Store satisfies
// it. Defining it HERE keeps internal/api buildable standalone — the api package
// never imports the gateway wiring, only this consumer interface plus the
// letheignore value constants it already consumes.
//
// Both methods are keyed on (tenantID, repoID, purpose). v1 always passes
// purpose=letheignore.PurposeAnalysis. ListPatterns returns the SORTED set (empty
// → empty slice, never nil); ReplacePatterns makes the set EXACTLY the cleaned
// input (PUT-replace semantics, dedupe + trim + drop-empties inside a tx).
//
// Like the other optional seams, a nil IgnoreService on Deps makes the two
// letheignore endpoints fail CLEANLY with 503, and the suggest handler defaults
// to no ignore globs — never a panic.
type IgnoreService interface {
	ListPatterns(ctx context.Context, tenantID, repoID, purpose string) ([]string, error)
	ReplacePatterns(ctx context.Context, tenantID, repoID, purpose string, patterns []string) error
}

// letheignoreDTO is the wire body of GET/PUT /repos/{id}/letheignore. The list is
// normalized to non-nil so the JSON carries [] rather than null. On PUT it is the
// new COMPLETE set (PUT-replace); on GET/PUT-response it is the saved, sorted set.
type letheignoreDTO struct {
	Patterns []string `json:"patterns"`
}

// requireIgnoreService is the nil-guard for the OPTIONAL letheignore seam,
// mirroring requireMappingService / requireSuggestService. When Deps.Ignore is
// nil the letheignore plane is not wired into this build, so the endpoint fails
// CLEANLY with 503 (never a panic). It is called AFTER the auth + admin gates so
// an unauthenticated/non-admin caller still gets 401/403.
func (s *server) requireIgnoreService(w http.ResponseWriter) bool {
	if s.deps.Ignore == nil {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "letheignore service is not configured")
		return false
	}
	return true
}

// handleGetLetheignore returns the repo's analysis-purpose ignore patterns,
// sorted. Admin-only (requireAdmin before the data fetch) and tenant-scoped
// (loadRepoScoped → 404 cross-tenant). Empty → {"patterns":[]}.
func (s *server) handleGetLetheignore(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireIgnoreService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	patterns, err := s.deps.Ignore.ListPatterns(r.Context(), p.Tenant.ID, repo.ID, letheignore.PurposeAnalysis)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, letheignoreDTO{Patterns: nonNilStrings(patterns)})
}

// handleSetLetheignore replaces the repo's analysis-purpose ignore patterns
// (PUT-replace: the body is the new complete set). Guard order: principal →
// requireAdmin → requireActiveTenant (suspended-org write → 403) →
// requireIgnoreService → loadRepoScoped (404 cross-tenant). The decoded patterns
// are validated (count cap, per-pattern length cap, control-char rejection)
// BEFORE any write. On success it records letheignore.updated to the audit store
// (fail-open) and echoes the saved, sorted set back.
func (s *server) handleSetLetheignore(w http.ResponseWriter, r *http.Request) {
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
	if !s.requireIgnoreService(w) {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	var req letheignoreDTO
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if !s.validateIgnorePatterns(w, req.Patterns) {
		return
	}
	if err := s.deps.Ignore.ReplacePatterns(r.Context(), p.Tenant.ID, repo.ID, letheignore.PurposeAnalysis, req.Patterns); err != nil {
		s.fail(w, err)
		return
	}
	s.recordAudit(r.Context(), p, "letheignore.updated", repo.ID, audit.ResultOK)
	// Re-read so the response reflects exactly what was persisted (cleaned + sorted).
	saved, err := s.deps.Ignore.ListPatterns(r.Context(), p.Tenant.ID, repo.ID, letheignore.PurposeAnalysis)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, letheignoreDTO{Patterns: nonNilStrings(saved)})
}

// validateIgnorePatterns enforces the input bounds BEFORE any DB write: at most
// letheignore.MaxPatterns entries, each at most letheignore.MaxPatternLen bytes,
// and no control characters (the store/inspect treat patterns as opaque globs, so
// a control byte is never a legitimate glob and could be a log-injection or
// path-traversal attempt). It writes a 400 and returns false on the first
// violation. Empty/blank entries are tolerated here — the store trims and drops
// them — so a client may submit a trailing blank without a 400.
func (s *server) validateIgnorePatterns(w http.ResponseWriter, patterns []string) bool {
	if len(patterns) > letheignore.MaxPatterns {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "too many patterns")
		return false
	}
	for _, p := range patterns {
		if len(p) > letheignore.MaxPatternLen {
			writeError(w, s.deps.Logger, http.StatusBadRequest, "pattern exceeds maximum length")
			return false
		}
		if hasControlChar(p) {
			writeError(w, s.deps.Logger, http.StatusBadRequest, "pattern contains control characters")
			return false
		}
	}
	return true
}

// hasControlChar reports whether s contains any ASCII control byte (incl. NUL,
// newline, tab, carriage return). Glob patterns are single-line printable text;
// any control byte is rejected as malformed.
func hasControlChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) >= 0
}

// loadIgnoreGlobs returns the repo's analysis-purpose ignore patterns for the
// suggest run, or nil when the letheignore seam is not wired or the lookup fails.
// It is INTENTIONALLY fail-open: the ignore list is a noise-reduction convenience
// for the suggest scan, never a correctness dependency, so a nil service or a DB
// hiccup degrades to a full scan (no globs) rather than failing the suggest. The
// patterns carry no secret; a lookup error is logged (value-free) and swallowed.
func (s *server) loadIgnoreGlobs(ctx context.Context, tenantID, repoID string) []string {
	if s.deps.Ignore == nil {
		return nil
	}
	globs, err := s.deps.Ignore.ListPatterns(ctx, tenantID, repoID, letheignore.PurposeAnalysis)
	if err != nil {
		s.deps.Logger.Printf("api: letheignore load failed (suggest runs with no globs): %v", err)
		return nil
	}
	return globs
}
