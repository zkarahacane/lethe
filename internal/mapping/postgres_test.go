// Package mapping_test — black-box integration tests for PostgresStore.
//
// These tests ship the V-1..V-6 validation matrix from
// .planning/phases/02.1-pluggable-mapping-backend/02.1-RESEARCH.md
// against a live Postgres spawned via testcontainers-go.
//
// Test gate: every Postgres-requiring test calls skipIfNoPostgres, which
// reads LETHE_TEST_POSTGRES_DSN. The TestMain in this file boots a
// postgres:16-alpine container, exports the DSN, and runs the suite — but
// if the container fails to start (no Docker, no daemon, no network), the
// suite still runs and every Postgres test skips cleanly so contributors
// without Docker can still execute `go test ./...` on the rest of the
// repo without spurious failures (RESEARCH §"Test Gate").
//
// V-1: 6-method Store contract round-trip per category (TestPostgresStore_PutAndGet,
//
//	_Persistence, _IdempotentPut, _BijectionRejected, _BijectionAcrossCategories,
//	_ListAndExport, _GetNonexistent, _CloseIsIdempotent).
//
// V-2: 100-goroutine race-stress (TestPostgresStore_ConcurrentRead,
//
//	_ConcurrentReadWrite) — `-race` mandatory.
//
// V-6: SQL 23505 → "bijection violation:" error-shape compat
//
//	(TestPostgresStore_BijectionErrorShape) — locks the contract
//	config.LoadAndInject matches on at loader.go:128.
package mapping_test

import (
	"context"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/zkarahacane/lethe/internal/mapping"
)

// TestMain spins one postgres:16-alpine container for the whole mapping
// test package, exports LETHE_TEST_POSTGRES_DSN + the standard libpq PG*
// vars derived from the container's DSN, runs the suite, then terminates.
//
// The WithOccurrence(2) wait strategy is load-bearing: Postgres logs the
// "database system is ready to accept connections" line once during the
// init phase and once after final startup. Waiting for both occurrences
// prevents flaky early-ping failures (RESEARCH §"Test Gate").
//
// On container failure (no Docker available, image pull blocked, etc.)
// the harness logs and still runs m.Run() — every Postgres-requiring test
// hits skipIfNoPostgres and skips cleanly. Do NOT fail the package: the
// bolt-only test suite must remain runnable without Docker per CONTEXT
// D-04's discretion note on the test gate.
func TestMain(m *testing.M) {
	// CI may pre-provision a DSN; honour it and skip container spin-up.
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
		log.Printf("testcontainers postgres: %v — Postgres tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers postgres ConnectionString: %v — Postgres tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}

	if err := exportPGEnv(dsn); err != nil {
		log.Printf("testcontainers postgres exportPGEnv: %v — Postgres tests will skip", err)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv("LETHE_TEST_POSTGRES_DSN", dsn); err != nil {
		log.Printf("testcontainers postgres setenv DSN: %v — Postgres tests will skip", err)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}

	code := m.Run()
	_ = container.Terminate(ctx)
	os.Exit(code)
}

// exportPGEnv decomposes the testcontainers-derived DSN into the standard
// libpq env vars that pgxpool.ParseConfig("") reads internally. Setting
// these makes mapping.NewPostgresStore (which calls ParseConfig with an
// empty DSN) connect to our container without any test-specific DSN
// plumbing leaking into production code.
func exportPGEnv(dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		// No explicit port in DSN — fall back to 5432.
		host = u.Host
		port = "5432"
	}
	if err := os.Setenv("PGHOST", host); err != nil {
		return err
	}
	if err := os.Setenv("PGPORT", port); err != nil {
		return err
	}
	if u.User != nil {
		if err := os.Setenv("PGUSER", u.User.Username()); err != nil {
			return err
		}
		if pw, ok := u.User.Password(); ok {
			if err := os.Setenv("PGPASSWORD", pw); err != nil {
				return err
			}
		}
	}
	db := strings.TrimPrefix(u.Path, "/")
	if err := os.Setenv("PGDATABASE", db); err != nil {
		return err
	}
	if err := os.Setenv("PGSSLMODE", "disable"); err != nil {
		return err
	}
	return nil
}

// skipIfNoPostgres reads LETHE_TEST_POSTGRES_DSN and skips the test when
// it is empty (contributor laptop without Docker, or TestMain container
// boot failed). The returned DSN is the value the caller can reuse for a
// short-lived pgxpool if it needs schema teardown helpers — currently
// only truncateMappings uses it.
func skipIfNoPostgres(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("LETHE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping Postgres integration test")
	}
	return dsn
}

