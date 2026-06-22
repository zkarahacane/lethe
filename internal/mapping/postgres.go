// Package mapping — postgres.go implements all Store methods on PostgresStore.
//
// PostgresStore is the Postgres-backed implementation of engine.Store, sibling
// to BoltStore. It satisfies the interface defined in internal/engine without
// importing that package — same consumer-defined-interface discipline that
// BoltStore follows (see CLAUDE.md "Interfaces defined by the consumer").
//
// Phase 02.1 introduces PostgresStore so operators can externalize the
// bijection mapping to a managed Postgres database (CNPG, RDS, …) and shrink
// the gateway PVC to reconstructible cache only (CONTEXT D-02). bbolt remains
// the demo / standalone backend.
//
// Persistence model: a single `mappings` table with PRIMARY KEY (category,
// original) and a global UNIQUE INDEX on `fake`. The unique index is the
// SQL-layer enforcement of the cross-category bijection invariant that
// BoltStore enforces at bolt.go:120-132 via a per-tx reverse-bucket scan.
// Defense-in-depth lesson from Phase 1 CR-01: the storage layer defends its
// own invariant even when the engine-layer GetReverse precheck is bypassed.
//
// closeMu + closed guard against double-Close so the wrapper stays symmetric
// with BoltStore — gateway code uses `defer _ = store.Close()` alongside an
// explicit Close and the second invocation must return nil (mapping.go:18-27).
package mapping

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zkarahacane/lethe/internal/db"
	"github.com/zkarahacane/lethe/internal/types"
)

// Schema bootstrap moved to the migration harness (internal/db) in Phase 8.
//
// The mappings table DDL formerly held here as createTableSQL/createIndexSQL is
// now migration 0001 (verbatim, idempotent) and 0002 (tenant_id dimension).
// Cross-pod serialization on a first-deploy 1→N scale-up is handled by
// db.Migrate via golang-migrate's own pg_advisory_lock — no hand-rolled lock
// key here. NewPostgresStore calls db.Migrate; see its body for the call site.

// opTimeout is the per-step context budget applied to every Get,
// GetReverse, Put, List call. RESEARCH §"Pool Defaults": Phase 1 SC-5 shows
// each op runs in microseconds against bbolt; 5s is 4–5 orders of magnitude
// headroom and anything slower is a real ops problem that SHOULD fail fast
// rather than back up the gateway request queue (T-02.1-05).
//
// Put now applies opTimeout TWICE — once on the pool.Acquire step, once on
// the actual query — so that pool-saturation surfaces with a distinct
// error shape ("acquire conn for put …") from a real SQL timeout. The
// diagnostic lookup on the bijection-violation branch runs under a
// SHORTER 1s budget. End-to-end worst-case Put on the error path is
// therefore acquire(<=5s) + query(<=5s) + diagnostic(<=1s) ≈ 11s. The
// happy-path Put under an unsaturated pool returns in milliseconds; the
// 11s ceiling only materialises when the pool is saturated AND Postgres
// is hanging — a combined failure mode the operator wants surfaced, not
// hidden behind a single deadline-exceeded error.
const opTimeout = 5 * time.Second

// defaultTenantID is the tenant the single-store (non-tenant-aware)
// PostgresStore path operates under. Migration 0002 reshaped the mappings PK to
// (tenant_id, category, original) with a column DEFAULT of 'default'; this store
// — the single-tenant escape hatch the engine/gateway still use in Phase 8 —
// binds every read and write to that one tenant so behaviour is byte-identical
// to the pre-tenant schema. NewPostgresStore sets PostgresStore.tenantID to
// this value so the root store stays single-tenant; Phase 9's ForTenant returns
// a view that rebinds tenantID to a real tenant for genuine isolation.
const defaultTenantID = "default"

