// audit.go — the audit list + export endpoints (D-15/D-16/D-18).
//
// Both are admin-only (Decision 2: the server gate is authoritative — a member
// receives 403) and strictly tenant-scoped via p.Tenant.ID, so a caller can only
// ever read their own tenant's events (T-16-06: cross-tenant disclosure is
// structurally impossible — the handler never passes any tenant id but the
// caller's). handleListAudit returns a cursor-paged JSON page; handleExportAudit
// streams the same filtered view as formula-injection-sanitized CSV (D-16/SC#3,
// T-16-07) or valid JSON.
//
// When Deps.Audit is nil the endpoints fail open with an empty page (D-06) so a
// build without a Postgres audit store still serves a (vacuous) audit surface.
package api

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/zkarahacane/lethe/internal/audit"
)

// auditEventDTO is the wire representation of an audit event. The tenancy/audit
// domain types carry no JSON tags, so the API serializes through this explicit
// DTO with snake_case names. It carries detail (structured per-action extras)
// but NEVER a token, hash, credential, or any other secret — mirroring the
// "no secret on the wire" discipline of every other DTO in this package.
type auditEventDTO struct {
	ID        string           `json:"id"`
	TenantID  string           `json:"tenant_id"`
	Plane     string           `json:"plane"`
	Actor     string           `json:"actor"`
	Action    string           `json:"action"`
	Resource  string           `json:"resource"`
	Result    string           `json:"result"`
	Detail    *json.RawMessage `json:"detail"`
	CreatedAt time.Time        `json:"created_at"`
}

// toAuditEventDTO converts a domain event to its wire form. Detail is passed
// through as raw JSON (nil when the column was NULL), never re-parsed. Actor and
// resource are surfaced verbatim here (the store persisted what the writer
// already sanitized via sanitizeAuditText, D-04); the CSV export additionally
// re-scrubs them as defense-in-depth.
func toAuditEventDTO(e *audit.Event) auditEventDTO {
	dto := auditEventDTO{
		ID:        e.ID,
		TenantID:  e.TenantID,
		Plane:     string(e.Plane),
		Actor:     e.Actor,
		Action:    e.Action,
		Resource:  e.Resource,
		Result:    string(e.Result),
		CreatedAt: e.CreatedAt,
	}
	if len(e.Detail) > 0 {
		raw := json.RawMessage(e.Detail)
		dto.Detail = &raw
	}
	return dto
}

// parseAuditFilter builds an audit.Filter from the query params (D-15/D-18):
// actor / action / repo (-> Resource) are equality predicates; before / after are
// RFC3339 cursors; limit is an int (the store clamps it, so a bad/empty value is
// tolerated as the default). A malformed before/after time is a client error
// (returns a non-nil err for the handler to 400 on).
func parseAuditFilter(q url.Values) (audit.Filter, error) {
	f := audit.Filter{
		Actor:    q.Get("actor"),
		Action:   q.Get("action"),
		Resource: q.Get("repo"),
	}
	if raw := q.Get("before"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return audit.Filter{}, err
		}
		f.Before = &t
	}
	if raw := q.Get("after"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return audit.Filter{}, err
		}
		f.After = &t
	}
	if raw := q.Get("limit"); raw != "" {
		// A bad limit is non-fatal: the store clamps to [1, max] and ignores 0.
		if n, err := strconv.Atoi(raw); err == nil {
			f.Limit = n
		}
	}
	return f, nil
}

// listAuditEvents is the shared principal -> requireAdmin -> nil-guard -> filter
// -> tenant-scoped List pipeline used by both the JSON list and the export. It
// returns the DTO slice and ok=false (after writing the response) on any gate or
// error. A nil Audit service yields an empty slice (fail-open, D-06).
func (s *server) listAuditEvents(w http.ResponseWriter, r *http.Request) ([]auditEventDTO, bool) {
	p, ok := s.principal(w, r)
	if !ok {
		return nil, false
	}
	// Decision 2: the audit surface is admin-only and the server gate is
	// authoritative (a member must never read the org's audit trail).
	if !s.requireAdmin(w, p) {
		return nil, false
	}
	if s.deps.Audit == nil {
		// Fail-open: no audit store wired -> an empty page, never a 5xx (D-06).
		return []auditEventDTO{}, true
	}
	filter, err := parseAuditFilter(r.URL.Query())
	if err != nil {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "before/after must be RFC3339 timestamps")
		return nil, false
	}
	// Always scoped to the caller's tenant — the only tenant id ever passed to
	// List is p.Tenant.ID, so cross-tenant reads are structurally impossible.
	events, err := s.deps.Audit.List(r.Context(), p.Tenant.ID, filter)
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	out := make([]auditEventDTO, 0, len(events))
	for i := range events {
		out = append(out, toAuditEventDTO(&events[i]))
	}
	return out, true
}

// handleListAudit returns the caller-tenant's audit events as a cursor-paged JSON
// array, newest first (admin-only, tenant-scoped — D-15/D-18).
func (s *server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	out, ok := s.listAuditEvents(w, r)
	if !ok {
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, out)
}

// handleExportAudit streams the same filtered view as the list, as CSV
// (formula-injection-sanitized) or valid JSON (D-16). The CSV path writes its own
// text/csv header and an attachment disposition — it deliberately does NOT use
// writeJSON, which always sets application/json. An unrecognized format is 400.
func (s *server) handleExportAudit(w http.ResponseWriter, r *http.Request) {
	out, ok := s.listAuditEvents(w, r)
	if !ok {
		return
	}
	switch r.URL.Query().Get("format") {
	case "json":
		// Valid, parseable JSON array of the same view (D-16).
		writeJSON(w, s.deps.Logger, http.StatusOK, out)
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="audit.csv"`)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"created_at", "plane", "actor", "action", "resource", "result"})
		for _, e := range out {
			// Each free-text cell runs through BOTH sanitizers: sanitizeAuditText
			// (control bytes, log-injection — T-16-08) THEN sanitizeCSVField
			// (formula-injection prefix — T-16-07/SC#3). encoding/csv handles
			// comma/quote escaping on top.
			_ = cw.Write([]string{
				e.CreatedAt.Format(time.RFC3339),
				e.Plane,
				sanitizeCSVField(sanitizeAuditText(e.Actor)),
				sanitizeCSVField(sanitizeAuditText(e.Action)),
				sanitizeCSVField(sanitizeAuditText(e.Resource)),
				e.Result,
			})
		}
		cw.Flush()
		if err := cw.Error(); err != nil {
			s.deps.Logger.Printf("api: audit csv export flush failed: %v", err)
		}
	default:
		writeError(w, s.deps.Logger, http.StatusBadRequest, `format must be "csv" or "json"`)
	}
}
