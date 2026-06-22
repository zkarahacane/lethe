package pushverify

import (
	"context"
	"log"
	"os"
	"sync"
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

// TestMain boots one postgres:16-alpine container for the whole pushverify
// data-access suite, runs db.Migrate (so 0010 applies), exports
// LETHE_TEST_POSTGRES_DSN, runs the suite, then terminates. On any container
// failure (no Docker, image pull blocked, …) it logs and still runs m.Run() so
// every DB-requiring test hits skipIfNoPostgres and skips cleanly — `go test
// ./...` stays green on a laptop without Docker. Mirrors the gate pattern in
// internal/mapcfg/store_test.go.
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
		log.Printf("testcontainers postgres: %v — pushverify DB tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — pushverify DB tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv("LETHE_TEST_POSTGRES_DSN", dsn); err != nil {
		log.Printf("setenv DSN: %v — pushverify DB tests will skip", err)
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
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping pushverify Postgres test")
	}
	return dsn
}

// newMigratedPool opens a pool against the test DSN, runs db.Migrate
// (idempotent; applies 0010), wipes tenants CASCADE (clears push_maturity /
// pending_push / repos via FK) for test isolation, and registers pool close
// cleanup.
func newMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")

	_, err = pool.Exec(ctx, `TRUNCATE tenants CASCADE`)
	require.NoError(t, err, "truncate tenants (cascades to push_maturity/pending_push/repos)")
	return pool
}

// seedTenant inserts a bare tenant row directly (the pushverify suite avoids
// importing internal/tenancy). Both 0010 tables FK tenants(id).
func seedTenant(t *testing.T, pool *pgxpool.Pool, id, slug string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO tenants (id, slug, name) VALUES ($1, $2, $3)`, id, slug, slug)
	require.NoError(t, err, "seed tenant %q", id)
}

// seedRepo inserts a bare repo row so the repo_id FK holds.
func seedRepo(t *testing.T, pool *pgxpool.Pool, id, tenantID, path string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO repos (id, tenant_id, path, upstream) VALUES ($1, $2, $3, $4)`,
		id, tenantID, path, "https://example.test/"+path+".git")
	require.NoError(t, err, "seed repo %q", id)
}

// usec returns a UTC instant truncated to microseconds (the TIMESTAMPTZ
// precision), so round-trip comparisons are exact.
func usec(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// TestRepo_GetState_Miss — a repo with no push_maturity row returns
// (zero State, false, nil): the LOW-deriving fail-safe, never pgx.ErrNoRows.
func TestRepo_GetState_Miss(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	got, found, err := repo.GetState(ctx, "tenant-a", "repo-1")
	require.NoError(t, err, "miss must not leak pgx.ErrNoRows")
	assert.False(t, found)
	assert.Equal(t, State{}, got, "miss returns the zero State (derives LOW)")
}

// TestRepo_StateSignals_RoundTrip — each Record* method upserts its signal and
// GetState reads the merged row back faithfully.
func TestRepo_StateSignals_RoundTrip(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	freezeAt := usec(time.Now().Add(-2 * time.Hour))
	verifyAt := usec(time.Now().Add(-1 * time.Hour))
	pushAt := usec(time.Now())

	// RecordFreeze inserts the row on first write.
	require.NoError(t, repo.RecordFreeze(ctx, "tenant-a", "repo-1", freezeAt))
	// MarkRoundtripVerified merges into the same row.
	require.NoError(t, repo.MarkRoundtripVerified(ctx, "tenant-a", "repo-1", verifyAt))
	// RecordCleanPush increments the counter + stamps last_clean_push_at.
	require.NoError(t, repo.RecordCleanPush(ctx, "tenant-a", "repo-1", pushAt))

	got, found, err := repo.GetState(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(1), got.CleanPushCount)
	require.NotNil(t, got.LastFreezeAt)
	assert.True(t, got.LastFreezeAt.Equal(freezeAt), "last_freeze_at round-trips")
	require.NotNil(t, got.RoundtripVerifiedAt)
	assert.True(t, got.RoundtripVerifiedAt.Equal(verifyAt), "roundtrip_verified_at round-trips")
	require.NotNil(t, got.LastCleanPushAt)
	assert.True(t, got.LastCleanPushAt.Equal(pushAt), "last_clean_push_at round-trips")

	// A second freeze REPLACES the stamp without touching the counter — the
	// derivation, not the store, decides what that means.
	freeze2 := usec(time.Now().Add(time.Minute))
	require.NoError(t, repo.RecordFreeze(ctx, "tenant-a", "repo-1", freeze2))
	got, found, err = repo.GetState(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, got.LastFreezeAt.Equal(freeze2), "freeze upsert replaces the stamp")
	assert.Equal(t, int64(1), got.CleanPushCount, "counter untouched by a freeze")
}

// TestRepo_RecordCleanPush_FirstWriteInserts — RecordCleanPush on a repo with
// no row inserts count=1 (the upsert's INSERT arm).
func TestRepo_RecordCleanPush_FirstWriteInserts(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	at := usec(time.Now())
	require.NoError(t, repo.RecordCleanPush(ctx, "tenant-a", "repo-1", at))

	got, found, err := repo.GetState(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(1), got.CleanPushCount)
	require.NotNil(t, got.LastCleanPushAt)
	assert.True(t, got.LastCleanPushAt.Equal(at))
}

// TestRepo_RecordCleanPush_ConcurrentNoLostIncrement — T-29-01-02: two
// concurrent increments on the same (tenant, repo) row both land (the atomic
// upsert serializes the read-modify-write server-side; neither is lost).
func TestRepo_RecordCleanPush_ConcurrentNoLostIncrement(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	// Seed the row first so both goroutines race on the UPDATE arm.
	require.NoError(t, repo.RecordCleanPush(ctx, "tenant-a", "repo-1", usec(time.Now())))

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = repo.RecordCleanPush(ctx, "tenant-a", "repo-1", usec(time.Now()))
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	got, found, err := repo.GetState(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(3), got.CleanPushCount, "1 seed + 2 concurrent increments, none lost")
}

// TestRepo_RecordCleanPush_ConcurrentFirstWrite_NoLostIncrement pins WR-05:
// the FIRST-WRITE race. With NO pre-seeded row, two concurrent
// RecordCleanPush calls must both land (count=2, no error). The previous
// SELECT FOR UPDATE → INSERT shape failed here: the loser of the race hit a
// primary-key violation and the increment was dropped by the fail-open
// caller. The atomic upsert removes the race entirely.
func TestRepo_RecordCleanPush_ConcurrentFirstWrite_NoLostIncrement(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = repo.RecordCleanPush(ctx, "tenant-a", "repo-1", usec(time.Now()))
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0], "the first-write race must not surface a unique violation")
	require.NoError(t, errs[1], "the first-write race must not surface a unique violation")

	got, found, err := repo.GetState(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(2), got.CleanPushCount, "2 concurrent first-write increments, none lost")
}