// PostgresStore is the pgxpool-backed implementation of engine.Store.
//
// Construction is fail-fast: NewPostgresStore reads libpq env vars via
// pgxpool.ParseConfig(""), applies the hard-coded pool defaults from
// RESEARCH §"Pool Defaults", pings the database with a 5s timeout, and
// bootstraps the schema with idempotent IF NOT EXISTS DDL — all gating
// startup. No retry, no degrade-to-bolt fallback (CONTEXT D-03).
//
// closeMu/closed guard against double-Close: pgxpool.Pool.Close is a no-op
// on a closed pool upstream, but the wrapper keeps the closed bookkeeping
// so the public contract matches BoltStore.Close idempotency.
// tenantID scopes every query (default defaultTenantID for the
// NewPostgresStore root). ForTenant returns a view that rebinds it.
//
// ownsPool encodes the Close ownership contract: the ROOT store returned by
// NewPostgresStore owns the *pgxpool.Pool (ownsPool=true) and its Close tears
// the pool down. A VIEW returned by ForTenant SHARES the same pool
// (ownsPool=false) and its Close is a no-op — closing a view must never tear
// down the pool the root and sibling views still rely on. Only the root closes.
type PostgresStore struct {
	pool     *pgxpool.Pool
	tenantID string
	ownsPool bool
	closeMu  sync.Mutex
	closed   bool
}

// getSQL is the deterministic Get primitive — see Get's doc comment.
//
// The ORDER BY CASE expression mirrors BoltStore.allCategories iteration
// order (bolt.go:25-30): FQDN < IPv4 < Namespace < Hostname. Any unknown
// category sorts last (ELSE 5) so a future category addition does not
// reorder the existing four. The LIMIT 1 then deterministically picks the
// FQDN row when the same `original` exists under multiple categories.
const getSQL = `
SELECT fake FROM mappings
WHERE tenant_id = $1 AND original = $2
ORDER BY CASE category
    WHEN 'fqdn'      THEN 1
    WHEN 'ipv4'      THEN 2
    WHEN 'namespace' THEN 3
    WHEN 'hostname'  THEN 4
    ELSE 5
END
LIMIT 1`

// insertSQL is the Put primitive — a single round-trip INSERT with two
// detectable failure modes (RESEARCH §"Put implementation shape"):
//
//  1. UNIQUE(fake) violation across any (category, original) row → SQLSTATE
//     23505 on constraint mappings_fake_uniq. Caller surfaces the existing
//     owner via a follow-up SELECT.
//
//  2. Same (category, original) re-Put with a different fake — the ON
//     CONFLICT WHERE blocks the update so RETURNING yields no row, surfaced
//     as pgx.ErrNoRows. This is the same-original-different-fake-within-a-
//     category case (forward-bucket parity with bbolt).
//
// Idempotent same-(category, original, fake) Put: the WHERE matches, the
// UPDATE no-ops, RETURNING yields the row → err == nil.
//
// All rows are written under tenant_id=$1 (defaultTenantID); ON CONFLICT now
// targets the post-0002 primary key (tenant_id, category, original).
const insertSQL = `
INSERT INTO mappings (tenant_id, category, original, fake)
VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, category, original) DO UPDATE
    SET fake = EXCLUDED.fake
    WHERE mappings.fake = EXCLUDED.fake
RETURNING fake`

// NewPostgresStore opens a pgxpool against the libpq environment
// (PGHOST/PGUSER/PGPASSWORD/PGDATABASE/PGSSLMODE/PGPORT/…), applies the
// hard-coded pool defaults, verifies connectivity with a 5s ping, and runs
// the idempotent schema bootstrap. Returns a ready store or a wrapped error
// — never a partially-constructed PostgresStore (CONTEXT D-03 fail-fast).
//
// All configuration flows through pgx's native libpq parser: empty DSN
// triggers pgconn.ParseConfig("") which reads the standard PG* vars directly,
// matching CONTEXT D-01 (no Lethe-bespoke env parsing). Callers that want
// non-libpq env behavior must wire their own pgxpool.Config — outside this
// constructor's surface intentionally (no WithConfig / WithDSN variants).
func NewPostgresStore(ctx context.Context) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, fmt.Errorf("mapping: parse pgx config: %w", err)
	}

	// Pool defaults — RESEARCH §"Pool Defaults". Hard-coded for v1; tuning
	// knobs intentionally not exposed (CONTEXT discretion). Revisit only if
	// Phase 6 K8s validation surfaces a real number.
	cfg.MaxConns = 16
	cfg.MinConns = 2
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.MaxConnLifetime = 30 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("mapping: new pgx pool: %w", err)
	}

	// Initial ping — fail-fast on auth/TLS/connectivity issues before we
	// claim a ready store (CONTEXT D-03; gate-style startup at main.go:60-131).
	pingCtx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("mapping: ping postgres: %w", err)
	}

	// Schema bootstrap is now owned by the migration harness (internal/db).
	// db.Migrate applies the numbered migrations — 0001 adopts THIS table's
	// original DDL verbatim/idempotently (so existing databases are
	// unaffected), 0002 adds the tenant_id dimension, 0003 the management
	// schema — serializing concurrent pod startups via golang-migrate's own
	// pg_advisory_lock, preserving the WR-04 first-deploy 1→N scale-up
	// guarantee. The migrator is idempotent: on an already-migrated DB it is a
	// no-op.
	if err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("mapping: bootstrap schema: %w", err)
	}

	return &PostgresStore{pool: pool, tenantID: defaultTenantID, ownsPool: true}, nil
}

