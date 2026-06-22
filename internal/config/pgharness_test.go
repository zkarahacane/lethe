package config_test

// Postgres test harness for the config reconciler DB tests.
//
// Mirrors the testcontainers pattern in internal/tenancy/store_test.go: a
// package-level TestMain boots one postgres:16-alpine container, runs
// db.Migrate, exports LETHE_TEST_POSTGRES_DSN, runs the suite, then
// terminates. On any container failure (no Docker, image pull blocked, …) it
// logs and still runs m.Run() so every DB-requiring test hits
// skipIfNoPostgres and skips cleanly — `go test ./...` stays green on a
// laptop without Docker.

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/zkarahacane/lethe/internal/db"
)

const dsnEnv = "LETHE_TEST_POSTGRES_DSN"

// TestMain boots Postgres (via preset env DSN or testcontainers), migrates,
// and runs the suite. Falls back to skip-only mode when no DB is reachable.
func TestMain(m *testing.M) {
	if os.Getenv(dsnEnv) != "" {
		os.Exit(m.Run())
	}

	ctx := context.Background()
	container, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("lethe_test"),
		postgres.WithUsername("lethe"),
		postgres.WithPassword("lethe-test"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		log.Printf("testcontainers postgres: %v — config DB tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — config DB tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv(dsnEnv, dsn); err != nil {
		log.Printf("setenv DSN: %v — config DB tests will skip", err)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}

	code := m.Run()
	_ = container.Terminate(ctx)
	os.Exit(code)
}

// skipIfNoPostgres skips the calling test when no DSN is exported, otherwise
// returns a migrated pool with the registry tables truncated for isolation.
func skipIfNoPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skip(dsnEnv + " not set — skipping config Postgres test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")
	_, err = pool.Exec(ctx, `TRUNCATE tenants, users, tokens, repos, grants CASCADE`)
	require.NoError(t, err, "truncate registry tables")
	return pool
}