// TestRepo_RecordCleanPush_RaceWithFreezeUpsert pins the cross-method WR-05
// vector: RecordFreeze creates the signal row first (the freeze-handler
// upsert), then a clean-push increment must still land on the SAME row
// without error — the exact interleaving that previously made the INSERT arm
// collide.
func TestRepo_RecordCleanPush_RaceWithFreezeUpsert(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	freezeAt := usec(time.Now().Add(-time.Minute))
	require.NoError(t, repo.RecordFreeze(ctx, "tenant-a", "repo-1", freezeAt))
	require.NoError(t, repo.RecordCleanPush(ctx, "tenant-a", "repo-1", usec(time.Now())))

	got, found, err := repo.GetState(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(1), got.CleanPushCount)
	require.NotNil(t, got.LastFreezeAt)
	assert.True(t, got.LastFreezeAt.Equal(freezeAt), "the freeze stamp survives the clean-push upsert")
}

// fullPendingPush builds a maximal PendingPush exercising every JSONB field.
func fullPendingPush(pushID, tenantID, repoID string, heldAt time.Time) PendingPush {
	return PendingPush{
		PushID:         pushID,
		TenantID:       tenantID,
		RepoID:         repoID,
		ReqID:          "req-123",
		ClientIdentity: "dev@example.test",
		Refspecs:       []string{"refs/heads/main:refs/heads/main", "+refs/heads/feat:refs/heads/feat"},
		RefTuples: []RefTuple{
			{Name: "refs/heads/main", Old: "aaaa1111", New: "bbbb2222"},
			{Name: "refs/heads/feat", Old: "cccc3333", New: "dddd4444"},
		},
		ShadowNews: []string{"bbbb2222", "dddd4444"},
		RealParent: "eeee5555",
		Diff: DiffPayload{
			Files: []DiffFile{
				{
					File: "cmd/app/main.go",
					Lines: []DiffLine{
						{Kind: "context", Fake: "package main", Real: "package main"},
						{Kind: "removed", Fake: "host := \"atlas.north.horizon.local\"", Real: "host := \"app.prod.company.internal\""},
						{Kind: "added", Fake: "host := \"maple.ridge.local\"", Real: "host := \"db.prod.company.internal\""},
					},
				},
			},
			CapHit:          true,
			TotalFiles:      201,
			TotalLines:      1042,
			PairingDegraded: true,
			CommitCount:     5,
		},
		HeldAt: heldAt,
	}
}