// ForTenant returns a tenant-scoped VIEW over the same connection pool, with
// every read and write bound to tenantID instead of defaultTenantID. The view
// shares the receiver's *pgxpool.Pool — it does NOT open a new one — so callers
// can derive cheap per-tenant stores (Phase 9 registry) without per-tenant pool
// overhead.
//
// Close ownership contract: the returned view has ownsPool=false, so its Close
// is a no-op (returns nil) and never tears down the shared pool. The pool is
// owned solely by the root store from NewPostgresStore; only that root's Close
// shuts it down. This lets a registry close per-tenant views freely while the
// root owns the lifecycle — close the root LAST, after all views are done.
//
// Returns nil when tenantID is empty: an empty tenant id is a programming error
// (a real tenant always has a non-empty id) and binding queries to "" would
// silently read/write the wrong rows. Callers must check for nil.
func (s *PostgresStore) ForTenant(tenantID string) *PostgresStore {
	if tenantID == "" {
		return nil
	}
	return &PostgresStore{
		pool:     s.pool,
		tenantID: tenantID,
		ownsPool: false,
	}
}

// Pool exposes the underlying pgx pool so the multi-tenant management plane
// (Milestone 2: tenancy data-access repos, the GitOps reconciler, and the REST
// API) can share the single pool the mapping store already opened — rather than
// opening a second connection pool against the same database. The returned pool
// is OWNED by this store: callers MUST NOT Close it (only the root store's Close
// tears the pool down). It is intended purely for constructing read/write
// data-access layers (tenancy.New*Repo, db schema is already migrated by
// NewPostgresStore). Returns the shared *pgxpool.Pool; never nil for a live
// store.
func (s *PostgresStore) Pool() *pgxpool.Pool {
	return s.pool
}

// Get retrieves the fake value for an original value across all categories.
// Returns ("", false, nil) when no row exists — matching BoltStore.Get
// semantics. Wrapped errors carry the "mapping: get %q:" prefix.
//
// Determinism contract (CR-01): the primary key is (category, original), so
// the same `original` may legitimately exist under multiple categories. To
// stay observably identical to BoltStore.Get — which iterates allCategories
// in the fixed order {FQDN, IPv4, Namespace, Hostname} (bolt.go:25-30,
// 47-67) and returns the first hit — the SQL ORDER BY mirrors that ordering
// via a CASE expression. Without this, Postgres returns whichever row the
// planner picks first, which is unstable across stats updates, vacuum runs,
// and replica vs primary, and silently drifts ENG-04 / MAP-02 determinism
// against the bolt backend.
func (s *PostgresStore) Get(original string) (fake string, found bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()

	err = s.pool.QueryRow(ctx, getSQL, s.tenantID, original).Scan(&fake)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("mapping: get %q: %w", original, err)
	}
	return fake, true, nil
}

// GetReverse retrieves the original value for a fake value. Used during
// deanonymization. Served by the mappings_fake_uniq index — O(log N) lookup.
// Returns ("", false, nil) when no row exists.
func (s *PostgresStore) GetReverse(fake string) (original string, found bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()

	err = s.pool.QueryRow(ctx,
		`SELECT original FROM mappings WHERE tenant_id = $1 AND fake = $2 LIMIT 1`,
		s.tenantID, fake,
	).Scan(&original)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("mapping: get reverse %q: %w", fake, err)
	}
	return original, true, nil
}

