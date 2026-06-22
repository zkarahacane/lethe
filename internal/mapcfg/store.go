// store.go — Postgres-backed data-access layer for the per-repo mapping
// configuration + stats (the mapping_config and mapping_stats tables, 0006).
//
// MapcfgRepo wraps a shared *pgxpool.Pool and exposes context-aware GetConfig /
// UpsertConfig / GetStats / UpsertStats, in the same style as
// internal/tenancy/store.go and internal/audit/store.go: every method takes a
// context.Context, scopes it to opTimeout, marshals the JSONB payloads as
// []byte, and wraps errors "mapcfg: %w". The pool is owned by the caller (the
// migrator runs db.Migrate against it — 0006 applied); this repo never opens or
// closes it.
//
// Lookups that find nothing return (nil, false, nil) — never pgx.ErrNoRows — so
// callers branch on the boolean. For config this is the D-02 "using org
// defaults" indicator: a repo with no row inherits the org default, signalled by
// the false return, not a second query.
package mapcfg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// opTimeout is the per-call context budget for every data-access method. Mirror
// of internal/tenancy.opTimeout / internal/audit.opTimeout: a config/stats
// upsert or an indexed single-row lookup completes in milliseconds; a
// multi-second stall should fail fast rather than back up the git operation or
// API request that triggered it.
const opTimeout = 5 * time.Second

// withTimeout derives an opTimeout-bounded child of ctx. Callers defer cancel.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, opTimeout)
}

// MapcfgRepo is the data-access layer over the mapping_config and mapping_stats
// tables.
type MapcfgRepo struct{ pool *pgxpool.Pool }

// NewMapcfgRepo wraps pool. The pool must already be migrated (0006 applied).
func NewMapcfgRepo(pool *pgxpool.Pool) *MapcfgRepo { return &MapcfgRepo{pool: pool} }

// GetConfig returns the config row for (tenantID, repoID). When repoID is nil it
// reads the org-default row (WHERE repo_id IS NULL); otherwise the per-repo
// override (WHERE repo_id = $2). Missing returns (nil, false, nil) — never
// pgx.ErrNoRows — and the false result is the D-02 "using org defaults" signal
// for the per-repo case (the caller falls back to the org-default lookup).
func (r *MapcfgRepo) GetConfig(ctx context.Context, tenantID string, repoID *string) (*Config, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	var raw []byte
	var err error
	if repoID == nil {
		err = r.pool.QueryRow(ctx,
			`SELECT config FROM mapping_config WHERE tenant_id = $1 AND repo_id IS NULL`,
			tenantID,
		).Scan(&raw)
	} else {
		err = r.pool.QueryRow(ctx,
			`SELECT config FROM mapping_config WHERE tenant_id = $1 AND repo_id = $2`,
			tenantID, *repoID,
		).Scan(&raw)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("mapcfg: get config: %w", err)
	}

	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, false, fmt.Errorf("mapcfg: get config: unmarshal: %w", err)
	}
	return &cfg, true, nil
}

// UpsertConfig writes the config row for (tenantID, repoID), inserting on first
// write and replacing the config on subsequent writes. The ON CONFLICT target is
// the matching partial unique index: (tenant_id) WHERE repo_id IS NULL for the
// org-default row (repoID == nil), or (tenant_id, repo_id) WHERE repo_id IS NOT
// NULL for a per-repo override. config is marshaled to JSONB []byte.
func (r *MapcfgRepo) UpsertConfig(ctx context.Context, tenantID string, repoID *string, cfg Config) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	raw, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("mapcfg: upsert config: marshal: %w", err)
	}

	if repoID == nil {
		_, err = r.pool.Exec(ctx,
			`INSERT INTO mapping_config (tenant_id, repo_id, config) VALUES ($1, NULL, $2)
			 ON CONFLICT (tenant_id) WHERE repo_id IS NULL
			 DO UPDATE SET config = EXCLUDED.config, updated_at = now()`,
			tenantID, raw,
		)
	} else {
		_, err = r.pool.Exec(ctx,
			`INSERT INTO mapping_config (tenant_id, repo_id, config) VALUES ($1, $2, $3)
			 ON CONFLICT (tenant_id, repo_id) WHERE repo_id IS NOT NULL
			 DO UPDATE SET config = EXCLUDED.config, updated_at = now()`,
			tenantID, *repoID, raw,
		)
	}
	if err != nil {
		return fmt.Errorf("mapcfg: upsert config: %w", err)
	}
	return nil
}

