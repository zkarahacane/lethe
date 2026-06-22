// Package mapping — factory.go is the env-var-driven Store factory
// introduced in Phase 02.1.
//
// New(ctx, cacheDir) dispatches to either BoltStore (existing bbolt
// backend) or PostgresStore (new pgxpool backend) based on the
// LETHE_MAPPING_BACKEND env var. It sits next to the existing Open(path)
// constructor, which stays public and unchanged so the test corpus that
// constructs BoltStore directly (bolt_test.go, engine_test.go,
// config_test.go, pipeline/*_test.go, cache_integration_test.go) keeps
// working without churn.
//
// Design references:
//   - CONTEXT 02.1 D-01 — backend selection is env-var-only (no flags,
//     no YAML, no programmatic knob). Matches the existing 12-factor
//     pattern at cmd/lethe-gateway/main.go:58-90 (LETHE_SECRET,
//     LETHE_CACHE_DIR, LETHE_CONFIG_DIR).
//   - CONTEXT 02.1 D-02 — unset LETHE_MAPPING_BACKEND defaults to
//     "postgres", not "bolt". Postgres is the recommended production
//     deployment shape; bolt is the explicit dev/demo escape hatch.
//   - CONTEXT 02.1 D-03 — strict fail-fast on every misconfig: no retry
//     loop, no degrade-to-bolt fallback. The Kubernetes ecosystem already
//     handles transient unavailability via pod restart + readiness probes;
//     an in-process retry+fallback duplicates that and hides real ops
//     issues.
//   - CONTEXT 02.1 D-04 — dispatch lives inside internal/mapping (this
//     file). The gateway call site collapses from
//     `mapping.Open(filepath.Join(cacheDir, "mapping.db"))` to
//     `mapping.New(ctx, cacheDir)`.
//   - RESEARCH 02.1 §"Pitfalls" empty-DSN gotcha — pgxpool.New(ctx, "")
//     succeeds even when zero PG* vars are set; it constructs a config
//     pointing at localhost:5432 as $(whoami). The PG* completeness
//     gate below catches this BEFORE handing off to pgx so the operator
//     sees an immediate config error instead of a 5-second
//     connection-refused.
package mapping

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/zkarahacane/lethe/internal/types"
)

// Store is the consumer-defined interface that both BoltStore and
// PostgresStore satisfy structurally. Its method set is byte-identical
// to engine.Store (engine.go:33) but it is declared here so factory.go
// does NOT import internal/engine — that direction is forbidden
// (engine → mapping is allowed; mapping → engine is not, see the comment
// on engine.Store at engine.go:30). Structural typing means *BoltStore
// and *PostgresStore both satisfy this alias automatically.
//
// Keeping the alias exported lets callers spell the return type of New
// without re-stating the 6-method interface inline.
type Store interface {
	Get(original string) (fake string, found bool, err error)
	GetReverse(fake string) (original string, found bool, err error)
	Put(original, fake string, category Category) error
	List() ([]Entry, error)
	Export() (map[string]Entry, error)
	Close() error
}

// Entry re-exports types.Entry into the mapping package so the Store
// interface can spell List/Export return types without callers importing
// internal/types. Mirrors the Category re-export at bolt.go:14.
//
// Because this is a type alias (not a new type definition), *BoltStore's
// `List() ([]types.Entry, error)` method satisfies the interface's
// `List() ([]Entry, error)` requirement structurally — Go treats the two
// signatures as identical.
type Entry = types.Entry

// New is the env-var-driven Store factory.
//
// Gate sequence (each gate returns a wrapped error before the next gate
// runs, matching the fail-fast style of cmd/lethe-gateway/main.go:56-131):
//
//  1. LETHE_MAPPING_BACKEND must be in {"", "bolt", "postgres"}.
//     Anything else aborts startup with an error that names the env var
//     verbatim and lists the valid values (CONTEXT D-03).
//
//  2. For the postgres branch (explicit or default per D-02), PGHOST and
//     PGDATABASE must both be non-empty BEFORE delegating to
//     NewPostgresStore. Without this gate, pgxpool.ParseConfig("") would
//     silently construct a config pointing at localhost:5432 as $USER
//     and surface a 5-second connection-refused 5 seconds later instead
//     of an immediate config error (RESEARCH §"Pitfalls" empty-DSN
//     gotcha). The error message names the missing variable verbatim so
//     operators can grep their pod env.
//
//  3. Initial Postgres ping is delegated to NewPostgresStore, which
//     already performs a 5s timeout ping per plan 01 (postgres.go:142).
//     On failure the factory wraps and returns; no partial store leaks
//     because NewPostgresStore closes the pool before returning the
//     error.
//
// Bolt branch: Open(filepath.Join(cacheDir, "mapping.db")) — verbatim
// path semantics preserved from the pre-Phase 02.1 main.go:98 call site
// so no operator's mapping file moves on upgrade. No new validation
// around cacheDir; the cache mkdir gate at main.go:93 already ensures
// the directory exists with mode 0700.
//
// Startup log line on success identifies the live backend so operators
// can confirm "am I actually on Postgres?" without grepping pod env.
// Credentials are NEVER logged — only PGHOST/PGDATABASE for postgres,
// only the bolt file path for bolt.
//
// All errors carry the "mapping:" prefix per the CLAUDE.md convention
// (consistent with mapping.go:38 and bolt.go:64).
//
// No retry. No fallback to bolt. No partial-store return on error.
func New(ctx context.Context, cacheDir string) (Store, error) {
	backend := os.Getenv("LETHE_MAPPING_BACKEND")
	switch backend {
	case "", "postgres":
		// Gate 2 — PG* completeness check. Catches the empty-DSN gotcha
		// before pgxpool.ParseConfig("") wanders into localhost:5432.
		host := os.Getenv("PGHOST")
		if host == "" {
			return nil, fmt.Errorf("mapping: postgres backend requires PGHOST env var")
		}
		db := os.Getenv("PGDATABASE")
		if db == "" {
			return nil, fmt.Errorf("mapping: postgres backend requires PGDATABASE env var")
		}

		// Gate 3 — Delegate to NewPostgresStore. It owns the 5s ping,
		// the schema bootstrap, and the no-partial-store-leak contract.
		store, err := NewPostgresStore(ctx)
		if err != nil {
			return nil, fmt.Errorf("mapping: open postgres: %w", err)
		}
		log.Printf("mapping: backend=postgres host=%s db=%s", host, db)
		return store, nil

	case "bolt":
		// ctx is intentionally dropped here: Open() has a hard-coded 1s
		// bolt.Options.Timeout (mapping.go:33-39) and no ctx-aware
		// constructor, so threading ctx through would require a new
		// Open(ctx, path) variant for no real cancellation gain on a
		// 1-second budget. The postgres branch above honours ctx via
		// NewPostgresStore; the asymmetry is documented (WR-01).
		path := filepath.Join(cacheDir, "mapping.db")
		store, err := Open(path)
		if err != nil {
			return nil, fmt.Errorf("mapping: open bolt: %w", err)
		}
		log.Printf("mapping: backend=bolt path=%s", path)
		return store, nil

	default:
		// Gate 1 default — unrecognised backend value. The substring
		// "LETHE_MAPPING_BACKEND" must appear verbatim and the message
		// must list the valid values; V-4 in plan 03 asserts this and
		// TestNew_InvalidBackend asserts it inline.
		return nil, fmt.Errorf("mapping: LETHE_MAPPING_BACKEND=%q invalid (want \"bolt\" or \"postgres\")", backend)
	}
}