// Put stores a (category, original, fake) mapping atomically.
//
// Bijection enforcement (ENG-04, T-02.1-02): two failure modes are detected
// in a single round-trip via the insertSQL primitive — see the constant's
// doc comment for the full failure-mode table.
//
// CRITICAL load-bearing contract — the returned error's `.Error()` string
// MUST contain the substring "bijection violation:" verbatim when a bijection
// is rejected. internal/config/loader.go:128-130 matches on this substring:
//
//	if strings.Contains(err.Error(), "bijection violation") {
//	    return fmt.Errorf("config: override %q→%q: bijection violation: %w", real, fake, err)
//	}
//
// Removing or renaming the substring breaks the forced-override flow at
// gateway startup silently. The shape mirrors bolt.go:130.
//
// pgx error wrapping (RESEARCH §"Pitfalls"): *pgconn.PgError is wrapped by
// pgx when surfaced through pgxpool. Use errors.As, NOT a type assertion —
// the type assertion silently fails after the first fmt.Errorf("%w", …) and
// the bijection translator returns the wrong shape.
func (s *PostgresStore) Put(original, fake string, category types.Category) error {
	// Split conn-acquire from query execute (CR-02). With a single
	// opTimeout-bounded ctx covering both, a saturated pool can consume
	// the entire 5s budget on Acquire and surface a generic
	// "context deadline exceeded" indistinguishable from a real SQL
	// timeout — config/loader.go:128 only special-cases the
	// "bijection violation" substring, so pool-saturation events would
	// have looked like generic write failures. With the split, the
	// acquire error wraps "acquire conn for put" so operators see the
	// backpressure signal distinctly; the per-query context then runs
	// under its own fresh opTimeout for the round-trip.
	acquireCtx, acquireCancel := context.WithTimeout(context.Background(), opTimeout)
	defer acquireCancel()
	conn, err := s.pool.Acquire(acquireCtx)
	if err != nil {
		return fmt.Errorf("mapping: acquire conn for put %q→%q: %w", original, fake, err)
	}
	defer conn.Release()

	queryCtx, queryCancel := context.WithTimeout(context.Background(), opTimeout)
	defer queryCancel()

	var returned string
	err = conn.QueryRow(queryCtx, insertSQL, s.tenantID, string(category), original, fake).Scan(&returned)
	if err == nil {
		// Insert, idempotent UPDATE, or matching-fake replay — all paths
		// yield a row through RETURNING fake.
		return nil
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "mappings_fake_uniq" {
		// Cross-(category, original) fake collision. Surface the existing
		// owner via a best-effort follow-up SELECT so operators can diagnose
		// config.yaml override conflicts (T-02.1-03 — disclosure shape
		// identical to bolt.go:130).
		//
		// Diagnostic lookup runs under a SHORTER, independent 1s budget
		// (WR-02). The original code reused the full 5s opTimeout for
		// the diagnostic, doubling the worst-case Put error path. Put
		// does not (yet) take a context.Context — the engine.Store
		// interface lands one in a future phase — so we cannot inherit
		// a caller-provided cancellation here; the 1s ceiling is the
		// next-best bound. The diagnostic is best-effort: on lookup
		// timeout the bijection violation is still surfaced with the
		// original constraint error as cause via the lookupErr branch
		// below. Reuse the already-acquired conn so we do not re-enter
		// the pool under contention.
		var (
			existingOriginal string
			existingCategory string
		)
		lookupCtx, lookupCancel := context.WithTimeout(context.Background(), time.Second)
		defer lookupCancel()
		lookupErr := conn.QueryRow(lookupCtx,
			`SELECT original, category FROM mappings WHERE tenant_id = $1 AND fake = $2`,
			s.tenantID, fake,
		).Scan(&existingOriginal, &existingCategory)
		if lookupErr != nil {
			// Best-effort: never silently lose the bijection violation just
			// because the diagnostic SELECT failed. Wrap the original
			// constraint error as cause so the operator still has a chain
			// to follow.
			return fmt.Errorf("mapping: bijection violation: fake %q already mapped (existing owner lookup failed): %w",
				fake, err)
		}
		return fmt.Errorf("mapping: bijection violation: fake %q already maps to %q in category %s",
			fake, existingOriginal, existingCategory)
	}

	if errors.Is(err, pgx.ErrNoRows) {
		// ON CONFLICT WHERE blocked the UPDATE — same (category, original)
		// re-Put with a different fake. Forward-bucket parity with bbolt:
		// one original cannot have two fakes within a category.
		//
		// Confirm the diagnosis with a follow-up SELECT before printing
		// (WR-03): pgx.ErrNoRows from a RETURNING clause is also produced
		// by any future schema change that adds a WHERE clause to the ON
		// CONFLICT DO UPDATE, not just the documented "different fake"
		// case. Surfacing the actual existing fake keeps the operator
		// log truthful in every failure mode and matches the 23505
		// branch's defensive pattern above.
		var existingFake string
		confirmCtx, confirmCancel := context.WithTimeout(context.Background(), time.Second)
		defer confirmCancel()
		confirmErr := conn.QueryRow(confirmCtx,
			`SELECT fake FROM mappings WHERE tenant_id = $1 AND category = $2 AND original = $3`,
			s.tenantID, string(category), original,
		).Scan(&existingFake)
		if confirmErr != nil {
			// Best-effort: keep the bijection-violation substring so the
			// loader.go:128 matcher still fires, but mark the existing-fake
			// lookup as failed instead of fabricating one.
			return fmt.Errorf("mapping: bijection violation: original %q already mapped in category %s to a different fake (existing-fake lookup failed: %v); wanted %q",
				original, category, confirmErr, fake)
		}
		return fmt.Errorf("mapping: bijection violation: original %q already maps to %q in category %s (wanted %q)",
			original, existingFake, category, fake)
	}

	return fmt.Errorf("mapping: put %q→%q: %w", original, fake, err)
}

// List returns all mapping entries across all categories.
func (s *PostgresStore) List() ([]types.Entry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()

	rows, err := s.pool.Query(ctx,
		`SELECT category, original, fake FROM mappings WHERE tenant_id = $1`, s.tenantID)
	if err != nil {
		return nil, fmt.Errorf("mapping: list: %w", err)
	}
	defer rows.Close()

	var entries []types.Entry
	for rows.Next() {
		var (
			cat      string
			original string
			fake     string
		)
		if scanErr := rows.Scan(&cat, &original, &fake); scanErr != nil {
			return nil, fmt.Errorf("mapping: list: %w", scanErr)
		}
		entries = append(entries, types.Entry{
			Original: original,
			Fake:     fake,
			Category: types.Category(cat),
		})
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("mapping: list: %w", rowsErr)
	}
	return entries, nil
}

// Export returns all mapping entries as a map keyed by original value.
// Same as List() but returned as a map for O(1) lookup by callers — verbatim
// port of bolt.go:177-187.
func (s *PostgresStore) Export() (map[string]types.Entry, error) {
	entries, err := s.List()
	if err != nil {
		return nil, fmt.Errorf("mapping: export: %w", err)
	}
	result := make(map[string]types.Entry, len(entries))
	for _, e := range entries {
		result[e.Original] = e
	}
	return result, nil
}

// Close closes the underlying pgxpool.
//
// Idempotent: calling Close on an already-closed store is a no-op that
// returns nil. The closed flag is guarded by closeMu so concurrent Close
// callers cannot race past the gate. Callers may safely use the
// `defer _ = store.Close()` pattern alongside explicit Close —
// symmetric with BoltStore.Close (mapping.go:49-60).
//
// pgxpool.Pool.Close returns no error; do not wrap.
//
// View Close is a no-op: a store with ownsPool=false (returned by ForTenant)
// shares the root's pool and must NOT tear it down — closing a view while the
// root and sibling views are still live would break them. Such a Close returns
// nil immediately without touching the pool. Only the root store
// (NewPostgresStore, ownsPool=true) actually closes the pool.
func (s *PostgresStore) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if !s.ownsPool {
		// View: shared pool owned by the root store. No-op.
		return nil
	}
	s.pool.Close()
	return nil
}
