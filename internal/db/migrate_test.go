package db

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEmbeddedSource_LoadsAllVersions — the embedded source driver exposes
// versions 1..9 strictly ascending and contiguous, and every version has a
// non-empty up AND down body (the latter proves a paired down exists for every
// migration — SC#5 structurally). Runs without a database.
func TestEmbeddedSource_LoadsAllVersions(t *testing.T) {
	src, err := iofs.New(migrationsFS, migrationsDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })

	first, err := src.First()
	require.NoError(t, err, "source must expose at least one migration")

	var versions []uint
	v := first
	for {
		versions = append(versions, v)
		next, nerr := src.Next(v)
		if errors.Is(nerr, os.ErrNotExist) {
			break
		}
		require.NoError(t, nerr)
		v = next
	}

	require.Len(t, versions, 10, "expected migrations 0001..0010")
	for i, ver := range versions {
		assert.Equal(t, uint(i+1), ver, "versions must be 1..10 contiguous ascending")

		up, _, uerr := src.ReadUp(ver)
		require.NoError(t, uerr, "ReadUp(%d)", ver)
		body, rerr := io.ReadAll(up)
		require.NoError(t, rerr)
		_ = up.Close()
		assert.NotEmpty(t, body, "up body for version %d must be non-empty", ver)

		down, _, derr := src.ReadDown(ver)
		require.NoError(t, derr, "ReadDown(%d)", ver)
		dbody, drerr := io.ReadAll(down)
		require.NoError(t, drerr)
		_ = down.Close()
		assert.NotEmpty(t, dbody, "down body for version %d must be non-empty", ver)
	}
}

// TestMigrate_FreshDB — Migrate on a clean DB lands at version 10 (not dirty)
// and the representative objects from across the migration set exist, including
// the 0009 membership additions and the 0010 push-verification tables.
func TestMigrate_FreshDB(t *testing.T) {
	pool := skipIfNoPostgres(t)
	resetSchema(t, pool)
	ctx := context.Background()

	require.NoError(t, Migrate(ctx, pool))

	var version int
	var dirty bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty))
	assert.Equal(t, 10, version, "schema_migrations version")
	assert.False(t, dirty, "schema_migrations must not be dirty")

	// 0002: tenant_id column on mappings.
	assert.True(t, columnExists(t, pool, "mappings", "tenant_id"),
		"mappings.tenant_id must exist (migration 0002)")
	// 0008: sessions table.
	assert.True(t, regclassExists(t, pool, "public.sessions"),
		"sessions table must exist (migration 0008)")
	// 0005: audit_events table.
	assert.True(t, regclassExists(t, pool, "public.audit_events"),
		"audit_events table must exist (migration 0005)")
	// 0009: membership table + the two added columns (DATA-01).
	assert.True(t, regclassExists(t, pool, "public.user_tenants"),
		"user_tenants table must exist (migration 0009)")
	assert.True(t, columnExists(t, pool, "users", "default_tenant_id"),
		"users.default_tenant_id must exist (migration 0009)")
	assert.True(t, columnExists(t, pool, "sessions", "active_tenant_id"),
		"sessions.active_tenant_id must exist (migration 0009)")
	// 0010: push-trust signal + held-push capture tables.
	assert.True(t, regclassExists(t, pool, "public.push_maturity"),
		"push_maturity table must exist (migration 0010)")
	assert.True(t, regclassExists(t, pool, "public.pending_push"),
		"pending_push table must exist (migration 0010)")
}

