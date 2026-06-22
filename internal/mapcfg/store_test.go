package mapcfg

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

// TestMain boots one postgres:16-alpine container for the whole mapcfg
// data-access suite, runs db.Migrate (so 0006 applies), exports
// LETHE_TEST_POSTGRES_DSN, runs the suite, then terminates. On any container
// failure (no Docker, image pull blocked, …) it logs and still runs m.Run() so
// every DB-requiring test hits skipIfNoPostgres and skips cleanly — `go test
// ./...` stays green on a laptop without Docker. Mirrors the gate pattern in
// internal/audit/store_test.go and internal/tenancy/store_test.go.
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
		log.Printf("testcontainers postgres: %v — mapcfg DB tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — mapcfg DB tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv("LETHE_TEST_POSTGRES_DSN", dsn); err != nil {
		log.Printf("setenv DSN: %v — mapcfg DB tests will skip", err)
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
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping mapcfg Postgres test")
	}
	return dsn
}

// newMigratedPool opens a pool against the test DSN, runs db.Migrate (idempotent;
// applies 0006), wipes tenants CASCADE (clears mapping_config/mapping_stats/repos
// via FK) so accumulated rows from prior tests cannot shape this test, and
// registers pool close cleanup.
func newMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")

	// TRUNCATE tenants CASCADE clears repos + mapping_config + mapping_stats (FK)
	// for test isolation.
	_, err = pool.Exec(ctx, `TRUNCATE tenants CASCADE`)
	require.NoError(t, err, "truncate tenants (cascades to mapping_config/mapping_stats/repos)")
	return pool
}

// seedTenant inserts a bare tenant row directly (the mapcfg suite avoids
// importing internal/tenancy). mapping_config.tenant_id REFERENCES tenants(id),
// so each config/stats row's tenant must exist first.
func seedTenant(t *testing.T, pool *pgxpool.Pool, id, slug string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, id, slug, slug)
	require.NoError(t, err, "seed tenant %q", id)
}

// seedRepo inserts a bare repo row so a per-repo config/stats row's repo_id FK
// holds.
func seedRepo(t *testing.T, pool *pgxpool.Pool, id, tenantID, path string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO repos (id, tenant_id, path, upstream) VALUES ($1, $2, $3, $4)`,
		id, tenantID, path, "https://example.test/"+path+".git")
	require.NoError(t, err, "seed repo %q", id)
}

// TestMapcfgRepo_OrgDefaultRoundTrip — UpsertConfig(org-default, repoID=nil) then
// GetConfig(nil) round-trips the JSONB config.
func TestMapcfgRepo_OrgDefaultRoundTrip(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewMapcfgRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")

	want := Config{
		DisabledCategories:     []string{"ipv4"},
		Scope:                  "internal-tlds-only",
		Allowlist:              []string{"example.internal"},
		ExtraFQDNTLDs:          []string{".corp"},
		ExtraNamespaceSuffixes: []string{"perf"},
	}
	require.NoError(t, repo.UpsertConfig(ctx, "tenant-a", nil, want))

	got, found, err := repo.GetConfig(ctx, "tenant-a", nil)
	require.NoError(t, err)
	require.True(t, found, "org-default row must be found after upsert")
	assert.Equal(t, want, *got, "config JSONB round-trips byte-for-byte")
}

// TestMapcfgRepo_RepoMiss_IsUsingOrgDefaults — GetConfig for a repo with NO row
// returns (nil,false,nil): the "using org defaults" inheritance signal (SC#1/D-02),
// never a pgx.ErrNoRows leak.
func TestMapcfgRepo_RepoMiss_IsUsingOrgDefaults(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewMapcfgRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	got, found, err := repo.GetConfig(ctx, "tenant-a", strptr("repo-1"))
	require.NoError(t, err, "miss must not leak pgx.ErrNoRows")
	assert.False(t, found, "no override row -> using org defaults (SC#1)")
	assert.Nil(t, got)
}

// TestMapcfgRepo_RepoOverrideDistinctFromOrgDefault — a repo override and the
// org-default are TWO distinct rows for one tenant; writing the override does not
// touch the org-default row.
func TestMapcfgRepo_RepoOverrideDistinctFromOrgDefault(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewMapcfgRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	orgDefault := Config{Scope: "org-wide", Allowlist: []string{"org.internal"}}
	override := Config{DisabledCategories: []string{"ipv4", "hostname"}, Scope: "repo-specific"}
	require.NoError(t, repo.UpsertConfig(ctx, "tenant-a", nil, orgDefault))
	require.NoError(t, repo.UpsertConfig(ctx, "tenant-a", strptr("repo-1"), override))

	gotOverride, found, err := repo.GetConfig(ctx, "tenant-a", strptr("repo-1"))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, override, *gotOverride, "repo override returned for the repo row")

	gotOrg, found, err := repo.GetConfig(ctx, "tenant-a", nil)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, orgDefault, *gotOrg, "org-default row untouched by the per-repo upsert")
}

// TestMapcfgRepo_UpsertConfig_Replaces — a second UpsertConfig on the same key
// replaces (not duplicates) the config.
func TestMapcfgRepo_UpsertConfig_Replaces(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewMapcfgRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	require.NoError(t, repo.UpsertConfig(ctx, "tenant-a", strptr("repo-1"), Config{Scope: "v1"}))
	require.NoError(t, repo.UpsertConfig(ctx, "tenant-a", strptr("repo-1"), Config{Scope: "v2"}))

	got, found, err := repo.GetConfig(ctx, "tenant-a", strptr("repo-1"))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "v2", got.Scope, "second upsert replaces, not appends")

	// Exactly one repo row exists.
	var n int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM mapping_config WHERE tenant_id = $1 AND repo_id = $2`,
		"tenant-a", "repo-1").Scan(&n))
	assert.Equal(t, 1, n, "upsert keeps a single row per (tenant, repo)")
}