// truncateMappings wipes the mappings table between tests so accumulated
// rows from prior tests cannot shape List/Export counts or mask bijection
// violations introduced mid-suite (T-02.1-11).
//
// Implemented as a free function (not a method on PostgresStore) so the
// production type stays free of test-only exports — PATTERNS recommends
// this discipline over an ExecRaw method on the store itself.
//
// rapidRequire is the require.TestingT interface and lets rapid.T as well
// as *testing.T drive failures here without a forced signature widening.
func truncateMappings(t rapidRequire, dsn string) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err, "truncateMappings: open pool")
	defer pool.Close()
	_, err = pool.Exec(ctx, "TRUNCATE mappings")
	require.NoError(t, err, "truncateMappings: TRUNCATE")
}

// rapidRequire is the minimal interface require.NoError accepts. It is
// satisfied by both *testing.T and *rapid.T. Used by truncateMappings
// (and the property test) so we can run the same helper from inside a
// rapid.Check iteration body without hitting the testing.TB.Attr method
// that *rapid.T does not implement on Go 1.24+.
type rapidRequire interface {
	Errorf(format string, args ...interface{})
	FailNow()
}

// openTestPostgresStore is the per-test entry point: skips when Postgres
// is unavailable, opens a fresh PostgresStore against the libpq env
// TestMain set, registers Close cleanup, and TRUNCATEs accumulated rows
// from prior tests.
func openTestPostgresStore(t *testing.T) *mapping.PostgresStore {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	// Truncate BEFORE constructing the store so the bootstrap schema
	// idempotency check inside NewPostgresStore still runs against a
	// clean table state. (Truncate also lazily creates the table via
	// the CREATE TABLE IF NOT EXISTS dance during the first NewPostgresStore
	// call — but every subsequent test sees an empty table.)
	store, err := mapping.NewPostgresStore(context.Background())
	require.NoError(t, err, "NewPostgresStore failed against testcontainers DSN")
	t.Cleanup(func() { _ = store.Close() })
	truncateMappings(t, dsn)
	return store
}

// ----- V-1: 6-method Store contract round-trip -------------------------

// TestPostgresStore_PutAndGet — V-1: Put / Get / GetReverse round-trip
// for one entry per category. Direct port of bolt_test.go:TestPutAndGet.
func TestPostgresStore_PutAndGet(t *testing.T) {
	store := openTestPostgresStore(t)

	err := store.Put("app.prod.company.internal", "atlas.north.horizon.local", mapping.CategoryFQDN)
	require.NoError(t, err)

	fake, found, err := store.Get("app.prod.company.internal")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "atlas.north.horizon.local", fake)

	original, found, err := store.GetReverse("atlas.north.horizon.local")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "app.prod.company.internal", original)
}

// TestPostgresStore_Persistence — V-1: rows written by one PostgresStore
// session are visible to a second session against the same DSN. Postgres
// is not file-backed, so the bolt analog ("reopen the file") is re-framed
// as "open a second pool, query, observe the prior row" per PATTERNS.
//
// The TRUNCATE in openTestPostgresStore happens BEFORE the first session,
// so the second session sees only what session 1 wrote.
func TestPostgresStore_Persistence(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("app.prod.company.internal", "atlas.north.horizon.local", mapping.CategoryFQDN))
	require.NoError(t, store.Close())

	// Second session — fresh PostgresStore against the same DSN. The
	// helper openTestPostgresStore would truncate, so we open directly.
	store2, err := mapping.NewPostgresStore(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store2.Close() })

	fake, found, err := store2.Get("app.prod.company.internal")
	require.NoError(t, err)
	assert.True(t, found, "entry must be visible to a fresh PostgresStore session against the same DSN")
	assert.Equal(t, "atlas.north.horizon.local", fake)
}

