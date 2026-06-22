// store.go — Postgres-backed data-access layer for the audit store.
//
// AuditRepo wraps a shared *pgxpool.Pool and exposes context-aware Record /
// List / Purge over the audit_events table, in the same style as
// internal/tenancy/store.go: every method takes a context.Context, scopes it to
// opTimeout, and wraps errors "audit: %w". The pool is owned by the caller (the
// migrator runs db.Migrate against it); this repo never opens or closes it.
//
// The store NEVER logs Detail, Actor, or any field — it only persists and
// returns. Free-text control-byte sanitization (D-04) is applied by the WRITERS
// (api/gateway) before they call Record; the store is not the injection surface.
package audit

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// opTimeout is the per-call context budget for every data-access method. Mirror
// of internal/tenancy.opTimeout: an audit insert or an indexed cursor page
// completes in milliseconds; a multi-second stall should fail fast rather than
// back up the request that emitted the event.
const opTimeout = 5 * time.Second

// List page-size clamps (D-18): a non-positive or over-large Limit is coerced
// into [1, maxListLimit] with defaultListLimit as the fallback, so an unbounded
// scan can never be requested (T-16-04).
const (
	defaultListLimit = 50
	maxListLimit     = 200
)

// withTimeout derives an opTimeout-bounded child of ctx. Callers defer cancel.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, opTimeout)
}

// AuditRepo is the data-access layer over the audit_events table.
type AuditRepo struct{ pool *pgxpool.Pool }

// NewAuditRepo wraps pool. The pool must already be migrated (0005 applied).
func NewAuditRepo(pool *pgxpool.Pool) *AuditRepo { return &AuditRepo{pool: pool} }

// Record persists one audit Event. The id is generated when e.ID is empty
// (mirroring tenancy.newID). Detail is written verbatim into the JSONB column
// (nil -> SQL NULL). The caller is responsible for having sanitized any
// free-text fields (D-04); Record does not mutate them.
func (r *AuditRepo) Record(ctx context.Context, e Event) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if e.ID == "" {
		e.ID = newID()
	}
	_, err := r.pool.Exec(ctx,
		`INSERT INTO audit_events (id, tenant_id, plane, actor, action, resource, result, detail)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		e.ID, e.TenantID, string(e.Plane), e.Actor, e.Action, e.Resource, string(e.Result), e.Detail,
	)
	if err != nil {
		return fmt.Errorf("audit: record %q: %w", e.Action, err)
	}
	return nil
}

// List returns a tenant-scoped, newest-first page of audit events honoring the
// optional filters and the D-18 created_at cursor:
//
//   - WHERE tenant_id = $1 always scopes to the caller's tenant (T-16-01: tenant
//     A can never read tenant B's events — proven by a mandatory test).
//   - f.Before (the cursor) keeps only rows strictly older than it, so paging is
//     stable as new events arrive (cursor, not offset).
//   - f.After bounds the range from below (created_at >= after).
//   - f.Actor / f.Action / f.Resource add equality predicates when non-empty.
//   - f.Limit is clamped to [1, maxListLimit] (default 50) so the scan is bounded.
//
// The query is built with positional placeholders appended in lockstep with the
// args slice; only the closed set of internal column literals is interpolated —
// never any caller value.
func (r *AuditRepo) List(ctx context.Context, tenantID string, f Filter) ([]Event, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	limit := f.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}

	// $1 is always the tenant scope; further predicates append positionally.
	args := []any{tenantID}
	where := "tenant_id = $1"
	addPred := func(clause string, val any) {
		args = append(args, val)
		where += fmt.Sprintf(" AND %s$%d", clause, len(args))
	}
	if f.Before != nil {
		addPred("created_at < ", *f.Before)
	}
	if f.After != nil {
		addPred("created_at >= ", *f.After)
	}
	if f.Actor != "" {
		addPred("actor = ", f.Actor)
	}
	if f.Action != "" {
		addPred("action = ", f.Action)
	}
	if f.Resource != "" {
		addPred("resource = ", f.Resource)
	}
	args = append(args, limit)
	query := `SELECT id, tenant_id, plane, actor, action, resource, result, detail, created_at
	          FROM audit_events
	          WHERE ` + where + `
	          ORDER BY created_at DESC
	          LIMIT $` + fmt.Sprint(len(args))

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("audit: list events for tenant %q: %w", tenantID, err)
	}
	defer rows.Close()

	out := make([]Event, 0, limit)
	for rows.Next() {
		var e Event
		var plane, result string
		if err := rows.Scan(
			&e.ID, &e.TenantID, &plane, &e.Actor, &e.Action, &e.Resource, &result, &e.Detail, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("audit: list events for tenant %q: %w", tenantID, err)
		}
		e.Plane = Plane(plane)
		e.Result = Result(result)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Purge deletes every audit event older than olderThan and returns the number of
// rows removed. This is the time-based retention sweep (D-03 / AUDIT-04): a
// bounded DELETE on the indexed created_at column, never an unbounded growth
// (T-16-04). The cutoff is supplied by the caller (main.go threads the retention
// window from env at boot).
func (r *AuditRepo) Purge(ctx context.Context, olderThan time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM audit_events WHERE created_at < $1`, olderThan)
	if err != nil {
		return 0, fmt.Errorf("audit: purge: %w", err)
	}
	return tag.RowsAffected(), nil
}
