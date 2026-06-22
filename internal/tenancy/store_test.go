package tenancy

import (
	"context"
	"log"
	"os"
	"strings"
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

// TestMain boots one postgres:16-alpine container for the whole tenancy
// data-access suite, runs db.Migrate against it, exports
// LETHE_TEST_POSTGRES_DSN, runs the suite, then terminates. On any container
// failure (no Docker, image pull blocked, …) it logs and still runs m.Run() so
// every DB-requiring test hits skipIfNoPostgres and skips cleanly — `go test
// ./...` stays green on a laptop without Docker. Mirrors the gate pattern in
// internal/mapping/postgres_test.go.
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
		log.Printf("testcontainers postgres: %v — tenancy DB tests will skip", err)
		os.Exit(m.Run())
	}

	dsn, dsnErr := container.ConnectionString(ctx, "sslmode=disable")
	if dsnErr != nil {
		log.Printf("testcontainers ConnectionString: %v — tenancy DB tests will skip", dsnErr)
		_ = container.Terminate(ctx)
		os.Exit(m.Run())
	}
	if err := os.Setenv("LETHE_TEST_POSTGRES_DSN", dsn); err != nil {
		log.Printf("setenv DSN: %v — tenancy DB tests will skip", err)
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
		t.Skip("LETHE_TEST_POSTGRES_DSN not set — skipping tenancy Postgres test")
	}
	return dsn
}

// newMigratedPool opens a pool against the test DSN, runs db.Migrate (idempotent
// across tests), wipes management tables so accumulated rows from prior tests
// cannot shape this test, and registers pool close cleanup.
func newMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := skipIfNoPostgres(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, db.Migrate(ctx, pool), "migrate must succeed")

	// Truncate management tables (CASCADE clears children) for test isolation.
	// user_tenants (migration 0009) is listed EXPLICITLY: although its FKs to
	// users/tenants are ON DELETE CASCADE, TRUNCATE ... CASCADE's reach is the
	// safer thing to make obvious here so accumulated memberships from a prior
	// test cannot leak into the next one. sessions is likewise cleared so its
	// active_tenant_id rows do not survive across tests.
	_, err = pool.Exec(ctx,
		`TRUNCATE tenants, users, tokens, repos, grants, user_tenants, sessions CASCADE`)
	require.NoError(t, err, "truncate management tables")
	return pool
}

// TestMigrate_Idempotent — running Migrate twice against the same pool is a
// no-op the second time and leaves the schema intact.
func TestMigrate_Idempotent(t *testing.T) {
	pool := newMigratedPool(t)
	require.NoError(t, db.Migrate(context.Background(), pool), "second Migrate must be a no-op")

	// mappings table from 0001/0002 still present and carries tenant_id.
	var col string
	err := pool.QueryRow(context.Background(),
		`SELECT column_name FROM information_schema.columns
		 WHERE table_name = 'mappings' AND column_name = 'tenant_id'`).Scan(&col)
	require.NoError(t, err)
	assert.Equal(t, "tenant_id", col, "0002 must have added mappings.tenant_id")
}

// TestTenantRepo_CRUD — create, get by id/slug, list, delete round-trip.
func TestTenantRepo_CRUD(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	repo := NewTenantRepo(pool)

	created, err := repo.Create(ctx, Tenant{Slug: "acme", Name: "Acme Corp"})
	require.NoError(t, err)
	assert.NotEmpty(t, created.ID)
	assert.False(t, created.CreatedAt.IsZero())

	byID, found, err := repo.GetByID(ctx, created.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "acme", byID.Slug)

	bySlug, found, err := repo.GetBySlug(ctx, "acme")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, created.ID, bySlug.ID)

	_, found, err = repo.GetBySlug(ctx, "nonexistent")
	require.NoError(t, err)
	assert.False(t, found, "missing slug returns found=false, not error")

	list, err := repo.List(ctx)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	require.NoError(t, repo.Delete(ctx, created.ID))
	_, found, err = repo.GetByID(ctx, created.ID)
	require.NoError(t, err)
	assert.False(t, found)
}

