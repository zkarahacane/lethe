package letheignore

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/zkarahacane/lethe/internal/db"
)

// TestMain boots one postgres:16-alpine container for the whole letheignore
// data-access suite, runs db.Migrate (so 0007 applies), exports
// LETHE_TEST_POSTGRES_DSN, runs the suite, then terminates. On any container
// failure (no Docker, image pull blocked, …) it logs and still runs m.Run() so
// every DB-requiring test hits skipIfNoPostgres and skips cleanly — `go test
// ./...` stays green on a laptop without Docker. Mirrors the gate pattern in
// internal/audit/store_test.go and internal/mapcfg/store_test.go.
func TestMain(m *testing.M) {
	if os.Getenv("LETHE_TEST_POSTGRES_DSN") != "" {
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
		log.Printf("testcontainers postgres: %v — letheignore DB tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — letheignore DB tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv("LETHE_TEST_POSTGRES_DSN", dsn); err != nil {
		log.Printf("setenv DSN: %v — letheignore DB tests will skip", err)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}

	code := m.Run()
	_ = container.Terminate(ctx)
	os.Exit(code)
}

// skipIfNoPostgres skips when no DSN is available (no container / no Docker).
func skipIfNoPostgres(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping letheignore Postgres test")
	}
	return dsn
}

// newMigratedPool opens a pool against the test DSN, runs db.Migrate (idempotent;
// applies 0007), wipes tenants CASCADE so accumulated rows from prior tests
// cannot shape this test, and registers pool close cleanup.
func newMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")

	// TRUNCATE tenants CASCADE clears repos + repo_ignore_rules (FK) for isolation.
	_, err = pool.Exec(ctx, `TRUNCATE tenants CASCADE`)
	require.NoError(t, err, "truncate tenants (cascades to repos + repo_ignore_rules)")
	return pool
}

// seedTenant inserts a bare tenant row directly (the suite avoids importing
// internal/tenancy). repo_ignore_rules.tenant_id REFERENCES tenants(id).
func seedTenant(t *testing.T, pool *pgxpool.Pool, id, slug string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, id, slug, slug)
	require.NoError(t, err, "seed tenant %q", id)
}

// seedRepo inserts a bare repo row directly. repo_ignore_rules.repo_id
// REFERENCES repos(id), so each rule's repo must exist first.
func seedRepo(t *testing.T, pool *pgxpool.Pool, id, tenantID, path string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO repos (id, tenant_id, path, upstream) VALUES ($1, $2, $3, $4)`,
		id, tenantID, path, "https://example.invalid/"+path+".git")
	require.NoError(t, err, "seed repo %q", id)
}

// TestStore_RoundTrip_ReplaceAndList covers the core contract: an empty repo
// lists []; ReplacePatterns persists the cleaned set; ListPatterns returns it
// SORTED; a second Replace fully REPLACES (no leftovers); an empty Replace clears.
func TestStore_RoundTrip_ReplaceAndList(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/app")

	// Empty → [].
	got, err := store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.NotNil(t, got)

	// Replace with an unsorted set containing a duplicate and a blank — the store
	// trims, drops empties, dedupes.
	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis,
		[]string{"vendor/**", "**/*.lock", "vendor/**", "  ", " Dockerfile* "}))

	got, err = store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)
	assert.Equal(t, []string{"**/*.lock", "Dockerfile*", "vendor/**"}, got)

	// Replace REPLACES (the old "vendor/**" must not survive).
	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis,
		[]string{"node_modules/**"}))
	got, err = store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)
	assert.Equal(t, []string{"node_modules/**"}, got)

	// Empty Replace clears the set.
	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis, nil))
	got, err = store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestStore_Idempotent: replacing with the same input twice yields the same set.
func TestStore_Idempotent(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/app")

	in := []string{"vendor/**", "**/*.lock"}
	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis, in))
	first, err := store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)

	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis, in))
	second, err := store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)

	assert.Equal(t, first, second)
	assert.Equal(t, []string{"**/*.lock", "vendor/**"}, second)
}

// TestStore_RepoIsolation: a Replace on repo-1 never affects repo-2 (and the
// tenant scope keeps one tenant's repo out of another's read).
func TestStore_RepoIsolation(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/app")
	seedRepo(t, pool, "repo-2", "tenant-a", "team/api")

	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis, []string{"vendor/**"}))
	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-2", PurposeAnalysis, []string{"dist/**"}))

	got1, err := store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)
	assert.Equal(t, []string{"vendor/**"}, got1)

	got2, err := store.ListPatterns(ctx, "tenant-a", "repo-2", PurposeAnalysis)
	require.NoError(t, err)
	assert.Equal(t, []string{"dist/**"}, got2)
}

// TestStore_PurposeIsolation: the purpose column scopes the set — a write under a
// future purpose does not appear in the analysis list and vice versa.
func TestStore_PurposeIsolation(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	store := NewStore(pool)

	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/app")

	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis, []string{"vendor/**"}))
	require.NoError(t, store.ReplacePatterns(ctx, "tenant-a", "repo-1", "future-purpose", []string{"secret/**"}))

	analysis, err := store.ListPatterns(ctx, "tenant-a", "repo-1", PurposeAnalysis)
	require.NoError(t, err)
	assert.Equal(t, []string{"vendor/**"}, analysis)

	future, err := store.ListPatterns(ctx, "tenant-a", "repo-1", "future-purpose")
	require.NoError(t, err)
	assert.Equal(t, []string{"secret/**"}, future)
}

// TestCleanPatterns is a pure-logic unit test (no DB) for the normalization
// helper: trim, drop empties, dedupe, sort.
func TestCleanPatterns(t *testing.T) {
	got := cleanPatterns([]string{" vendor/** ", "**/*.lock", "vendor/**", "", "  ", "**/*.lock"})
	assert.Equal(t, []string{"**/*.lock", "vendor/**"}, got)

	// Nil/empty input → empty (non-nil) slice.
	assert.Empty(t, cleanPatterns(nil))
	assert.NotNil(t, cleanPatterns(nil))
}
