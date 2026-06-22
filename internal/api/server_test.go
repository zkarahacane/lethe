package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// testEnv bundles the fakes, the wired handler, a log buffer for secret-leak
// assertions, and a few canned PATs (admin/member in tenant A; admin in tenant
// B) so tests can authenticate as a specific principal via a real Bearer token.
type testEnv struct {
	tenants     *fakeTenants
	users       *fakeUsers
	tokens      *fakeTokens
	repos       *fakeRepos
	grants      *fakeGrants
	memberships *fakeMemberships

	handler http.Handler
	deps    Deps // retained so tests can exercise unexported helpers directly (e.g. countActiveAdmins)
	logBuf  *bytes.Buffer

	// raw bearer PATs resolved by the fake resolver into principals.
	adminTok  string // admin in tenant A
	memberTok string // member in tenant A
	otherTok  string // admin in tenant B

	tenantA *tenancy.Tenant
	tenantB *tenancy.Tenant
	adminA  *tenancy.User
	memberA *tenancy.User
	adminB  *tenancy.User
}

// envOption tweaks the Deps used to wire the test server.
type envOption func(*Deps)

// withSelfProvision sets AllowSelfProvision on the test server's Deps so the
// tenant lifecycle endpoints (POST/DELETE /api/v1/tenants) are exercisable.
func withSelfProvision() envOption {
	return func(d *Deps) { d.AllowSelfProvision = true }
}

func newTestEnv(t *testing.T, opts ...envOption) *testEnv {
	t.Helper()
	env := &testEnv{
		tenants:     newFakeTenants(),
		users:       newFakeUsers(),
		tokens:      newFakeTokens(),
		repos:       newFakeRepos(),
		grants:      newFakeGrants(),
		memberships: newFakeMemberships(),
		logBuf:      &bytes.Buffer{},
	}
	// The grant fake joins through the repo fake for its tenant-wide query,
	// mirroring the real GrantRepo.ListByTenant JOIN repos.
	env.grants.repos = env.repos
	// The token fake joins through users+tenants for FindByHash, mirroring the
	// real TokenRepo.FindByHash single-join resolution (invite-accept redeem).
	env.tokens.users = env.users
	env.tokens.tenants = env.tenants
	// The membership fake joins through users for ListUsersForTenant (user_tenants
	// ⋈ users), so the membership-based member list/counts surface consistent
	// identity fields with the per-membership role.
	env.memberships.users = env.users

	ctx := context.Background()
	ta, err := env.tenants.Create(ctx, tenancy.Tenant{Slug: "acme", Name: "Acme"})
	require.NoError(t, err)
	tb, err := env.tenants.Create(ctx, tenancy.Tenant{Slug: "globex", Name: "Globex"})
	require.NoError(t, err)
	env.tenantA, env.tenantB = ta, tb

	adminA, err := env.users.Create(ctx, tenancy.User{TenantID: ta.ID, Email: "admin@acme", Role: "admin"})
	require.NoError(t, err)
	memberA, err := env.users.Create(ctx, tenancy.User{TenantID: ta.ID, Email: "member@acme", Role: "member"})
	require.NoError(t, err)
	adminB, err := env.users.Create(ctx, tenancy.User{TenantID: tb.ID, Email: "admin@globex", Role: "admin"})
	require.NoError(t, err)
	env.adminA, env.memberA, env.adminB = adminA, memberA, adminB

	// Seed memberships mirroring the phase-20 backfill: each seeded user is a
	// member of their own tenant with their legacy role (admin/member). This makes
	// /me return a tenants list and the membership-checked switch endpoint resolve
	// the seeded users. Tests that need a multi-tenant user add extra memberships
	// directly via env.memberships.add.
	env.memberships.add(adminA.ID, tenancy.TenantMembership{TenantID: ta.ID, Slug: ta.Slug, Name: ta.Name, Role: "admin"})
	env.memberships.add(memberA.ID, tenancy.TenantMembership{TenantID: ta.ID, Slug: ta.Slug, Name: ta.Name, Role: "member"})
	env.memberships.add(adminB.ID, tenancy.TenantMembership{TenantID: tb.ID, Slug: tb.Slug, Name: tb.Name, Role: "admin"})

	env.adminTok = env.mintAuthToken(t, adminA.ID)
	env.memberTok = env.mintAuthToken(t, memberA.ID)
	env.otherTok = env.mintAuthToken(t, adminB.ID)

	resolver := &fakeResolver{tokens: env.tokens, users: env.users, tenants: env.tenants}

	deps := Deps{
		Tenants:     env.tenants,
		Users:       env.users,
		Tokens:      env.tokens,
		Repos:       env.repos,
		Grants:      env.grants,
		Memberships: env.memberships,
		Resolver:    resolver,
		Logger:      log.New(env.logBuf, "", 0),
	}
	for _, opt := range opts {
		opt(&deps)
	}
	// Use the newServer seam with a synthetic dist FS so the wired handler does
	// not depend on a real Vite build (the embedded console.ConsoleFS holds only
	// the .gitkeep placeholder on a clean checkout). The SPA shell behaviour
	// itself is covered by spa_test.go; these tests exercise the /api routes.
	env.handler = newServer(deps, fakeDistFS())
	env.deps = deps
	return env
}