// TestMigrate_Idempotent — a second Migrate is a no-op (ErrNoChange handled),
// version stays 10.
func TestMigrate_Idempotent(t *testing.T) {
	pool := skipIfNoPostgres(t)
	resetSchema(t, pool)
	ctx := context.Background()

	require.NoError(t, Migrate(ctx, pool), "first migrate")
	require.NoError(t, Migrate(ctx, pool), "second migrate must be a no-op")

	var version int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT version FROM schema_migrations`).Scan(&version))
	assert.Equal(t, 10, version)
}

// TestMigrate_0009_Backfill — the DATA-01 backfill correctness test. Land at
// 0008, seed one tenant with two users (distinct emails, distinct roles) and a
// session, then apply 0009 and assert: one membership per user carrying that
// user's role (per-membership role, TEN-03), each user's default_tenant_id ==
// the seed tenant (TEN-02), and the session's active_tenant_id == its tenant_id.
func TestMigrate_0009_Backfill(t *testing.T) {
	pool := skipIfNoPostgres(t)
	resetSchema(t, pool)
	ctx := context.Background()

	migrateTo(t, pool, 8)

	// Seed one tenant + two users (one admin, one member) + a session, all in
	// that single tenant — the real pre-0009 single-tenant state.
	_, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, slug, name) VALUES ('t1', 'acme', 'Acme');
		INSERT INTO users (id, tenant_id, email, role)
			VALUES ('u-admin', 't1', 'admin@acme.test', 'admin'),
			       ('u-member', 't1', 'member@acme.test', 'member');
		INSERT INTO sessions (id, user_id, tenant_id, csrf_token, idle_expires_at, absolute_expires_at)
			VALUES ('s1', 'u-admin', 't1', 'csrf', now() + interval '30 min', now() + interval '12 hour');
	`)
	require.NoError(t, err, "seed pre-0009 rows")

	migrateTo(t, pool, 9)

	// One membership per user, with the matching per-membership role (TEN-03).
	rows, err := pool.Query(ctx,
		`SELECT user_id, tenant_id, role FROM user_tenants ORDER BY user_id`)
	require.NoError(t, err)
	type membership struct{ userID, tenantID, role string }
	var got []membership
	for rows.Next() {
		var m membership
		require.NoError(t, rows.Scan(&m.userID, &m.tenantID, &m.role))
		got = append(got, m)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	assert.Equal(t, []membership{
		{"u-admin", "t1", "admin"},
		{"u-member", "t1", "member"},
	}, got, "one membership per user, role carried from users.role")

	// default_tenant_id backfilled from tenant_id (TEN-02) for every user.
	var defaultsMatch bool
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT bool_and(default_tenant_id = tenant_id) FROM users`).Scan(&defaultsMatch))
	assert.True(t, defaultsMatch, "every user's default_tenant_id == its tenant_id")

	// session active_tenant_id backfilled from tenant_id (DATA-01).
	var sessActive string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT active_tenant_id FROM sessions WHERE id = 's1'`).Scan(&sessActive))
	assert.Equal(t, "t1", sessActive, "session active_tenant_id backfilled from tenant_id")
}

// TestMigrate_0009_CollisionRefused — the risk-critical DATA-02 / SC#4 test.
// Land at 0008, create TWO tenants and INSERT the SAME email under BOTH (two
// distinct user rows — the real cross-tenant collision starting state). Applying
// 0009 MUST fail with an error naming the colliding email, and the refusal MUST
// be ATOMIC: schema_migrations does NOT advance to 9 and user_tenants is NOT
// committed (no partial change).
func TestMigrate_0009_CollisionRefused(t *testing.T) {
	pool := skipIfNoPostgres(t)
	resetSchema(t, pool)
	ctx := context.Background()

	migrateTo(t, pool, 8)

	_, err := pool.Exec(ctx, `
		INSERT INTO tenants (id, slug, name)
			VALUES ('t1', 'acme', 'Acme'), ('t2', 'globex', 'Globex');
		INSERT INTO users (id, tenant_id, email, role)
			VALUES ('u1', 't1', 'dup@shared.test', 'admin'),
			       ('u2', 't2', 'dup@shared.test', 'member');
	`)
	require.NoError(t, err, "seed cross-tenant email collision")

	// Apply 0009 directly via the migrator; expect a non-nil error naming the
	// colliding email.
	m, sqlDB, err := newMigrator(ctx, pool)
	require.NoError(t, err)
	migErr := m.Migrate(9)
	_, _ = m.Close()
	_ = sqlDB.Close()

	require.Error(t, migErr, "0009 must refuse a cross-tenant email collision")
	assert.Contains(t, migErr.Error(), "dup@shared.test",
		"refusal message must name the colliding email")

	// Atomic refusal: user_tenants must NOT have been committed.
	assert.False(t, regclassExists(t, pool, "public.user_tenants"),
		"user_tenants must NOT exist after a refused 0009 (atomic refusal)")

	// schema_migrations must NOT have advanced to a clean 9. golang-migrate marks
	// the version dirty on a failed apply; the invariant SC#4 guarantees is that
	// version 9 was not cleanly committed (no partial change is live).
	var version int
	var dirty bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty))
	assert.False(t, version == 9 && !dirty,
		"0009 must not be recorded as a clean applied version after a refusal")
}

// TestMigrate_0009_ExpandNotContract — proves 0009 is EXPAND-only: after a full
// Migrate, the columns/constraint the running gateway still reads
// (users.tenant_id, users.role, UNIQUE(tenant_id,email)) all SURVIVE.
func TestMigrate_0009_ExpandNotContract(t *testing.T) {
	pool := skipIfNoPostgres(t)
	resetSchema(t, pool)
	ctx := context.Background()

	require.NoError(t, Migrate(ctx, pool))

	assert.True(t, columnExists(t, pool, "users", "tenant_id"),
		"users.tenant_id must survive 0009 (EXPAND only)")
	assert.True(t, columnExists(t, pool, "users", "role"),
		"users.role must survive 0009 (EXPAND only)")
	assert.True(t, uniqueConstraintExists(t, pool, "users", "tenant_id", "email"),
		"UNIQUE(tenant_id,email) must survive 0009 (EXPAND only)")
}