// TestMapcfgRepo_UpsertStats_Accumulates — D-06: UpsertStats called twice
// accumulates total and per-type counts additively and advances last_clone_at.
func TestMapcfgRepo_UpsertStats_Accumulates(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewMapcfgRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	// First op: 3 total (2 fqdn + 1 ipv4).
	require.NoError(t, repo.UpsertStats(ctx, "tenant-a", "repo-1", Stats{
		Total: 3, Counts: map[string]int64{"fqdn": 2, "ipv4": 1},
	}))
	first, found, err := repo.GetStats(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, first.LastCloneAt, "last_clone_at set on first write")
	firstClone := *first.LastCloneAt

	// Second op: 4 more total (1 fqdn + 3 namespace).
	require.NoError(t, repo.UpsertStats(ctx, "tenant-a", "repo-1", Stats{
		Total: 4, Counts: map[string]int64{"fqdn": 1, "namespace": 3},
	}))
	got, found, err := repo.GetStats(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)

	assert.Equal(t, int64(7), got.Total, "total accumulates additively (3+4)")
	assert.Equal(t, int64(3), got.Counts["fqdn"], "fqdn count merges additively (2+1)")
	assert.Equal(t, int64(1), got.Counts["ipv4"], "ipv4 carried from first op")
	assert.Equal(t, int64(3), got.Counts["namespace"], "namespace added by second op")
	require.NotNil(t, got.LastCloneAt)
	assert.False(t, got.LastCloneAt.Before(firstClone), "last_clone_at advances (or holds) per op")
}

// TestMapcfgRepo_CrossTenantIsolation — T-17-02 / SC: tenant A's config is NEVER
// returned for tenant B; every query is tenant-scoped.
func TestMapcfgRepo_CrossTenantIsolation(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewMapcfgRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedTenant(t, pool, "tenant-b", "beta")

	require.NoError(t, repo.UpsertConfig(ctx, "tenant-a", nil, Config{Scope: "A-only"}))

	// Tenant B has no org-default row, so it reads its own absence — never A's.
	gotB, found, err := repo.GetConfig(ctx, "tenant-b", nil)
	require.NoError(t, err)
	assert.False(t, found, "tenant B must NOT see tenant A's config (cross-tenant isolation)")
	assert.Nil(t, gotB)

	// Tenant A still reads its own.
	gotA, found, err := repo.GetConfig(ctx, "tenant-a", nil)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "A-only", gotA.Scope)
}

func strptr(s string) *string { return &s }