// server returns a *server over the env's wired Deps so tests can exercise the
// unexported helpers (e.g. countActiveAdmins) directly without driving HTTP. It
// shares the same fakes/logger as env.handler, so a direct-helper assertion sees
// the same data as a request-driven one.
func (env *testEnv) server() *server {
	return &server{deps: env.deps}
}

// mintAuthToken generates a real PAT, stores its hash for userID, and returns
// the raw value to use as a Bearer credential.
func (env *testEnv) mintAuthToken(t *testing.T, userID string) string {
	t.Helper()
	raw, err := tenancy.GenerateToken()
	require.NoError(t, err)
	_, err = env.tokens.Create(context.Background(), tenancy.Token{
		UserID: userID, TokenHash: tenancy.HashToken(raw), Name: "auth",
	})
	require.NoError(t, err)
	return raw
}

// do issues a request with the given bearer token (empty = no auth header) and
// JSON body, returning the recorder.
func (env *testEnv) do(t *testing.T, method, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	return rec
}

// doRaw issues a request with a raw string body (for bad-JSON tests).
func (env *testEnv) doRaw(t *testing.T, method, path, bearer, raw string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(raw))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	return rec
}

func decodeBody[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), "body: %s", rec.Body.String())
	return v
}

// ---------------------------------------------------------------------------
// Authentication
// ---------------------------------------------------------------------------