// TestRepo_PendingPush_RoundTrip — the JSONB capture is field-faithful:
// Insert then Get returns every field byte-for-byte, incl. the DiffPayload
// (cap flags + true totals) and the ShadowNews staleness probe.
func TestRepo_PendingPush_RoundTrip(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	want := fullPendingPush("push-1", "tenant-a", "repo-1", usec(time.Now()))
	require.NoError(t, repo.InsertPending(ctx, want))

	got, found, err := repo.GetPending(ctx, "tenant-a", "repo-1", "push-1")
	require.NoError(t, err)
	require.True(t, found)

	assert.True(t, got.HeldAt.Equal(want.HeldAt), "held_at round-trips to the microsecond")
	// Normalize the time (location differs across the wire) then compare the
	// whole struct field-faithfully.
	got.HeldAt = want.HeldAt
	assert.Equal(t, want, got, "pending push round-trips field-faithfully")
}

// TestRepo_GetPending_WrongTenant_Invisible — T-29-01-01: a held push is
// INVISIBLE under another tenant's scope — (zero, false, nil), not an error,
// not a row.
func TestRepo_GetPending_WrongTenant_Invisible(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedTenant(t, pool, "tenant-b", "beta")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	require.NoError(t, repo.InsertPending(ctx,
		fullPendingPush("push-1", "tenant-a", "repo-1", usec(time.Now()))))

	got, found, err := repo.GetPending(ctx, "tenant-b", "repo-1", "push-1")
	require.NoError(t, err, "cross-tenant read must not error")
	assert.False(t, found, "tenant B must NOT see tenant A's held push")
	assert.Equal(t, PendingPush{}, got)
}

// TestRepo_ListPending_OldestFirst — the review queue lists oldest-first
// (ORDER BY held_at ASC) regardless of insert order.
func TestRepo_ListPending_OldestFirst(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	base := usec(time.Now())
	// Insert newest first to prove ordering comes from held_at, not insert order.
	require.NoError(t, repo.InsertPending(ctx, fullPendingPush("push-3", "tenant-a", "repo-1", base.Add(2*time.Minute))))
	require.NoError(t, repo.InsertPending(ctx, fullPendingPush("push-1", "tenant-a", "repo-1", base)))
	require.NoError(t, repo.InsertPending(ctx, fullPendingPush("push-2", "tenant-a", "repo-1", base.Add(time.Minute))))

	list, err := repo.ListPending(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, "push-1", list[0].PushID)
	assert.Equal(t, "push-2", list[1].PushID)
	assert.Equal(t, "push-3", list[2].PushID)
}

// TestRepo_CountPending — the DoS hold-cap probe counts only the repo's own
// held pushes under the tenant scope.
func TestRepo_CountPending(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")
	seedRepo(t, pool, "repo-2", "tenant-a", "team/other")

	n, err := repo.CountPending(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	assert.Equal(t, 0, n, "empty before any hold")

	require.NoError(t, repo.InsertPending(ctx, fullPendingPush("push-1", "tenant-a", "repo-1", usec(time.Now()))))
	require.NoError(t, repo.InsertPending(ctx, fullPendingPush("push-2", "tenant-a", "repo-1", usec(time.Now()))))
	require.NoError(t, repo.InsertPending(ctx, fullPendingPush("push-9", "tenant-a", "repo-2", usec(time.Now()))))

	n, err = repo.CountPending(ctx, "tenant-a", "repo-1")
	require.NoError(t, err)
	assert.Equal(t, 2, n, "counts only repo-1's holds")
}

// TestRepo_DeletePending_Idempotent — deleting a held push removes it; deleting
// again is NOT an error (approve/reject retries must not fail).
func TestRepo_DeletePending_Idempotent(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewRepo(pool)
	seedTenant(t, pool, "tenant-a", "alpha")
	seedRepo(t, pool, "repo-1", "tenant-a", "team/svc")

	require.NoError(t, repo.InsertPending(ctx, fullPendingPush("push-1", "tenant-a", "repo-1", usec(time.Now()))))

	require.NoError(t, repo.DeletePending(ctx, "tenant-a", "repo-1", "push-1"))
	_, found, err := repo.GetPending(ctx, "tenant-a", "repo-1", "push-1")
	require.NoError(t, err)
	assert.False(t, found, "deleted row is gone")

	assert.NoError(t, repo.DeletePending(ctx, "tenant-a", "repo-1", "push-1"),
		"second delete is a no-op, not an error")
}