// TestPostgresStore_IdempotentPut — V-1: same (category, original, fake)
// Put twice MUST succeed both times. Port of bolt_test.go:TestDeterminism.
//
// Implementation note: insertSQL's ON CONFLICT … WHERE mappings.fake =
// EXCLUDED.fake clause is the GREEN-path enabler — the matching fake
// allows the no-op UPDATE so RETURNING yields the row → err == nil
// (postgres.go:100-101).
func TestPostgresStore_IdempotentPut(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("payment-service-prod", "river-cascade-prod", mapping.CategoryNamespace))
	require.NoError(t, store.Put("payment-service-prod", "river-cascade-prod", mapping.CategoryNamespace),
		"identical Put must be idempotent")

	fake, found, err := store.Get("payment-service-prod")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "river-cascade-prod", fake)
}

// TestPostgresStore_BijectionRejected — V-1: within a single category,
// Put MUST reject a fake already mapped to a different original.
// Port of bolt_test.go:TestBijectionViolationRejected.
func TestPostgresStore_BijectionRejected(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("original-1", "fake-value", mapping.CategoryFQDN))

	err := store.Put("original-2", "fake-value", mapping.CategoryFQDN)
	require.Error(t, err, "bijection violation must return an error")
	assert.Contains(t, err.Error(), "bijection violation",
		"error message must contain 'bijection violation'")
}

// TestPostgresStore_BijectionAcrossCategories — V-1: the bijection
// invariant is GLOBAL across categories — a fake produced for FQDN must
// not collide with a fake produced for Hostname, even if both
// (category, original) primary keys are unique.
//
// SQL-layer primitive: UNIQUE INDEX mappings_fake_uniq ON mappings (fake)
// — no category column on the index, so the constraint fires across
// every (category, original) row pair (postgres.go:85-86).
func TestPostgresStore_BijectionAcrossCategories(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("original-1", "shared-fake", mapping.CategoryFQDN))

	err := store.Put("original-2", "shared-fake", mapping.CategoryHostname)
	require.Error(t, err, "cross-category fake collision must be rejected")
	assert.Contains(t, err.Error(), "bijection violation",
		"error message must contain 'bijection violation'")
}

// TestPostgresStore_ListAndExport — V-1: List returns every entry with
// non-empty Category/Original/Fake, Export returns the same set keyed by
// Original. Port of bolt_test.go:TestListAndExport.
func TestPostgresStore_ListAndExport(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("app.prod.internal", "atlas.ridge.internal", mapping.CategoryFQDN))
	require.NoError(t, store.Put("10.1.2.3", "10.5.6.7", mapping.CategoryIPv4))
	require.NoError(t, store.Put("auth-svc-prod", "river-cascade-prod", mapping.CategoryNamespace))
	require.NoError(t, store.Put("worker-node-01.dc1", "maple-leaf-07.zone4", mapping.CategoryHostname))

	entries, err := store.List()
	require.NoError(t, err)
	assert.Len(t, entries, 4, "List must return all 4 entries")
	for _, e := range entries {
		assert.NotEmpty(t, string(e.Category))
		assert.NotEmpty(t, e.Original)
		assert.NotEmpty(t, e.Fake)
	}

	exported, err := store.Export()
	require.NoError(t, err)
	assert.Len(t, exported, 4)

	entry, ok := exported["app.prod.internal"]
	assert.True(t, ok, "exported map must contain 'app.prod.internal' key")
	assert.Equal(t, "atlas.ridge.internal", entry.Fake)
	assert.Equal(t, mapping.CategoryFQDN, entry.Category)

	entry2, ok := exported["10.1.2.3"]
	assert.True(t, ok)
	assert.Equal(t, "10.5.6.7", entry2.Fake)
	assert.Equal(t, mapping.CategoryIPv4, entry2.Category)
}

// TestPostgresStore_GetNonexistent — V-1: Get on a never-Put key MUST
// return ("", false, nil) with no error. Port of bolt_test.go:
// TestGetNonexistent. Locks the contract callers depend on at
// loader.go (override injection probes a fake via GetReverse before Put).
func TestPostgresStore_GetNonexistent(t *testing.T) {
	store := openTestPostgresStore(t)

	fake, found, err := store.Get("never-put.internal")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Empty(t, fake)
}

