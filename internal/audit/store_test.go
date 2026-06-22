package audit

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

// TestMain boots one postgres:16-alpine container for the whole audit
// data-access suite, runs db.Migrate (so 0005 applies), exports
// LETHE_TEST_POSTGRES_DSN, runs the suite, then terminates. On any container
// failure (no Docker, image pull blocked, …) it logs and still runs m.Run() so
// every DB-requiring test hits skipIfNoPostgres and skips cleanly — `go test
// ./...` stays green on a laptop without Docker. Mirrors the gate pattern in
// internal/tenancy/store_test.go.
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
		log.Printf("testcontainers postgres: %v — audit DB tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — audit DB tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv("LETHE_TEST_POSTGRES_DSN", dsn); err != nil {
		log.Printf("setenv DSN: %v — audit DB tests will skip", err)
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
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping audit Postgres test")
	}
	return dsn
}

// newMigratedPool opens a pool against the test DSN, runs db.Migrate (idempotent;
// applies 0005), wipes audit_events + tenants so accumulated rows from prior
// tests cannot shape this test, and registers pool close cleanup.
func newMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")

	// TRUNCATE tenants CASCADE clears audit_events (FK) for test isolation.
	_, err = pool.Exec(ctx, `TRUNCATE tenants CASCADE`)
	require.NoError(t, err, "truncate tenants (cascades to audit_events)")
	return pool
}

// seedTenant inserts a bare tenant row directly (the audit suite avoids
// importing internal/tenancy). audit_events.tenant_id REFERENCES tenants(id),
// so each event's tenant must exist first.
func seedTenant(t *testing.T, pool *pgxpool.Pool, id, slug string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, id, slug, slug)
	require.NoError(t, err, "seed tenant %q", id)
}

// TestAuditRepo_Record_List_TenantIsolation — AUDIT-02 / SC#1 (MANDATORY):
// List(tenantA) returns ONLY tenant A's events; tenant B's events are never
// leaked. Also asserts newest-first DESC ordering.
func TestAuditRepo_Record_List_TenantIsolation(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewAuditRepo(pool)

	seedTenant(t, pool, "tenant-a", "alpha")
	seedTenant(t, pool, "tenant-b", "beta")

	// Two events for A, one for B. Record() mints ids.
	require.NoError(t, repo.Record(ctx, Event{TenantID: "tenant-a", Plane: PlaneMgmt, Actor: "a@alpha", Action: "user.created", Resource: "u1", Result: ResultOK}))
	require.NoError(t, repo.Record(ctx, Event{TenantID: "tenant-a", Plane: PlaneGit, Actor: "a@alpha", Action: "git.push", Resource: "repo1", Result: ResultDenied}))
	require.NoError(t, repo.Record(ctx, Event{TenantID: "tenant-b", Plane: PlaneMgmt, Actor: "b@beta", Action: "token.created", Resource: "t1", Result: ResultOK}))

	a, err := repo.List(ctx, "tenant-a", Filter{})
	require.NoError(t, err)
	require.Len(t, a, 2, "tenant A sees exactly its two events")
	for _, e := range a {
		assert.Equal(t, "tenant-a", e.TenantID, "tenant A must NEVER see tenant B's events (SC#1)")
		assert.NotEqual(t, "token.created", e.Action, "tenant B's action must not leak")
	}

	b, err := repo.List(ctx, "tenant-b", Filter{})
	require.NoError(t, err)
	require.Len(t, b, 1)
	assert.Equal(t, "token.created", b[0].Action)

	// DESC ordering: the most recently inserted A event (git.push) comes first.
	assert.Equal(t, "git.push", a[0].Action, "newest event first (created_at DESC)")
	assert.Equal(t, "user.created", a[1].Action)
}