// TestMigrate_DownUp — exercises every down file: migrate up to 9, then m.Down()
// to 0 (all tables gone, version nil), then Migrate again back to 9. Asserts the
// 0009 objects are gone after the down (no orphaned membership rows) and return
// after the re-up.
func TestMigrate_DownUp(t *testing.T) {
	pool := skipIfNoPostgres(t)
	resetSchema(t, pool)
	ctx := context.Background()

	require.NoError(t, Migrate(ctx, pool), "initial up")
	assert.True(t, regclassExists(t, pool, "public.mappings"), "mappings exists after up")
	assert.True(t, regclassExists(t, pool, "public.user_tenants"), "user_tenants exists after up")

	// Build a migrator the exact way Migrate does and run every down file.
	m, sqlDB, err := newMigrator(ctx, pool)
	require.NoError(t, err)
	downErr := m.Down()
	_, _ = m.Close()
	_ = sqlDB.Close()
	require.NoError(t, downErr, "m.Down() must apply all down migrations")

	assert.False(t, regclassExists(t, pool, "public.mappings"),
		"mappings must be gone after full down")
	// 0009 objects gone — dropping user_tenants leaves no orphaned membership rows.
	assert.False(t, regclassExists(t, pool, "public.user_tenants"),
		"user_tenants must be gone after full down (no orphaned membership rows)")
	assert.False(t, columnExists(t, pool, "users", "default_tenant_id"),
		"users.default_tenant_id must be gone after full down")
	assert.False(t, columnExists(t, pool, "sessions", "active_tenant_id"),
		"sessions.active_tenant_id must be gone after full down")
	// 0010 objects gone after full down.
	assert.False(t, regclassExists(t, pool, "public.push_maturity"),
		"push_maturity must be gone after full down")
	assert.False(t, regclassExists(t, pool, "public.pending_push"),
		"pending_push must be gone after full down")

	// After a full down golang-migrate reports no version (ErrNilVersion).
	m2, sqlDB2, err := newMigrator(ctx, pool)
	require.NoError(t, err)
	_, _, verr := m2.Version()
	_, _ = m2.Close()
	_ = sqlDB2.Close()
	assert.ErrorIs(t, verr, migrate.ErrNilVersion, "no version after full down")

	// A fresh Migrate re-runs all ups back to 10.
	require.NoError(t, Migrate(ctx, pool), "re-up after down")
	var version int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT version FROM schema_migrations`).Scan(&version))
	assert.Equal(t, 10, version, "back to version 10 after down+up")
}

// migrateTo drives golang-migrate to an exact target version using the same
// wiring Migrate uses, so the step-to-version backfill/collision tests exercise
// the production migrator. ErrNoChange (already at target) is treated as success.
func migrateTo(t *testing.T, pool *pgxpool.Pool, target uint) {
	t.Helper()
	ctx := context.Background()
	m, sqlDB, err := newMigrator(ctx, pool)
	require.NoError(t, err)
	defer func() {
		_, _ = m.Close()
		_ = sqlDB.Close()
	}()
	if err := m.Migrate(target); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		require.NoError(t, err, "migrate to version %d", target)
	}
}

// uniqueConstraintExists reports whether a UNIQUE constraint over exactly the
// given columns (in any order) exists on a public-schema table — used to prove
// UNIQUE(tenant_id,email) survives the EXPAND migration.
func uniqueConstraintExists(t *testing.T, pool *pgxpool.Pool, table string, cols ...string) bool {
	t.Helper()
	want := strings.Join(sortedCopy(cols), ",")
	rows, err := pool.Query(context.Background(), `
		SELECT tc.constraint_name, array_agg(kcu.column_name ORDER BY kcu.column_name)
		  FROM information_schema.table_constraints tc
		  JOIN information_schema.key_column_usage kcu
		    ON tc.constraint_name = kcu.constraint_name
		   AND tc.table_schema = kcu.table_schema
		 WHERE tc.table_schema = 'public'
		   AND tc.table_name = $1
		   AND tc.constraint_type = 'UNIQUE'
		 GROUP BY tc.constraint_name`, table)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var name string
		var got []string
		require.NoError(t, rows.Scan(&name, &got))
		if strings.Join(sortedCopy(got), ",") == want {
			return true
		}
	}
	require.NoError(t, rows.Err())
	return false
}

// sortedCopy returns a sorted copy of s (does not mutate the input).
func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}