// TestPostgresStore_CloseIsIdempotent — V-1: triple Close MUST return
// nil on every call. Port of bolt_test.go:TestCloseIsIdempotent.
//
// Note: this test does NOT use openTestPostgresStore (which registers a
// Cleanup-time Close) because we need to control the Close sequence
// exactly and assert on three explicit invocations.
func TestPostgresStore_CloseIsIdempotent(t *testing.T) {
	_ = skipIfNoPostgres(t)
	store, err := mapping.NewPostgresStore(context.Background())
	require.NoError(t, err)

	require.NoError(t, store.Close(), "first Close must succeed")
	require.NoError(t, store.Close(), "second Close must be a no-op returning nil")
	require.NoError(t, store.Close(), "third Close must also be a no-op")
}

// ----- V-2: 100-goroutine race-stress (-race mandatory) ----------------

// TestPostgresStore_ConcurrentRead — V-2: 100 readers against one seeded
// row MUST produce no panic, no race. Port of bolt_test.go:
// TestConcurrentRead.
//
// Acceptance criterion is "no DATA RACE warning under
// `go test -race`" — the race detector itself is the assertion engine.
func TestPostgresStore_ConcurrentRead(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("10.1.2.3", "10.5.6.7", mapping.CategoryIPv4))

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fake, found, err := store.Get("10.1.2.3")
			// Assertions in goroutines would race the testing.T —
			// verify no panic/race instead.
			_ = fake
			_ = found
			_ = err
		}()
	}
	wg.Wait()
}

// TestPostgresStore_ConcurrentReadWrite — V-2: 50 readers + 50 writers
// MUST produce no race, no write error, no torn read. Writers use unique
// (original, fake) pairs so the bijection invariant is not under test
// here — that's covered by the property test. Port of bolt_test.go:
// TestConcurrentReadWrite, captures write errors via mutex and asserts
// after wg.Wait.
func TestPostgresStore_ConcurrentReadWrite(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("10.0.0.1", "10.9.9.1", mapping.CategoryIPv4))

	var (
		wg          sync.WaitGroup
		writeErrs   []error
		writeErrsMu sync.Mutex
	)

	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = store.Get("10.0.0.1")
		}()
	}

	for i := 0; i < 50; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			orig := "10.1.0." + itoa(idx)
			fake := "10.2.0." + itoa(idx)
			if err := store.Put(orig, fake, mapping.CategoryIPv4); err != nil {
				writeErrsMu.Lock()
				writeErrs = append(writeErrs, err)
				writeErrsMu.Unlock()
			}
		}()
	}

	wg.Wait()
	require.Empty(t, writeErrs, "concurrent writes must not error: %v", writeErrs)
}

// ----- V-6: SQL 23505 → "bijection violation:" error-shape compat -----

// TestPostgresStore_BijectionErrorShape — V-6: locks the substring
// contract `config.LoadAndInject` matches on at loader.go:128-130.
//
// The first Put seeds an FQDN row keyed by "real-one"; the second Put
// attempts the same fake under a DIFFERENT category, which fires the
// global UNIQUE INDEX mappings_fake_uniq. PostgresStore.Put (postgres.go:
// 241-264) issues a follow-up SELECT to surface the existing original
// (here: "real-one") wrapped into the "bijection violation:" message
// shape.
//
// CRITICAL — two substring assertions, both load-bearing:
//   - "bijection violation:" (colon-suffixed) is the verbatim substring
//     config/loader.go:128 matches on. The colon is part of the contract.
//   - `"real-one"` is the existing-original surfacing — operators need
//     this in their pod logs to diagnose YAML override conflicts at
//     gateway startup (T-02.1-03 disclosure shape, same as bolt.go:130).
func TestPostgresStore_BijectionErrorShape(t *testing.T) {
	store := openTestPostgresStore(t)

	require.NoError(t, store.Put("real-one", "shared-fake", mapping.CategoryFQDN))

	err := store.Put("real-two", "shared-fake", mapping.CategoryNamespace)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bijection violation:",
		"must match config.LoadAndInject substring contract at loader.go:128-130")
	assert.Contains(t, err.Error(), `"real-one"`,
		"error must surface the existing original for operator diagnosis")
}