// TestUserRepo_CRUD — create with defaulted role, lookups, unique-per-tenant
// email, list, delete.
func TestUserRepo_CRUD(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "t1"})
	require.NoError(t, err)
	users := NewUserRepo(pool)

	u, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "a@acme.test"})
	require.NoError(t, err)
	assert.Equal(t, "member", u.Role, "empty role defaults to member")

	byEmail, found, err := users.GetByEmail(ctx, tenant.ID, "a@acme.test")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, u.ID, byEmail.ID)

	// Duplicate (tenant_id, email) violates the UNIQUE constraint.
	_, err = users.Create(ctx, User{TenantID: tenant.ID, Email: "a@acme.test"})
	assert.Error(t, err, "duplicate email within tenant must be rejected")

	byTenant, err := users.ListByTenant(ctx, tenant.ID)
	require.NoError(t, err)
	assert.Len(t, byTenant, 1)

	require.NoError(t, users.Delete(ctx, u.ID))
}

// TestUserRepo_GetByEmailGlobal — the global-identity lookup (AUTH-16) resolves a
// user by email ALONE (no tenant disambiguation). It is safe because the phase-20
// 0009 collision guard refused to apply with cross-tenant duplicate emails, so an
// email maps to exactly one users row. It carries the full identity (status +
// default_tenant_id, NULL → "") and returns (nil, false, nil) for an unknown
// email.
func TestUserRepo_GetByEmailGlobal(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "g1"})
	require.NoError(t, err)
	users := NewUserRepo(pool)

	created, err := users.Create(ctx, User{
		TenantID: tenant.ID, Email: "global@acme.test", Role: "admin", Status: "active",
		DefaultTenantID: tenant.ID,
	})
	require.NoError(t, err)

	// A known email resolves the single global identity by email alone.
	got, found, err := users.GetByEmailGlobal(ctx, "global@acme.test")
	require.NoError(t, err)
	require.True(t, found, "a known email must resolve a single global identity")
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, "admin", got.Role)
	assert.Equal(t, "active", got.Status)
	assert.Equal(t, tenant.ID, got.DefaultTenantID, "default_tenant_id must round-trip")

	// An unknown email returns the not-found contract, not an error.
	_, found, err = users.GetByEmailGlobal(ctx, "ghost@acme.test")
	require.NoError(t, err)
	assert.False(t, found, "an unknown email returns found=false, not error")

	// A NULL default_tenant_id surfaces as "" (mirrors GetByID/GetByEmail).
	nodef, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "nodef@acme.test"})
	require.NoError(t, err)
	gotNoDef, found, err := users.GetByEmailGlobal(ctx, "nodef@acme.test")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, nodef.ID, gotNoDef.ID)
	assert.Equal(t, "", gotNoDef.DefaultTenantID, "a NULL default_tenant_id must surface as \"\"")
}

