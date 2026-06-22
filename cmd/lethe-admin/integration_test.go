package main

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

// TestMain boots ONE postgres:16-alpine container for the whole lethe-admin test
// binary, runs db.Migrate against it, exports LETHE_TEST_POSTGRES_DSN, runs the
// suite, then terminates. On any container failure (no Docker, image pull
// blocked, …) it logs and STILL runs m.Run() so the DB-requiring integration
// test hits skipIfNoPostgres and skips cleanly — the in-memory fake suite keeps
// `go test ./cmd/lethe-admin/` green on a laptop without Docker. Mirrors the gate
// pattern in internal/tenancy/store_test.go.
func TestMain(m *testing.M) {
	if os.Getenv("LETHE_TEST_POSTGRES_DSN") != "" {
		os.Exit(m.Run())
	}

	ctx := context.Background()
	container, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("lethe_admin_test"),
		postgres.WithUsername("lethe"),
		postgres.WithPassword("lethe-test"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		log.Printf("testcontainers postgres: %v — lethe-admin DB tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — lethe-admin DB tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv("LETHE_TEST_POSTGRES_DSN", dsn); err != nil {
		log.Printf("setenv DSN: %v — lethe-admin DB tests will skip", err)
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
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping lethe-admin Postgres test")
	}
	return dsn
}

// newMigratedPool opens a pool against the test DSN, runs db.Migrate (idempotent),
// truncates the management tables so prior tests cannot shape this one, and
// registers pool close cleanup.
func newMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")
	_, err = pool.Exec(ctx,
		`TRUNCATE tenants, users, tokens, repos, grants, user_tenants, sessions CASCADE`)
	require.NoError(t, err, "truncate management tables")
	return pool
}

// installPool wires depsFromPool(pool) as the package-level openDeps so the real
// subcommand code path (real *tenancy.*Repo over a live pool) runs end-to-end.
// Returns a restore func.
func installPool(t *testing.T, pool *pgxpool.Pool) func() {
	t.Helper()
	prev := openDeps
	openDeps = func(ctx context.Context) (*deps, func(), error) {
		return depsFromPool(pool), func() {}, nil
	}
	return func() { openDeps = prev }
}