// TestAuditRepo_List_CursorAndFilter — D-18 cursor + D-15 filter: the Before
// cursor excludes the newest row; an Action filter narrows the result set; the
// Limit clamp bounds the page.
func TestAuditRepo_List_CursorAndFilter(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewAuditRepo(pool)
	seedTenant(t, pool, "tenant-c", "gamma")

	// Insert three events with explicit, strictly-increasing created_at so the
	// cursor boundary is deterministic.
	base := time.Now().UTC().Truncate(time.Second)
	insertAt := func(action string, at time.Time) {
		_, err := pool.Exec(ctx,
			`INSERT INTO audit_events (id, tenant_id, plane, actor, action, resource, result, created_at)
			 VALUES ($1, $2, 'mgmt', 'c@gamma', $3, 'r', 'ok', $4)`,
			newID(), "tenant-c", action, at)
		require.NoError(t, err)
	}
	insertAt("ev.oldest", base.Add(-2*time.Hour))
	insertAt("ev.middle", base.Add(-1*time.Hour))
	insertAt("ev.newest", base)

	// No cursor: all three, newest first.
	all, err := repo.List(ctx, "tenant-c", Filter{})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, "ev.newest", all[0].Action)

	// Before the newest row's created_at excludes it (cursor pagination).
	cursor := base
	page, err := repo.List(ctx, "tenant-c", Filter{Before: &cursor})
	require.NoError(t, err)
	require.Len(t, page, 2, "Before cursor excludes the at-or-after row")
	assert.Equal(t, "ev.middle", page[0].Action)
	assert.Equal(t, "ev.oldest", page[1].Action)

	// Action filter narrows to one row.
	filtered, err := repo.List(ctx, "tenant-c", Filter{Action: "ev.middle"})
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	assert.Equal(t, "ev.middle", filtered[0].Action)

	// Limit clamps the page size.
	limited, err := repo.List(ctx, "tenant-c", Filter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, limited, 1)
	assert.Equal(t, "ev.newest", limited[0].Action)
}

// TestAuditRepo_Purge — D-03 / AUDIT-04: Purge(cutoff) deletes every row older
// than the cutoff and returns the count; a cutoff in the future deletes all.
func TestAuditRepo_Purge(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewAuditRepo(pool)
	seedTenant(t, pool, "tenant-d", "delta")

	for i := 0; i < 3; i++ {
		require.NoError(t, repo.Record(ctx, Event{TenantID: "tenant-d", Plane: PlaneMgmt, Actor: "d@delta", Action: "x", Resource: "r", Result: ResultOK}))
	}

	// A cutoff in the past deletes nothing (rows are now()).
	n, err := repo.Purge(ctx, time.Now().Add(-1*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, int64(0), n, "no rows older than an hour ago")

	// A cutoff in the future deletes every row.
	n, err = repo.Purge(ctx, time.Now().Add(1*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, int64(3), n, "all three rows purged")

	remaining, err := repo.List(ctx, "tenant-d", Filter{})
	require.NoError(t, err)
	assert.Empty(t, remaining, "store is empty after purge")
}

// TestAuditRepo_VerbatimRoundTrip — T-16-02: the store persists free-text
// verbatim and is NOT the log-injection surface. An Actor carrying a
// newline-bearing forged second line round-trips byte-identically through
// Record -> List as ONE logical event (the row count is 1; the bytes are
// unchanged). Sanitization is the writer's job (D-04), not the store's — this
// test documents that the store does not silently mutate, and that a forged
// "\n<fake log line>" cannot become a second audit_events row.
func TestAuditRepo_VerbatimRoundTrip(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewAuditRepo(pool)
	seedTenant(t, pool, "tenant-e", "epsilon")

	forged := "attacker@evil\nfake actor=admin action=tenant.deleted result=ok"
	require.NoError(t, repo.Record(ctx, Event{
		TenantID: "tenant-e", Plane: PlaneMgmt,
		Actor: forged, Action: "user.created", Resource: "u", Result: ResultOK,
		Detail: []byte(`{"note":"line1\nline2"}`),
	}))

	got, err := repo.List(ctx, "tenant-e", Filter{})
	require.NoError(t, err)
	require.Len(t, got, 1, "a newline in actor must NOT forge a second audit row")
	assert.Equal(t, forged, got[0].Actor, "the store persists the bytes verbatim (no silent mutation)")
	assert.JSONEq(t, `{"note":"line1\nline2"}`, string(got[0].Detail), "JSONB detail round-trips")
}