// TestTokenRepo_FindByHash — the Phase 11 auth lookup resolves a hash to
// (token, user, tenant) in one join; an unknown hash returns all-nil.
func TestTokenRepo_FindByHash(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "th"})
	require.NoError(t, err)
	user, err := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@th.test"})
	require.NoError(t, err)
	tokens := NewTokenRepo(pool)

	raw, err := GenerateToken()
	require.NoError(t, err)
	hash := HashToken(raw)
	exp := time.Now().Add(24 * time.Hour)
	created, err := tokens.Create(ctx, Token{
		UserID: user.ID, TokenHash: hash, Name: "ci", Scopes: []string{"clone", "push"}, ExpiresAt: &exp,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, created.ID)

	tok, u, n, err := tokens.FindByHash(ctx, hash)
	require.NoError(t, err)
	require.NotNil(t, tok, "known hash must resolve a token")
	assert.Equal(t, created.ID, tok.ID)
	assert.Equal(t, []string{"clone", "push"}, tok.Scopes)
	require.NotNil(t, u)
	assert.Equal(t, user.ID, u.ID)
	require.NotNil(t, n)
	assert.Equal(t, tenant.ID, n.ID)
	assert.Equal(t, "th", n.Slug)

	// Unknown hash -> all nil, no error.
	tok, u, n, err = tokens.FindByHash(ctx, HashToken("lethe_unknown"))
	require.NoError(t, err)
	assert.Nil(t, tok)
	assert.Nil(t, u)
	assert.Nil(t, n)

	// TouchLastUsed stamps last_used_at.
	require.NoError(t, tokens.TouchLastUsed(ctx, created.ID, time.Now()))
	got, found, err := tokens.GetByID(ctx, created.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotNil(t, got.LastUsedAt)
}

// TestTokenRepo_HashUnique — token_hash is globally unique.
func TestTokenRepo_HashUnique(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "hu"})
	user, _ := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@hu.test"})
	tokens := NewTokenRepo(pool)

	hash := HashToken("lethe_fixed")
	_, err := tokens.Create(ctx, Token{UserID: user.ID, TokenHash: hash, Name: "a"})
	require.NoError(t, err)
	_, err = tokens.Create(ctx, Token{UserID: user.ID, TokenHash: hash, Name: "b"})
	assert.Error(t, err, "duplicate token_hash must be rejected")
}

// TestRepoRepo_CRUD — create, get by id/path, list, delete.
func TestRepoRepo_CRUD(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "rr"})
	repos := NewRepoRepo(pool)

	rp, err := repos.Create(ctx, Repo{TenantID: tenant.ID, Path: "payments/api", Upstream: "https://git/payments.git"})
	require.NoError(t, err)
	assert.NotEmpty(t, rp.ID)

	byPath, found, err := repos.GetByPath(ctx, tenant.ID, "payments/api")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, rp.ID, byPath.ID)
	assert.Equal(t, "https://git/payments.git", byPath.Upstream)

	list, err := repos.ListByTenant(ctx, tenant.ID)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	require.NoError(t, repos.Delete(ctx, rp.ID))
}

// TestRepoRepo_UpstreamCredential — Phase 15: a repo with
// upstream_auth_type="token" and an opaque credential BLOB round-trips through
// Create -> GetByPath -> GetByID byte-identically. A repo created with no
// auth type defaults to "public" with a nil credential.
func TestRepoRepo_UpstreamCredential(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "uc"})
	repos := NewRepoRepo(pool)

	cred := []byte{0x01, 0x02, 0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0xFF}
	rp, err := repos.Create(ctx, Repo{
		TenantID:           tenant.ID,
		Path:               "secure/api",
		Upstream:           "https://git/secure.git",
		UpstreamAuthType:   string(UpstreamAuthToken),
		UpstreamCredential: cred,
	})
	require.NoError(t, err)
	assert.Equal(t, string(UpstreamAuthToken), rp.UpstreamAuthType)

	byPath, found, err := repos.GetByPath(ctx, tenant.ID, "secure/api")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, string(UpstreamAuthToken), byPath.UpstreamAuthType)
	assert.Equal(t, cred, byPath.UpstreamCredential, "credential BLOB must round-trip byte-identical")

	byID, found, err := repos.GetByID(ctx, rp.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, cred, byID.UpstreamCredential)

	// A repo with no auth type defaults to public, no credential.
	pub, err := repos.Create(ctx, Repo{TenantID: tenant.ID, Path: "open/api", Upstream: "https://git/open.git"})
	require.NoError(t, err)
	assert.Equal(t, string(UpstreamAuthPublic), pub.UpstreamAuthType, "empty auth type defaults to public")
	assert.Nil(t, pub.UpstreamCredential)

	pubByPath, found, err := repos.GetByPath(ctx, tenant.ID, "open/api")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, string(UpstreamAuthPublic), pubByPath.UpstreamAuthType)
	assert.Nil(t, pubByPath.UpstreamCredential)
}