// TestUserCreate_DBPath_AttachesMembershipAndDefaultTenant is the REAL DB proof of
// the seed-gap fix (T-22-10-NOMEMBER): driving `user create` through the actual
// *tenancy.UserRepo + *tenancy.MembershipRepo against a postgres:16-alpine
// container lands BOTH a user_tenants membership row AND a non-NULL
// default_tenant_id — exactly what the Phase-21 email-only login resolves to an
// active tenant. This is the contract the in-memory fakes model; here it is RAN
// against real SQL (FK/CHECK constraints, the 0009 schema), not skipped.
func TestUserCreate_DBPath_AttachesMembershipAndDefaultTenant(t *testing.T) {
	pool := newMigratedPool(t)
	defer installPool(t, pool)()
	ctx := context.Background()

	// Seed the tenant via the real CLI path.
	code, _, errb := runArgs(t, "tenant", "create", "--slug", "demo", "--name", "Demo Tenant")
	require.Equal(t, 0, code, "stderr: %s", errb)

	// Create the user with a password — the demo-seed shape.
	code, out, errb := runArgs(t, "user", "create",
		"--tenant", "demo", "--email", "admin@demo.local",
		"--role", "admin", "--password", "demo-password-123")
	require.Equal(t, 0, code, "stderr: %s", errb)
	require.Contains(t, out, "admin@demo.local")
	require.Contains(t, out, "role=admin")

	// Resolve the tenant id + user id directly from the DB.
	var tenantID string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id FROM tenants WHERE slug = 'demo'`).Scan(&tenantID))

	var userID, defaultTenant string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id, COALESCE(default_tenant_id, '') FROM users WHERE email = 'admin@demo.local'`).
		Scan(&userID, &defaultTenant))

	// default_tenant_id is set to the target tenant (loginnable — no ErrNoMembership).
	assert.Equal(t, tenantID, defaultTenant,
		"created user's default_tenant_id must point at the target tenant")

	// A user_tenants membership {user, tenant, admin} exists.
	var role string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT role FROM user_tenants WHERE user_id = $1 AND tenant_id = $2`,
		userID, tenantID).Scan(&role),
		"a user_tenants membership row must exist for the created user")
	assert.Equal(t, "admin", role, "the membership role reflects --role")

	// Exactly ONE users row for this email (one global identity).
	var n int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM users WHERE email = 'admin@demo.local'`).Scan(&n))
	assert.Equal(t, 1, n, "exactly one users row for the email")

	// A password hash was persisted (the --password path still works alongside).
	var hash string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT COALESCE(password_hash, '') FROM users WHERE id = $1`, userID).Scan(&hash))
	assert.NotEmpty(t, hash, "the --password path persists an argon2id hash")
}

// TestUserCreate_DBPath_KnownEmailAttachesSecondMembership is the REAL DB proof of
// the one-identity-many-memberships invariant (T-22-11-DUPID): re-creating the
// SAME email under a SECOND tenant attaches a second user_tenants row to the
// SAME users row — no duplicate identity — and the first membership stays intact.
func TestUserCreate_DBPath_KnownEmailAttachesSecondMembership(t *testing.T) {
	pool := newMigratedPool(t)
	defer installPool(t, pool)()
	ctx := context.Background()

	require.Equal(t, 0, mustRun(t, "tenant", "create", "--slug", "acme", "--name", "Acme"))
	require.Equal(t, 0, mustRun(t, "tenant", "create", "--slug", "beta", "--name", "Beta"))

	require.Equal(t, 0, mustRun(t, "user", "create",
		"--tenant", "acme", "--email", "shared@x.test", "--role", "admin"))
	require.Equal(t, 0, mustRun(t, "user", "create",
		"--tenant", "beta", "--email", "shared@x.test", "--role", "member"))

	// Exactly one global identity for the email.
	var userCount int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM users WHERE email = 'shared@x.test'`).Scan(&userCount))
	assert.Equal(t, 1, userCount, "a known email must NOT create a second users row")

	var userID, defaultTenant string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id, COALESCE(default_tenant_id, '') FROM users WHERE email = 'shared@x.test'`).
		Scan(&userID, &defaultTenant))

	// Two memberships for the one identity, with the per-membership roles intact.
	rows, err := pool.Query(ctx,
		`SELECT t.slug, ut.role
		   FROM user_tenants ut JOIN tenants t ON t.id = ut.tenant_id
		  WHERE ut.user_id = $1 ORDER BY t.slug`, userID)
	require.NoError(t, err)
	defer rows.Close()
	roleBySlug := map[string]string{}
	for rows.Next() {
		var slug, role string
		require.NoError(t, rows.Scan(&slug, &role))
		roleBySlug[slug] = role
	}
	require.NoError(t, rows.Err())
	require.Len(t, roleBySlug, 2, "the one identity must have two memberships")
	assert.Equal(t, "admin", roleBySlug["acme"], "first membership intact (admin in acme)")
	assert.Equal(t, "member", roleBySlug["beta"], "second membership attached (member in beta)")

	// Default tenant stays the FIRST tenant (acme) — never clobbered by the re-create.
	var acmeID string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id FROM tenants WHERE slug = 'acme'`).Scan(&acmeID))
	assert.Equal(t, acmeID, defaultTenant,
		"an already-set default tenant must NOT be overwritten by a 2nd-tenant create")
}

// mustRun drives run() and returns its exit code, failing the test with the
// stderr on a non-zero exit for a terse call site.
func mustRun(t *testing.T, args ...string) int {
	t.Helper()
	code, _, errb := runArgs(t, args...)
	if code != 0 {
		t.Fatalf("run %v exited %d: %s", args, code, errb)
	}
	return code
}