func TestUnauthenticated(t *testing.T) {
	env := newTestEnv(t)

	t.Run("no header 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("unknown token 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", "lethe_bogus", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("non-token-shaped credential 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", "not-a-lethe-token", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// Tenants
// ---------------------------------------------------------------------------

func TestTenants(t *testing.T) {
	// Default env: AllowSelfProvision is OFF (the production default).
	env := newTestEnv(t)

	t.Run("member cannot create tenant 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tenants", env.memberTok,
			createTenantRequest{Slug: "nope", Name: "Nope"})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("admin create tenant 403 when self-provision off", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tenants", env.adminTok,
			createTenantRequest{Slug: "initech", Name: "Initech"})
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "tenant lifecycle is managed out-of-band")
	})

	t.Run("admin delete own tenant 403 when self-provision off", func(t *testing.T) {
		rec := env.do(t, http.MethodDelete, "/api/v1/tenants/"+env.tenantA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "tenant lifecycle is managed out-of-band")
	})

	t.Run("list returns only caller tenant", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tenants", env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		got := decodeBody[[]tenantDTO](t, rec)
		require.Len(t, got, 1)
		assert.Equal(t, env.tenantA.ID, got[0].ID)
	})

	t.Run("get own tenant 200", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tenants/"+env.tenantA.ID, env.memberTok, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("get other tenant 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tenants/"+env.tenantB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

// TestTenants_SelfProvisionOn covers the opt-in self-service mode where the
// tenant lifecycle endpoints are exercisable by a tenant-admin.
func TestTenants_SelfProvisionOn(t *testing.T) {
	env := newTestEnv(t, withSelfProvision())

	t.Run("admin creates tenant 201", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tenants", env.adminTok,
			createTenantRequest{Slug: "initech", Name: "Initech"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		got := decodeBody[tenantDTO](t, rec)
		assert.NotEmpty(t, got.ID)
		assert.Equal(t, "initech", got.Slug)
	})

	t.Run("member cannot create tenant 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tenants", env.memberTok,
			createTenantRequest{Slug: "nope", Name: "Nope"})
		require.Equal(t, http.StatusForbidden, rec.Code)
		// Distinct from the self-provision gate: this is the admin-role denial.
		assert.Contains(t, rec.Body.String(), "admin role required")
	})

	t.Run("create tenant slug with slash 400", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tenants", env.adminTok,
			createTenantRequest{Slug: "a/b", Name: "Slash"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "invalid slug")
	})

	t.Run("create tenant slug mixed-case 400", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tenants", env.adminTok,
			createTenantRequest{Slug: "Acme", Name: "Acme"})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "invalid slug")
	})

	t.Run("create tenant valid slug 201", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tenants", env.adminTok,
			createTenantRequest{Slug: "acme-prod", Name: "Acme Prod"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		got := decodeBody[tenantDTO](t, rec)
		assert.Equal(t, "acme-prod", got.Slug)
	})

	t.Run("delete other tenant 404", func(t *testing.T) {
		rec := env.do(t, http.MethodDelete, "/api/v1/tenants/"+env.tenantB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("admin deletes own tenant 204", func(t *testing.T) {
		// Use a throwaway tenant+admin so we don't break the shared env.
		ctx := context.Background()
		tc, _ := env.tenants.Create(ctx, tenancy.Tenant{Slug: "throw", Name: "Throw"})
		ac, _ := env.users.Create(ctx, tenancy.User{TenantID: tc.ID, Email: "a@throw", Role: "admin"})
		tok := env.mintAuthToken(t, ac.ID)
		rec := env.do(t, http.MethodDelete, "/api/v1/tenants/"+tc.ID, tok, nil)
		assert.Equal(t, http.StatusNoContent, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

func TestUsers(t *testing.T) {
	env := newTestEnv(t)

	t.Run("admin creates user in own tenant", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
			createUserRequest{Email: "new@acme", Role: "member"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		got := decodeBody[userDTO](t, rec)
		assert.Equal(t, env.tenantA.ID, got.TenantID)
		assert.Equal(t, "new@acme", got.Email)
	})

	t.Run("member cannot create user 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/users", env.memberTok,
			createUserRequest{Email: "x@acme"})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("invalid role 400", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
			createUserRequest{Email: "z@acme", Role: "superuser"})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("list scoped to tenant", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		got := decodeBody[[]userDTO](t, rec)
		for _, u := range got {
			assert.Equal(t, env.tenantA.ID, u.TenantID)
		}
	})

	t.Run("get cross-tenant user 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users/"+env.adminB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("get missing user 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users/does-not-exist", env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("member reads own-tenant user 200", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users/"+env.adminA.ID, env.memberTok, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("delete cross-tenant user 404", func(t *testing.T) {
		rec := env.do(t, http.MethodDelete, "/api/v1/users/"+env.adminB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// Tokens (create/list/revoke + secret hygiene)
// ---------------------------------------------------------------------------

func TestTokenLifecycle(t *testing.T) {
	env := newTestEnv(t)

	// Use a freshly-created user with no pre-existing token so the list
	// assertions are unambiguous. handleCreateUser now ATTACHES the new identity's
	// active-tenant membership (Phase 22, TEN-06), so the user is targetable by the
	// membership-gated handlers (TEN-05) with no manual seed.
	target := decodeBody[userDTO](t, env.do(t, http.MethodPost, "/api/v1/users", env.adminTok,
		createUserRequest{Email: "tokuser@acme", Role: "member"}))

	// Create.
	rec := env.do(t, http.MethodPost, "/api/v1/tokens", env.adminTok,
		createTokenRequest{UserID: target.ID, Name: "ci"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	created := decodeBody[createTokenResponse](t, rec)
	require.NotEmpty(t, created.ID)
	require.NotEmpty(t, created.Token, "raw token must be returned once on create")
	assert.True(t, strings.HasPrefix(created.Token, "lethe_"))

	// The stored hash matches the raw; the raw is never stored.
	stored, found, err := env.tokens.GetByID(context.Background(), created.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, tenancy.HashToken(created.Token), stored.TokenHash)
	assert.NotEqual(t, created.Token, stored.TokenHash)

	// The create response JSON must NOT contain the hash field or value.
	assert.NotContains(t, rec.Body.String(), stored.TokenHash)
	assert.NotContains(t, rec.Body.String(), "token_hash")

	// List by user — neither hash nor raw returned.
	rec = env.do(t, http.MethodGet, "/api/v1/tokens?user_id="+target.ID, env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), stored.TokenHash)
	assert.NotContains(t, rec.Body.String(), "token_hash")
	list := decodeBody[[]map[string]any](t, rec)
	require.Len(t, list, 1)
	_, hasHash := list[0]["token_hash"]
	assert.False(t, hasHash)
	_, hasRaw := list[0]["token"]
	assert.False(t, hasRaw, "list must not expose any raw token")

	// Revoke.
	rec = env.do(t, http.MethodDelete, "/api/v1/tokens/"+created.ID, env.adminTok, nil)
	require.Equal(t, http.StatusNoContent, rec.Code)
	_, found, err = env.tokens.GetByID(context.Background(), created.ID)
	require.NoError(t, err)
	assert.False(t, found)

	// Secret hygiene: neither the raw token nor the hash appears in the logs.
	logs := env.logBuf.String()
	assert.NotContains(t, logs, created.Token)
	assert.NotContains(t, logs, stored.TokenHash)
}

func TestTokenAuthorization(t *testing.T) {
	env := newTestEnv(t)

	t.Run("member cannot mint token 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tokens", env.memberTok,
			createTokenRequest{UserID: env.memberA.ID, Name: "x"})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("cannot mint token for cross-tenant user 404", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tokens", env.adminTok,
			createTokenRequest{UserID: env.adminB.ID, Name: "x"})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("missing user_id 400", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/tokens", env.adminTok,
			createTokenRequest{Name: "x"})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("list tokens for cross-tenant user 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens?user_id="+env.adminB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("admin list tokens without user_id returns org-wide list", func(t *testing.T) {
		// No user_id + admin caller now returns the entire tenant's tokens (org-wide
		// listing), not a 400. Org-wide coverage (owner_email, scoping, role gate)
		// lives in TestListTokensOrgWide; here we just assert the dispatch is 200.
		rec := env.do(t, http.MethodGet, "/api/v1/tokens", env.adminTok, nil)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

// ---------------------------------------------------------------------------
// Repos
// ---------------------------------------------------------------------------

func TestRepos(t *testing.T) {
	env := newTestEnv(t)

	var repoID string
	t.Run("admin creates repo", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok,
			createRepoRequest{Path: "team/app", Upstream: "https://git.acme/app.git"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		got := decodeBody[repoDTO](t, rec)
		assert.Equal(t, env.tenantA.ID, got.TenantID)
		repoID = got.ID
	})

	t.Run("member cannot create repo 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.memberTok,
			createRepoRequest{Path: "x", Upstream: "y"})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("get own repo 200", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoID, env.memberTok, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("cross-tenant get repo 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos/"+repoID, env.otherTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("list scoped to tenant B (empty)", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/repos", env.otherTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		got := decodeBody[[]repoDTO](t, rec)
		assert.Empty(t, got)
	})

	t.Run("delete repo 204", func(t *testing.T) {
		rec := env.do(t, http.MethodDelete, "/api/v1/repos/"+repoID, env.adminTok, nil)
		assert.Equal(t, http.StatusNoContent, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// Grants
// ---------------------------------------------------------------------------

func TestGrants(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "p", Upstream: "u"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "pb", Upstream: "ub"})
	require.NoError(t, err)

	var grantID string
	t.Run("admin grants read", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/grants", env.adminTok,
			createGrantRequest{UserID: env.memberA.ID, RepoID: repoA.ID, Permission: "read"})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		got := decodeBody[grantDTO](t, rec)
		assert.Equal(t, "read", got.Permission)
		grantID = got.ID
	})

	t.Run("member cannot grant 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/grants", env.memberTok,
			createGrantRequest{UserID: env.memberA.ID, RepoID: repoA.ID, Permission: "read"})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("grant to cross-tenant repo 404", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/grants", env.adminTok,
			createGrantRequest{UserID: env.memberA.ID, RepoID: repoB.ID, Permission: "read"})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("grant for cross-tenant user 404", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/grants", env.adminTok,
			createGrantRequest{UserID: env.adminB.ID, RepoID: repoA.ID, Permission: "read"})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("invalid permission 400", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/grants", env.adminTok,
			createGrantRequest{UserID: env.memberA.ID, RepoID: repoA.ID, Permission: "execute"})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("list grants by user", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/grants?user_id="+env.memberA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		got := decodeBody[[]grantDTO](t, rec)
		require.Len(t, got, 1)
		assert.Equal(t, grantID, got[0].ID)
	})

	t.Run("delete grant 204", func(t *testing.T) {
		rec := env.do(t, http.MethodDelete, "/api/v1/grants/"+grantID+"?user_id="+env.memberA.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNoContent, rec.Code)
	})

	t.Run("delete grant cross-tenant user 404", func(t *testing.T) {
		rec := env.do(t, http.MethodDelete, "/api/v1/grants/whatever?user_id="+env.adminB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("delete grant missing user_id 400", func(t *testing.T) {
		rec := env.do(t, http.MethodDelete, "/api/v1/grants/whatever", env.adminTok, nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// Input validation
// ---------------------------------------------------------------------------

func TestBadJSON(t *testing.T) {
	// Self-provision ON so the tenant-create gate does not short-circuit body
	// validation (these cases assert the decode/validation 400s, not the gate).
	env := newTestEnv(t, withSelfProvision())

	t.Run("malformed json 400", func(t *testing.T) {
		rec := env.doRaw(t, http.MethodPost, "/api/v1/tenants", env.adminTok, "{not json")
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("empty body 400", func(t *testing.T) {
		rec := env.doRaw(t, http.MethodPost, "/api/v1/tenants", env.adminTok, "")
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("unknown field 400", func(t *testing.T) {
		rec := env.doRaw(t, http.MethodPost, "/api/v1/tenants", env.adminTok,
			`{"slug":"x","name":"y","secret":"z"}`)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("missing required slug 400", func(t *testing.T) {
		rec := env.doRaw(t, http.MethodPost, "/api/v1/tenants", env.adminTok, `{"name":"y"}`)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

// TestBasicAuthTransport verifies the API also accepts a PAT via HTTP Basic
// auth (git's transport), since it reuses auth.Middleware.
func TestBasicAuthTransport(t *testing.T) {
	env := newTestEnv(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
	req.SetBasicAuth("git", env.adminTok) // token in password field
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

// TestNewServerPanics verifies fail-closed construction.
func TestNewServerPanics(t *testing.T) {
	t.Run("missing service", func(t *testing.T) {
		assert.Panics(t, func() {
			NewServer(Deps{Resolver: &fakeResolver{}})
		})
	})
	t.Run("missing auth", func(t *testing.T) {
		assert.Panics(t, func() {
			NewServer(Deps{
				Tenants: newFakeTenants(), Users: newFakeUsers(), Tokens: newFakeTokens(),
				Repos: newFakeRepos(), Grants: newFakeGrants(),
			})
		})
	})
}

// ensure the discard logger path in NewServer is exercised (nil logger). Uses
// the newServer seam with a synthetic dist FS so it does not depend on a real
// Vite build (NewServer's only added behaviour is rooting the embedded FS,
// covered by TestNewServerEmbedsConsole).
func TestNilLoggerTolerated(t *testing.T) {
	env := newTestEnv(t)
	h := newServer(Deps{
		Tenants: env.tenants, Users: env.users, Tokens: env.tokens,
		Repos: env.repos, Grants: env.grants,
		Resolver: &fakeResolver{tokens: env.tokens, users: env.users, tenants: env.tenants},
		Logger:   nil,
	}, fakeDistFS())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
	req.Header.Set("Authorization", "Bearer "+env.adminTok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	_ = io.Discard
}