// TestGrantRepo_ListByTenant_ListByRepo — Phase 15 (D-08): ListByTenant returns
// grants from every repo in one tenant but excludes a grant on a repo in a
// different tenant (cross-tenant-safe via the repos join). ListByRepo returns
// only the target repo's grants.
func TestGrantRepo_ListByTenant_ListByRepo(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenants := NewTenantRepo(pool)
	users := NewUserRepo(pool)
	repos := NewRepoRepo(pool)
	grants := NewGrantRepo(pool)

	ta, _ := tenants.Create(ctx, Tenant{Slug: "alpha"})
	tb, _ := tenants.Create(ctx, Tenant{Slug: "beta"})
	userA, _ := users.Create(ctx, User{TenantID: ta.ID, Email: "a@alpha.test"})
	userA2, _ := users.Create(ctx, User{TenantID: ta.ID, Email: "a2@alpha.test"})
	userB, _ := users.Create(ctx, User{TenantID: tb.ID, Email: "b@beta.test"})
	repoA1, _ := repos.Create(ctx, Repo{TenantID: ta.ID, Path: "a1", Upstream: "u"})
	repoA2, _ := repos.Create(ctx, Repo{TenantID: ta.ID, Path: "a2", Upstream: "u"})
	repoB1, _ := repos.Create(ctx, Repo{TenantID: tb.ID, Path: "b1", Upstream: "u"})

	// Two grants in tenant alpha across two repos; one grant in tenant beta.
	gA1, _ := grants.Create(ctx, Grant{UserID: userA.ID, RepoID: repoA1.ID, Permission: PermissionRead})
	gA2, _ := grants.Create(ctx, Grant{UserID: userA2.ID, RepoID: repoA2.ID, Permission: PermissionWrite})
	gB1, _ := grants.Create(ctx, Grant{UserID: userB.ID, RepoID: repoB1.ID, Permission: PermissionRead})

	// ListByTenant(alpha): exactly the two alpha grants, never the beta grant.
	alpha, err := grants.ListByTenant(ctx, ta.ID)
	require.NoError(t, err)
	require.Len(t, alpha, 2)
	gotIDs := []string{alpha[0].ID, alpha[1].ID}
	assert.Contains(t, gotIDs, gA1.ID)
	assert.Contains(t, gotIDs, gA2.ID)
	assert.NotContains(t, gotIDs, gB1.ID, "beta's grant must be excluded (cross-tenant-safe)")

	// ListByTenant(beta): only the beta grant.
	beta, err := grants.ListByTenant(ctx, tb.ID)
	require.NoError(t, err)
	require.Len(t, beta, 1)
	assert.Equal(t, gB1.ID, beta[0].ID)

	// ListByRepo(repoA1): only repoA1's grant.
	byRepo, err := grants.ListByRepo(ctx, repoA1.ID)
	require.NoError(t, err)
	require.Len(t, byRepo, 1)
	assert.Equal(t, gA1.ID, byRepo[0].ID)
	assert.Equal(t, repoA1.ID, byRepo[0].RepoID)
}

// TestGrantRepo_Check — the Phase 12 RBAC lookup: a granted (user, repo)
// returns its permission; an ungranted pair returns found=false (fail-closed).
func TestGrantRepo_Check(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, _ := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "gr"})
	user, _ := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@gr.test"})
	rp, _ := NewRepoRepo(pool).Create(ctx, Repo{TenantID: tenant.ID, Path: "p", Upstream: "u"})
	grants := NewGrantRepo(pool)

	// No grant yet -> fail-closed.
	perm, found, err := grants.Check(ctx, user.ID, rp.ID)
	require.NoError(t, err)
	assert.False(t, found, "ungranted pair returns found=false")
	assert.Empty(t, perm)

	g, err := grants.Create(ctx, Grant{UserID: user.ID, RepoID: rp.ID, Permission: PermissionRead})
	require.NoError(t, err)
	assert.NotEmpty(t, g.ID)

	perm, found, err = grants.Check(ctx, user.ID, rp.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, PermissionRead, perm)

	// Invalid permission rejected before hitting the DB.
	_, err = grants.Create(ctx, Grant{UserID: user.ID, RepoID: rp.ID, Permission: Permission("admin")})
	assert.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "invalid permission"))

	list, err := grants.ListByUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	require.NoError(t, grants.Delete(ctx, g.ID))
	_, found, err = grants.Check(ctx, user.ID, rp.ID)
	require.NoError(t, err)
	assert.False(t, found, "deleted grant no longer checks")
}

