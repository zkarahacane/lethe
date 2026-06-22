package db

// Postgres test harness for the migration tests.
//
// Mirrors the testcontainers pattern in internal/config/pgharness_test.go: a
// package-level TestMain boots one postgres:16-alpine container, exports
// LETHE_TEST_POSTGRES_DSN, runs the suite, then terminates. On any container
// failure (no Docker, image pull blocked, …) it logs and still runs m.Run()
// so every DB-requiring test hits skipIfNoPostgres and skips cleanly —
// `go test ./...` stays green on a laptop without Docker.
//
// Unlike the config harness, TestMain here does NOT pre-migrate: these tests
// drive Migrate / m.Down() themselves and assert on schema_migrations, so each
// test starts from a pristine `public` schema via resetSchema.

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
)

const dsnEnv = "LETHE_TEST_POSTGRES_DSN"

// TestMain boots Postgres (via preset env DSN or testcontainers) and runs the
// suite. Falls back to skip-only mode when no DB is reachable.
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
		log.Printf("testcontainers postgres: %v — db migration tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — db migration tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv(dsnEnv, dsn); err != nil {
		log.Printf("setenv DSN: %v — db migration tests will skip", err)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}

	code := m.Run()
	_ = container.Terminate(ctx)
	os.Exit(code)
}

// skipIfNoPostgres skips the calling test when no DSN is exported, otherwise
// returns a fresh pgxpool against the test database.
func skipIfNoPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skip(dsnEnv + " not set — skipping db Postgres test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// resetSchema drops and recreates the `public` schema so each test starts from
// a pristine database — including a gone schema_migrations table — and the
// tests cannot interfere with one another.
func resetSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	require.NoError(t, err, "reset public schema")
}

// regclassExists reports whether a relation (table/index) exists, via
// to_regclass (NULL when absent).
func regclassExists(t *testing.T, pool *pgxpool.Pool, qualifiedName string) bool {
	t.Helper()
	var reg *string
	err := pool.QueryRow(context.Background(),
		`SELECT to_regclass($1)::text`, qualifiedName).Scan(&reg)
	require.NoError(t, err)
	return reg != nil
}

// columnExists reports whether a column exists on a public-schema table.
func columnExists(t *testing.T, pool *pgxpool.Pool, table, column string) bool {
	t.Helper()
	var exists bool
	err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2
		)`, table, column).Scan(&exists)
	require.NoError(t, err)
	return exists
}
