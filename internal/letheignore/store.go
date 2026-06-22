// Package letheignore is the Postgres-backed data-access layer for the per-repo
// "letheignore" glob rules — the analysis-time skip list that tells the mapping
// suggestion (inspect) pipeline which HEAD-tracked files to ignore (vendored
// deps, lockfiles, Dockerfiles, generated code).
//
// Store wraps a shared *pgxpool.Pool and exposes context-aware ListPatterns /
// ReplacePatterns over the repo_ignore_rules table (migration 0007), in the same
// style as internal/audit/store.go and internal/mapcfg/store.go: every method
// takes a context.Context, scopes it to opTimeout, and wraps errors
// "letheignore: %w". The pool is owned by the caller (the migrator runs
// db.Migrate against it); this store never opens or closes it.
//
// The store NEVER logs a pattern or any field — it only persists and returns.
// Patterns are glob strings, not secrets, but the store treats them opaquely.
package letheignore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PurposeAnalysis is the only purpose v1 ever reads or writes: the suggest-phase
// skip list. The purpose column exists for future extension (in-repo
// .letheignore, skip-anonymize, per-file mapping) but the API only ever passes
// this value today.
const PurposeAnalysis = "analysis"

// Validation bounds shared with the API input gate. They are exported so the
// handler can reject oversized input BEFORE a DB round-trip and the store can
// fail closed defensively on the write path.
const (
	// MaxPatterns caps the number of patterns per (repo, purpose). A larger set is
	// almost certainly a mistake or an abuse attempt — the skip list is small.
	MaxPatterns = 200
	// MaxPatternLen caps a single pattern's length. Real glob patterns are short;
	// a 512-char pattern is pathological.
	MaxPatternLen = 512
)

// opTimeout is the per-call context budget for every data-access method. Mirror
// of internal/audit.opTimeout / internal/mapcfg.opTimeout: an indexed list or a
// small delete-then-insert transaction completes in milliseconds; a multi-second
// stall should fail fast rather than back up the suggest request or the API
// write that triggered it.
const opTimeout = 5 * time.Second

// withTimeout derives an opTimeout-bounded child of ctx. Callers defer cancel.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, opTimeout)
}

// Store is the data-access layer over the repo_ignore_rules table.
type Store struct{ pool *pgxpool.Pool }

// NewStore wraps pool. The pool must already be migrated (0007 applied).
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ListPatterns returns the SORTED set of glob patterns for (tenantID, repoID,
// purpose). The result is always non-nil (an empty list is []string{}, never
// nil), tenant-scoped (WHERE tenant_id = $1 makes a cross-tenant read
// impossible), and de-duplicated by the table's UNIQUE constraint. The patterns
// are sorted in Go (ORDER BY is also applied) so the GET response is stable.
func (s *Store) ListPatterns(ctx context.Context, tenantID, repoID, purpose string) ([]string, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	rows, err := s.pool.Query(ctx,
		`SELECT pattern FROM repo_ignore_rules
		 WHERE tenant_id = $1 AND repo_id = $2 AND purpose = $3
		 ORDER BY pattern`,
		tenantID, repoID, purpose,
	)
	if err != nil {
		return nil, fmt.Errorf("letheignore: list patterns: %w", err)
	}
	defer rows.Close()

	out := make([]string, 0)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("letheignore: list patterns: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("letheignore: list patterns: %w", err)
	}
	// Defensive re-sort: ORDER BY already sorts, but normalize so the contract
	// "sorted" holds regardless of collation quirks.
	sort.Strings(out)
	return out, nil
}

// ReplacePatterns is the PUT-replace primitive: it makes the (tenantID, repoID,
// purpose) pattern set EXACTLY the cleaned input, inside a single transaction
// (delete-all-then-insert). The input is cleaned first — each pattern is trimmed,
// empties are dropped, and duplicates are removed — so the persisted set carries
// no blank or repeated rows. An empty cleaned set simply deletes every existing
// rule for the (repo, purpose) and inserts nothing.
//
// The whole delete+insert runs in one tx so a concurrent reader never observes a
// partially-replaced set (it sees either the old set or the new one). All inserts
// share one created_at-default and a fresh application-generated id per row.
func (s *Store) ReplacePatterns(ctx context.Context, tenantID, repoID, purpose string, patterns []string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	clean := cleanPatterns(patterns)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("letheignore: replace patterns: begin: %w", err)
	}
	// Rollback is a no-op after a successful Commit.
	defer func() { _ = tx.Rollback(ctx) }()

	// Delete the entire current set for this (repo, purpose) under the tenant
	// scope — the tenant predicate keeps a mis-supplied cross-tenant repo id from
	// ever touching another tenant's rows.
	if _, err := tx.Exec(ctx,
		`DELETE FROM repo_ignore_rules
		 WHERE tenant_id = $1 AND repo_id = $2 AND purpose = $3`,
		tenantID, repoID, purpose,
	); err != nil {
		return fmt.Errorf("letheignore: replace patterns: delete: %w", err)
	}

	for _, p := range clean {
		if _, err := tx.Exec(ctx,
			`INSERT INTO repo_ignore_rules (id, tenant_id, repo_id, pattern, purpose)
			 VALUES ($1, $2, $3, $4, $5)`,
			uuid.NewString(), tenantID, repoID, p, purpose,
		); err != nil {
			return fmt.Errorf("letheignore: replace patterns: insert: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("letheignore: replace patterns: commit: %w", err)
	}
	return nil
}

// cleanPatterns trims each pattern, drops empties, and removes duplicates while
// preserving deterministic order (sorted). It is the single normalization point
// both the store and any caller can rely on so the persisted set is canonical.
func cleanPatterns(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