// TestGrantRepo_Create_IntraTenant — F-03 storage-layer guard: GrantRepo.Create
// enforces that the user and repo belong to the same tenant. A same-tenant
// (user, repo) pair succeeds; a cross-tenant pair is rejected without an insert;
// a missing user or repo id is rejected (not a silent insert).
func TestGrantRepo_Create_IntraTenant(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()

	tenants := NewTenantRepo(pool)
	users := NewUserRepo(pool)
	repos := NewRepoRepo(pool)
	grants := NewGrantRepo(pool)

	ta, _ := tenants.Create(ctx, Tenant{Slug: "alpha", Name: "Alpha"})
	tb, _ := tenants.Create(ctx, Tenant{Slug: "beta", Name: "Beta"})
	userA, _ := users.Create(ctx, User{TenantID: ta.ID, Email: "u@alpha.test"})
	repoA, _ := repos.Create(ctx, Repo{TenantID: ta.ID, Path: "pa", Upstream: "ua"})
	repoB, _ := repos.Create(ctx, Repo{TenantID: tb.ID, Path: "pb", Upstream: "ub"})

	// Same-tenant grant succeeds and carries a created_at.
	g, err := grants.Create(ctx, Grant{UserID: userA.ID, RepoID: repoA.ID, Permission: PermissionRead})
	require.NoError(t, err)
	assert.NotEmpty(t, g.ID)
	assert.False(t, g.CreatedAt.IsZero())

	// Cross-tenant grant (userA in alpha, repoB in beta) is rejected.
	_, err = grants.Create(ctx, Grant{UserID: userA.ID, RepoID: repoB.ID, Permission: PermissionRead})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cross-tenant")

	// Missing repo id is rejected (no silent insert).
	_, err = grants.Create(ctx, Grant{UserID: userA.ID, RepoID: newID(), Permission: PermissionRead})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cross-tenant")

	// Missing user id is rejected.
	_, err = grants.Create(ctx, Grant{UserID: newID(), RepoID: repoA.ID, Permission: PermissionRead})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cross-tenant")

	// Only the one legitimate grant exists for userA.
	list, err := grants.ListByUser(ctx, userA.ID)
	require.NoError(t, err)
	assert.Len(t, list, 1)
}

// TestCascade_DeleteTenant — deleting a tenant cascades to users/repos/tokens/
// grants via the FK ON DELETE CASCADE chain.
func TestCascade_DeleteTenant(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenants := NewTenantRepo(pool)
	tenant, _ := tenants.Create(ctx, Tenant{Slug: "casc"})
	user, _ := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@casc.test"})
	rp, _ := NewRepoRepo(pool).Create(ctx, Repo{TenantID: tenant.ID, Path: "p", Upstream: "u"})
	tokens := NewTokenRepo(pool)
	_, _ = tokens.Create(ctx, Token{UserID: user.ID, TokenHash: HashToken("lethe_casc")})
	grants := NewGrantRepo(pool)
	_, _ = grants.Create(ctx, Grant{UserID: user.ID, RepoID: rp.ID, Permission: PermissionWrite})

	require.NoError(t, tenants.Delete(ctx, tenant.ID))

	// Children gone.
	_, found, err := NewUserRepo(pool).GetByID(ctx, user.ID)
	require.NoError(t, err)
	assert.False(t, found, "user cascade-deleted with tenant")

	toks, err := tokens.ListByUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Empty(t, toks, "tokens cascade-deleted with user")

	gs, err := grants.ListByUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Empty(t, gs, "grants cascade-deleted")
}
