// Package db provides the Postgres migration harness for Lethe's
// management plane (the multi-tenant schema introduced in Milestone 2).
//
// Design:
//   - Migrations are numbered SQL files embedded via embed.FS (migrations/),
//     each a pair NNNN_description.up.sql / NNNN_description.down.sql, surfaced
//     to golang-migrate through its io/fs source driver (source/iofs).
//   - golang-migrate (v4, EMBEDDED-LIBRARY mode) applies them in version order
//     exactly once each, tracking applied state in its own schema_migrations
//     table. Re-running Migrate on an already-migrated database is a no-op:
//     m.Up() returns migrate.ErrNoChange, which Migrate treats as success
//     (idempotent).
//   - golang-migrate takes its own pg_advisory_lock around the run, so a 1→N
//     pod scale-up on first deploy serializes schema changes across pods — no
//     hand-rolled advisory lock is needed (the database driver owns it).
//
// We wire golang-migrate directly to the running pgxpool via a dedicated
// *sql.DB derived from the pool's connection config (stdlib.OpenDB), so the
// migrator reuses the exact host/port/user/sslmode/TLS the pool resolved — no
// env re-parse, no second DSN. Only source/iofs and database/pgx/v5 are
// imported; the database aggregator (which blank-imports lib/pq) is avoided so
// CGO_ENABLED=0 static builds keep working.
//
// Scope: this package owns the management schema (tenants/users/tokens/repos/
// grants) AND adopts the pre-existing `mappings` table as migration 0001 so a
// single migrator owns the whole Postgres schema. The bbolt backend stays a
// mapping-only single-tenant escape hatch and is NOT touched here.
//
// All errors are wrapped with the "db:" prefix per the CLAUDE.md convention.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"time"

	"github.com/golang-migrate/migrate/v4"
	pgxmigrate "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrationsDir is the embedded directory holding the numbered SQL files.
const migrationsDir = "migrations"

// migrateTimeout bounds the per-statement migration budget (passed to the pgx
// driver's StatementTimeout). Schema DDL on an empty or small management
// database completes in milliseconds; a multi-second stall is a real ops
// problem (lock contention, unhealthy DB) that SHOULD fail fast rather than
// hang gateway startup.
const migrateTimeout = 30 * time.Second

// Migrate applies every pending embedded migration, in version order, exactly
// once. It is idempotent: golang-migrate skips already-applied versions and a
// fully-migrated database yields a no-op (migrate.ErrNoChange).
//
// Cross-pod serialization on a first-deploy 1→N scale-up is provided by
// golang-migrate's own pg_advisory_lock around the run.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	m, sqlDB, err := newMigrator(ctx, pool)
	if err != nil {
		return err
	}
	defer func() {
		// newMigrator hands ownership of both the source and the *sql.DB to the
		// caller (golang-migrate docs). m.Close() closes the source driver and
		// the database driver; we still own the underlying *sql.DB.
		_, _ = m.Close()
		_ = sqlDB.Close()
	}()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("db: migrate: up: %w", err)
	}
	return nil
}

// newMigrator builds a golang-migrate instance wired to a dedicated *sql.DB
// derived from the pool's connection config, plus the embedded iofs source.
// It returns the migrator and the underlying *sql.DB; the caller is
// responsible for closing both (via m.Close() + sqlDB.Close()) — the same
// construction is shared by Migrate and the migration tests so down/up
// round-trips exercise the exact production wiring.
//
// Connectivity is fail-fast: we ping under migrateTimeout before handing the
// single pooled connection to the pgx driver, which holds it for the lifetime
// of the migrator (it locks/unlocks on the same conn). The pgx driver caps the
// *sql.DB at a single open connection, so the ping MUST happen before
// WithInstance grabs it.
func newMigrator(ctx context.Context, pool *pgxpool.Pool) (*migrate.Migrate, *sql.DB, error) {
	// Dedicated *sql.DB derived from the pool's connection config (reuses the
	// exact host/port/user/sslmode/TLS — no env re-parse). Copy() is a deep
	// copy so mutating RuntimeParams does not touch the pool's shared config.
	cfg := pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["lock_timeout"] = "30000" // ms — bound the wait on golang-migrate's pg_advisory_lock
	sqlDB := stdlib.OpenDB(*cfg)
	sqlDB.SetMaxOpenConns(1)

	pingCtx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("db: migrate: ping: %w", err)
	}

	src, err := iofs.New(migrationsFS, migrationsDir)
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("db: migrate: open source: %w", err)
	}

	driver, err := pgxmigrate.WithInstance(sqlDB, &pgxmigrate.Config{
		StatementTimeout: migrateTimeout, // replaces the old single-tx timeout
	})
	if err != nil {
		_ = src.Close()
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("db: migrate: driver: %w", err)
	}

	m, err := migrate.NewWithInstance("iofs", src, "pgx5", driver)
	if err != nil {
		_ = src.Close()
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("db: migrate: instance: %w", err)
	}
	return m, sqlDB, nil
}
