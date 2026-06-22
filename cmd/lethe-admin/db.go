package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zkarahacane/lethe/internal/db"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// openPool constructs a pgx pool from libpq PG* environment variables and runs
// migrations so the CLI works against a fresh database. It fails fast if the
// required connection variables are missing, naming each absent var. The pool
// itself reads PGHOST/PGPORT/PGUSER/PGPASSWORD/PGDATABASE/PGSSLMODE from the
// environment (empty DSN).
func openPool(ctx context.Context) (*pgxpool.Pool, error) {
	var missing []string
	if os.Getenv("PGHOST") == "" {
		missing = append(missing, "PGHOST")
	}
	if os.Getenv("PGDATABASE") == "" {
		missing = append(missing, "PGDATABASE")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("lethe-admin: missing required env vars: %s", strings.Join(missing, ", "))
	}

	pool, err := pgxpool.New(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("lethe-admin: connect postgres: %w", err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("lethe-admin: migrate: %w", err)
	}
	return pool, nil
}

// depsFromPool wires the real tenancy repositories over a live pool. The
// concrete *tenancy.*Repo types satisfy the consumer interfaces directly (their
// method sets are mirrored in deps.go), so no adapter is needed.
func depsFromPool(pool *pgxpool.Pool) *deps {
	return &deps{
		tenants:     tenancy.NewTenantRepo(pool),
		users:       tenancy.NewUserRepo(pool),
		tokens:      tenancy.NewTokenRepo(pool),
		repos:       tenancy.NewRepoRepo(pool),
		grants:      tenancy.NewGrantRepo(pool),
		sessions:    tenancy.NewSessionRepo(pool),
		memberships: tenancy.NewMembershipRepo(pool),
		genToken:    tenancy.GenerateToken,
		hashToken:   tenancy.HashToken,
		now:         time.Now,
	}
}