// GetStats returns the stats row for (tenantID, repoID) or (nil, false, nil) on
// miss. The counts JSONB is unmarshaled into Stats.Counts.
func (r *MapcfgRepo) GetStats(ctx context.Context, tenantID, repoID string) (*Stats, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	var (
		total     int64
		raw       []byte
		lastClone *time.Time
	)
	err := r.pool.QueryRow(ctx,
		`SELECT total, counts, last_clone_at FROM mapping_stats WHERE tenant_id = $1 AND repo_id = $2`,
		tenantID, repoID,
	).Scan(&total, &raw, &lastClone)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("mapcfg: get stats: %w", err)
	}

	counts := map[string]int64{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &counts); err != nil {
			return nil, false, fmt.Errorf("mapcfg: get stats: unmarshal counts: %w", err)
		}
	}
	return &Stats{Total: total, Counts: counts, LastCloneAt: lastClone}, true, nil
}

// UpsertStats applies the delta to (tenantID, repoID) atomically and advances
// last_clone_at to now(). The increment is additive: total += delta.Total and
// each per-type count is merged by adding delta.Counts[k] onto the existing
// value. The whole read-modify-write runs inside a single transaction so two
// concurrent git operations cannot lose an increment (D-06 atomic per call).
func (r *MapcfgRepo) UpsertStats(ctx context.Context, tenantID, repoID string, delta Stats) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("mapcfg: upsert stats: begin: %w", err)
	}
	// Rollback is a no-op after a successful Commit.
	defer func() { _ = tx.Rollback(ctx) }()

	// Read the current counters under the transaction. FOR UPDATE serializes
	// concurrent increments on the same (tenant, repo) row so neither is lost.
	var (
		curTotal int64
		curRaw   []byte
	)
	err = tx.QueryRow(ctx,
		`SELECT total, counts FROM mapping_stats WHERE tenant_id = $1 AND repo_id = $2 FOR UPDATE`,
		tenantID, repoID,
	).Scan(&curTotal, &curRaw)
	switch {
	case err == nil:
		// Existing row: merge then UPDATE.
		merged := mergeCounts(curRaw, delta.Counts)
		rawMerged, mErr := json.Marshal(merged)
		if mErr != nil {
			return fmt.Errorf("mapcfg: upsert stats: marshal counts: %w", mErr)
		}
		if _, uErr := tx.Exec(ctx,
			`UPDATE mapping_stats
			    SET total = $3, counts = $4, last_clone_at = now(), updated_at = now()
			  WHERE tenant_id = $1 AND repo_id = $2`,
			tenantID, repoID, curTotal+delta.Total, rawMerged,
		); uErr != nil {
			return fmt.Errorf("mapcfg: upsert stats: update: %w", uErr)
		}
	case errors.Is(err, pgx.ErrNoRows):
		// First write for this repo: INSERT the delta as the initial counters.
		merged := mergeCounts(nil, delta.Counts)
		rawMerged, mErr := json.Marshal(merged)
		if mErr != nil {
			return fmt.Errorf("mapcfg: upsert stats: marshal counts: %w", mErr)
		}
		if _, iErr := tx.Exec(ctx,
			`INSERT INTO mapping_stats (tenant_id, repo_id, total, counts, last_clone_at)
			 VALUES ($1, $2, $3, $4, now())`,
			tenantID, repoID, delta.Total, rawMerged,
		); iErr != nil {
			return fmt.Errorf("mapcfg: upsert stats: insert: %w", iErr)
		}
	default:
		return fmt.Errorf("mapcfg: upsert stats: select: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("mapcfg: upsert stats: commit: %w", err)
	}
	return nil
}

// mergeCounts decodes the existing counts JSONB (curRaw, possibly nil/empty) and
// returns a new map with each delta key added onto the existing value. A nil
// delta yields the existing counts unchanged.
func mergeCounts(curRaw []byte, delta map[string]int64) map[string]int64 {
	out := map[string]int64{}
	if len(curRaw) > 0 {
		// A malformed stored counts blob is treated as empty rather than
		// aborting the increment — stats are advisory (T-17-04), and the next
		// write rebuilds a clean map.
		_ = json.Unmarshal(curRaw, &out)
	}
	for k, v := range delta {
		out[k] += v
	}
	return out
}
