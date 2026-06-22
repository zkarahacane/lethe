package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/crypto"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// withSettings sets the boot-captured /settings facts on the test server's
// Deps so the settings handler has something to echo — mirroring how main.go
// passes the resolved boot facts in. The env reads stay in main.go in
// production; here the test plays the role of main.go.
func withSettings() envOption {
	return func(d *Deps) {
		d.PublicURL = "https://lethe.example.com"
		d.GitListener = ":8080"
		d.ManagementListener = ":8081"
		d.TLSMode = "TLS terminated at ingress"
		d.TokenDefaultExpiry = "no expiry unless set at creation"
		d.TokenRotationReminder = "manual rotation; no automatic expiry"
	}
}

// withCredentialKey sets a derived credential key on the test server's Deps so
// the repo create/edit credential-encryption path is exercisable. In production
// main.go derives this once from LETHE_SECRET; the api package never sees the
// raw master.
func withCredentialKey(t *testing.T) envOption {
	t.Helper()
	key, err := crypto.DeriveCredentialKey([]byte("test-master-secret"))
	require.NoError(t, err)
	return func(d *Deps) { d.CredentialKey = key }
}

// ---------------------------------------------------------------------------
// GET /api/v1/stats — tenant-scoped per-org counts (D-06, MGMT-02)
// ---------------------------------------------------------------------------

func TestStats(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Tenant A: 2 repos, the seeded admin+member users (2), tokens (admin auth +
	// member auth already minted by newTestEnv), and grants of both permissions.
	repoA1, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u1"})
	require.NoError(t, err)
	repoA2, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/api", Upstream: "u2"})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repoA1.ID, Permission: tenancy.PermissionRead})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repoA2.ID, Permission: tenancy.PermissionWrite})
	require.NoError(t, err)

	// Tenant B noise that must NEVER be counted for tenant A.
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "b/repo", Upstream: "ub"})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.adminB.ID, RepoID: repoB.ID, Permission: tenancy.PermissionWrite})
	require.NoError(t, err)

	// An expired token and an active (no-expiry) token for the admin in tenant A.
	past := time.Now().Add(-time.Hour)
	_, err = env.tokens.Create(ctx, tenancy.Token{
		UserID: env.adminA.ID, TokenHash: tenancy.HashToken("rawexpired"), Name: "expired", ExpiresAt: &past,
	})
	require.NoError(t, err)
	future := time.Now().Add(time.Hour)
	_, err = env.tokens.Create(ctx, tenancy.Token{
		UserID: env.adminA.ID, TokenHash: tenancy.HashToken("rawactive"), Name: "active", ExpiresAt: &future,
	})
	require.NoError(t, err)

	t.Run("member can read tenant-scoped stats (no admin gate)", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/stats", env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[statsDTO](t, rec)

		assert.Equal(t, 2, got.Repos, "only tenant A's two repos")
		assert.Equal(t, 2, got.Users, "only tenant A's admin + member")
		// Active tokens: the two auth tokens minted for adminA/memberA (no expiry)
		// plus the explicit future-expiry token = 3; expired = 1.
		assert.GreaterOrEqual(t, got.ActiveTokens, 3)
		assert.Equal(t, 1, got.ExpiredTokens, "exactly one past-expiry token in tenant A")
		assert.Equal(t, 1, got.Grants.Read, "one read grant in tenant A")
		assert.Equal(t, 1, got.Grants.Write, "one write grant in tenant A")
	})

	t.Run("tenant A stats never count tenant B resources", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/stats", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		gotA := decodeBody[statsDTO](t, rec)

		recB := env.do(t, http.MethodGet, "/api/v1/stats", env.otherTok, nil)
		require.Equal(t, http.StatusOK, recB.Code, recB.Body.String())
		gotB := decodeBody[statsDTO](t, recB)

		// Tenant B sees its single repo + admin + write grant; tenant A sees more.
		assert.Equal(t, 1, gotB.Repos)
		assert.Equal(t, 1, gotB.Users)
		assert.Equal(t, 0, gotB.Grants.Read)
		assert.Equal(t, 1, gotB.Grants.Write)
		assert.NotEqual(t, gotA.Repos, gotB.Repos, "the two tenants must report distinct repo counts")
	})

	t.Run("unauthenticated returns 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/stats", "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// GET /api/v1/settings — boot-captured config facts, env-free at request time
// (D-07, MGMT-03, success criterion #1)
// ---------------------------------------------------------------------------

func TestSettings(t *testing.T) {
	env := newTestEnv(t, withSettings())

	t.Run("settings echoes boot-captured Deps facts", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/settings", env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[settingsDTO](t, rec)

		assert.Equal(t, "https://lethe.example.com", got.PublicURL)
		assert.Equal(t, ":8080", got.GitListener)
		assert.Equal(t, ":8081", got.ManagementListener)
		assert.Equal(t, "TLS terminated at ingress", got.TLSMode)
		assert.Equal(t, "no expiry unless set at creation", got.TokenPolicy.DefaultExpiry)
		assert.Equal(t, "manual rotation; no automatic expiry", got.TokenPolicy.RotationReminder)
	})

	t.Run("settings is readable by any authenticated user (no admin gate)", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/settings", env.adminTok, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("unauthenticated returns 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/settings", "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

// TestSettingsHandlerIsEnvFree is the structural guarantee for D-07: the
// settings response is built only from Deps; an empty Deps yields empty values
// (it never reaches for os.Getenv at request time). A grep gate in the plan
// asserts the same at the source level; this proves it behaviorally.
func TestSettingsHandlerIsEnvFree(t *testing.T) {
	// No withSettings() — Deps settings fields are their zero values.
	env := newTestEnv(t)
	rec := env.do(t, http.MethodGet, "/api/v1/settings", env.memberTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeBody[settingsDTO](t, rec)
	assert.Empty(t, got.PublicURL, "with no boot facts the handler reports empty, never re-reading env")
	assert.Empty(t, got.GitListener)
	assert.Empty(t, got.ManagementListener)
}

// ---------------------------------------------------------------------------
// GET /api/v1/grants — matrix (tenant-wide), repo-scoped, and user-scoped (D-08)
// ---------------------------------------------------------------------------

func TestListGrantsMatrix(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	repoA, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "a/app", Upstream: "u"})
	require.NoError(t, err)
	repoA2, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "a/api", Upstream: "u2"})
	require.NoError(t, err)
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "b/app", Upstream: "ub"})
	require.NoError(t, err)

	gA1, err := env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repoA.ID, Permission: tenancy.PermissionRead})
	require.NoError(t, err)
	gA2, err := env.grants.Create(ctx, tenancy.Grant{UserID: env.adminA.ID, RepoID: repoA2.ID, Permission: tenancy.PermissionWrite})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.adminB.ID, RepoID: repoB.ID, Permission: tenancy.PermissionWrite})
	require.NoError(t, err)

	t.Run("no params returns the tenant-wide matrix (only tenant A grants)", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/grants", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]grantDTO](t, rec)
		require.Len(t, got, 2, "tenant A has exactly two grants; tenant B's is excluded")
		ids := map[string]bool{}
		for _, g := range got {
			ids[g.ID] = true
		}
		assert.True(t, ids[gA1.ID])
		assert.True(t, ids[gA2.ID])
	})

	t.Run("repo_id returns that repo's grants", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/grants?repo_id="+repoA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]grantDTO](t, rec)
		require.Len(t, got, 1)
		assert.Equal(t, gA1.ID, got[0].ID)
	})

	t.Run("repo_id for a cross-tenant repo returns 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/grants?repo_id="+repoB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("user_id keeps the existing per-user behavior", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/grants?user_id="+env.memberA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]grantDTO](t, rec)
		require.Len(t, got, 1)
		assert.Equal(t, gA1.ID, got[0].ID)
	})

	t.Run("user_id for a cross-tenant user returns 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/grants?user_id="+env.adminB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("unauthenticated returns 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/grants", "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// POST/PATCH /api/v1/repos — upstream-credential encryption (D-04, MGMT-06)
// ---------------------------------------------------------------------------

func TestRepoCredential(t *testing.T) {
	env := newTestEnv(t, withCredentialKey(t))

	t.Run("token repo stores encrypted credential, never serialized", func(t *testing.T) {
		rawToken := "ghp_secrettoken1234567890"
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok, createRepoRequest{
			Path:               "team/private",
			Upstream:           "https://git.acme/private.git",
			UpstreamAuthType:   "token",
			UpstreamCredential: rawToken,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		// The response JSON must never carry the credential field or the raw token.
		body := rec.Body.String()
		assert.NotContains(t, body, "upstream_credential", "repoDTO must not carry the credential field (D-04)")
		assert.NotContains(t, body, rawToken, "the raw token must never appear in the response")

		got := decodeBody[repoDTO](t, rec)
		assert.Equal(t, "team/private", got.Path)

		// The stored credential must be ciphertext (!= raw) and the auth type token.
		stored, found, err := env.repos.GetByID(context.Background(), got.ID)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "token", stored.UpstreamAuthType)
		require.NotEmpty(t, stored.UpstreamCredential, "a token repo must persist a credential")
		assert.NotEqual(t, []byte(rawToken), stored.UpstreamCredential, "stored credential must be encrypted")
		assert.NotContains(t, string(stored.UpstreamCredential), rawToken, "ciphertext must not contain the plaintext")
	})

	t.Run("public repo stores nil credential", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok, createRepoRequest{
			Path:             "team/public",
			Upstream:         "https://git.acme/public.git",
			UpstreamAuthType: "public",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		got := decodeBody[repoDTO](t, rec)
		stored, found, err := env.repos.GetByID(context.Background(), got.ID)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "public", stored.UpstreamAuthType)
		assert.Empty(t, stored.UpstreamCredential, "a public repo carries no credential")
	})

	t.Run("default (no auth type) is public", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok, createRepoRequest{
			Path:     "team/default",
			Upstream: "https://git.acme/default.git",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		got := decodeBody[repoDTO](t, rec)
		stored, _, _ := env.repos.GetByID(context.Background(), got.ID)
		assert.Empty(t, stored.UpstreamCredential)
	})

	t.Run("token auth type with empty credential is 400", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok, createRepoRequest{
			Path:             "team/missingcred",
			Upstream:         "https://git.acme/x.git",
			UpstreamAuthType: "token",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("ssh_key auth type is rejected with 400 (D-01)", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok, createRepoRequest{
			Path:               "team/ssh",
			Upstream:           "https://git.acme/x.git",
			UpstreamAuthType:   "ssh_key",
			UpstreamCredential: "irrelevant",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("member cannot create a repo 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.memberTok, createRepoRequest{
			Path:             "team/x",
			Upstream:         "https://git.acme/x.git",
			UpstreamAuthType: "public",
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("get repo never serializes the credential", func(t *testing.T) {
		rawToken := "ghp_anothersecret999"
		rec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok, createRepoRequest{
			Path:               "team/getcred",
			Upstream:           "https://git.acme/getcred.git",
			UpstreamAuthType:   "token",
			UpstreamCredential: rawToken,
		})
		require.Equal(t, http.StatusCreated, rec.Code)
		created := decodeBody[repoDTO](t, rec)

		getRec := env.do(t, http.MethodGet, "/api/v1/repos/"+created.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, getRec.Code)
		assert.NotContains(t, getRec.Body.String(), "upstream_credential")
		assert.NotContains(t, getRec.Body.String(), rawToken)
	})
}

// TestRepoEdit covers PATCH /api/v1/repos/{id}: path read-only, credential
// rotation, admin gate.
func TestRepoEdit(t *testing.T) {
	env := newTestEnv(t, withCredentialKey(t))

	// Seed a token repo to edit.
	createRec := env.do(t, http.MethodPost, "/api/v1/repos", env.adminTok, createRepoRequest{
		Path:               "team/editme",
		Upstream:           "https://git.acme/editme.git",
		UpstreamAuthType:   "token",
		UpstreamCredential: "ghp_original",
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	repo := decodeBody[repoDTO](t, createRec)
	origCipher := func() []byte {
		stored, _, _ := env.repos.GetByID(context.Background(), repo.ID)
		return stored.UpstreamCredential
	}()

	t.Run("admin rotates the credential", func(t *testing.T) {
		rec := env.do(t, http.MethodPatch, "/api/v1/repos/"+repo.ID, env.adminTok, editRepoRequest{
			Upstream:           "https://git.acme/editme.git",
			UpstreamAuthType:   "token",
			UpstreamCredential: "ghp_rotated",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "upstream_credential")
		assert.NotContains(t, rec.Body.String(), "ghp_rotated")
		stored, _, _ := env.repos.GetByID(context.Background(), repo.ID)
		assert.NotEqual(t, origCipher, stored.UpstreamCredential, "rotation must change the stored ciphertext")
		assert.Equal(t, "token", stored.UpstreamAuthType)
	})

	t.Run("blank token credential preserves the stored ciphertext (CR-03)", func(t *testing.T) {
		// Capture the ciphertext currently on the repo (post-rotation: ghp_rotated).
		before, _, _ := env.repos.GetByID(context.Background(), repo.ID)
		require.NotEmpty(t, before.UpstreamCredential, "precondition: a token credential is stored")

		// Edit ONLY the upstream URL, leaving the credential blank (the UI's "leave
		// blank to keep" contract). This must NOT 400 and must NOT overwrite the
		// stored ciphertext.
		rec := env.do(t, http.MethodPatch, "/api/v1/repos/"+repo.ID, env.adminTok, editRepoRequest{
			Upstream:         "https://git.acme/editme-renamed-upstream.git",
			UpstreamAuthType: "token",
			// UpstreamCredential intentionally omitted (blank).
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "upstream_credential")
		stored, _, _ := env.repos.GetByID(context.Background(), repo.ID)
		assert.Equal(t, before.UpstreamCredential, stored.UpstreamCredential,
			"a blank credential on a token edit must preserve the stored ciphertext")
		assert.Equal(t, "token", stored.UpstreamAuthType)
		assert.Equal(t, "https://git.acme/editme-renamed-upstream.git", stored.Upstream)
	})

	t.Run("editing to public clears the credential", func(t *testing.T) {
		rec := env.do(t, http.MethodPatch, "/api/v1/repos/"+repo.ID, env.adminTok, editRepoRequest{
			Upstream:         "https://git.acme/editme.git",
			UpstreamAuthType: "public",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		stored, _, _ := env.repos.GetByID(context.Background(), repo.ID)
		assert.Empty(t, stored.UpstreamCredential)
		assert.Equal(t, "public", stored.UpstreamAuthType)
	})

	t.Run("member cannot edit a repo 403", func(t *testing.T) {
		rec := env.do(t, http.MethodPatch, "/api/v1/repos/"+repo.ID, env.memberTok, editRepoRequest{
			Upstream:         "https://git.acme/editme.git",
			UpstreamAuthType: "public",
		})
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("editing a cross-tenant repo 404", func(t *testing.T) {
		rec := env.do(t, http.MethodPatch, "/api/v1/repos/"+repo.ID, env.otherTok, editRepoRequest{
			Upstream:         "https://git.acme/editme.git",
			UpstreamAuthType: "public",
		})
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("changing the path is rejected (path read-only on edit)", func(t *testing.T) {
		rec := env.do(t, http.MethodPatch, "/api/v1/repos/"+repo.ID, env.adminTok, editRepoRequest{
			Path:             "team/renamed",
			Upstream:         "https://git.acme/editme.git",
			UpstreamAuthType: "public",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "path is read-only on edit (D-14)")
		// Ensure the original path is unchanged.
		stored, _, _ := env.repos.GetByID(context.Background(), repo.ID)
		assert.Equal(t, "team/editme", stored.Path)
	})

	_ = strings.TrimSpace
}

// ---------------------------------------------------------------------------
// GET /api/v1/users — member-activity counts (token_count, grant_count)
// ---------------------------------------------------------------------------

// TestListUsersCounts verifies the users-list response enriches each user with
// token_count and grant_count, computed from tenant-wide aggregate fetches and
// never leaking across tenants.
func TestListUsersCounts(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// memberA: 2 extra tokens (newTestEnv already minted 1 auth token) + 2 grants.
	repo1, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u1"})
	require.NoError(t, err)
	repo2, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantA.ID, Path: "team/api", Upstream: "u2"})
	require.NoError(t, err)
	_, err = env.tokens.Create(ctx, tenancy.Token{UserID: env.memberA.ID, TokenHash: tenancy.HashToken("m1"), Name: "m1"})
	require.NoError(t, err)
	_, err = env.tokens.Create(ctx, tenancy.Token{UserID: env.memberA.ID, TokenHash: tenancy.HashToken("m2"), Name: "m2"})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repo1.ID, Permission: tenancy.PermissionRead})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.memberA.ID, RepoID: repo2.ID, Permission: tenancy.PermissionWrite})
	require.NoError(t, err)

	// Tenant B noise that must NEVER be counted into tenant A's totals.
	repoB, err := env.repos.Create(ctx, tenancy.Repo{TenantID: env.tenantB.ID, Path: "b/repo", Upstream: "ub"})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{UserID: env.adminB.ID, RepoID: repoB.ID, Permission: tenancy.PermissionWrite})
	require.NoError(t, err)
	_, err = env.tokens.Create(ctx, tenancy.Token{UserID: env.adminB.ID, TokenHash: tenancy.HashToken("b1"), Name: "b1"})
	require.NoError(t, err)

	t.Run("list includes per-user counts", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]userDTO](t, rec)

		byID := map[string]userDTO{}
		for _, u := range got {
			byID[u.ID] = u
		}
		// memberA: 1 auth token + 2 created = 3 tokens; 2 grants.
		assert.Equal(t, 3, byID[env.memberA.ID].TokenCount, "memberA token_count")
		assert.Equal(t, 2, byID[env.memberA.ID].GrantCount, "memberA grant_count")
		// adminA: 1 auth token, 0 grants.
		assert.Equal(t, 1, byID[env.adminA.ID].TokenCount, "adminA token_count")
		assert.Equal(t, 0, byID[env.adminA.ID].GrantCount, "adminA grant_count")
	})

	t.Run("counts never leak across tenants", func(t *testing.T) {
		// Tenant B's admin sees only tenant B's own counts; tenant A's noise is
		// invisible and vice versa.
		rec := env.do(t, http.MethodGet, "/api/v1/users", env.otherTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]userDTO](t, rec)
		require.Len(t, got, 1, "tenant B has exactly one user")
		assert.Equal(t, env.adminB.ID, got[0].ID)
		// adminB: 1 auth token + 1 created = 2 tokens; 1 grant. The tenant-A token
		// and grant counts must not bleed in.
		assert.Equal(t, 2, got[0].TokenCount)
		assert.Equal(t, 1, got[0].GrantCount)
	})

	t.Run("single-user GET carries the same counts", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/users/"+env.memberA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[userDTO](t, rec)
		assert.Equal(t, 3, got.TokenCount)
		assert.Equal(t, 2, got.GrantCount)
	})
}

// ---------------------------------------------------------------------------
// GET /api/v1/tokens — org-wide listing with owner_email (admin) / self (member)
// ---------------------------------------------------------------------------

// TestListTokensOrgWide verifies the org-wide token listing: admin with no
// user_id gets every tenant token enriched with owner_email; a member with no
// user_id gets only their own; the ?user_id filter still works; role is enforced
// on the explicit per-user path; and no hash ever appears.
func TestListTokensOrgWide(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Give adminA and memberA a named token each (on top of the auth tokens).
	adminTokenRec, err := env.tokens.Create(ctx, tenancy.Token{UserID: env.adminA.ID, TokenHash: tenancy.HashToken("a-ci"), Name: "a-ci"})
	require.NoError(t, err)
	_, err = env.tokens.Create(ctx, tenancy.Token{UserID: env.memberA.ID, TokenHash: tenancy.HashToken("m-ci"), Name: "m-ci"})
	require.NoError(t, err)
	// Tenant B token that must NEVER appear in tenant A's org-wide list.
	_, err = env.tokens.Create(ctx, tenancy.Token{UserID: env.adminB.ID, TokenHash: tenancy.HashToken("b-ci"), Name: "b-ci"})
	require.NoError(t, err)

	t.Run("admin no user_id returns all tenant tokens with owner_email", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]tokenDTO](t, rec)

		// Tenant A tokens: adminA auth + a-ci (2) and memberA auth + m-ci (2) = 4.
		// adminB's b-ci must be excluded.
		require.Len(t, got, 4, "exactly tenant A's four tokens")
		for _, tok := range got {
			require.NotEmpty(t, tok.OwnerEmail, "every org-wide token carries owner_email")
			switch tok.UserID {
			case env.adminA.ID:
				assert.Equal(t, "admin@acme", tok.OwnerEmail)
			case env.memberA.ID:
				assert.Equal(t, "member@acme", tok.OwnerEmail)
			default:
				t.Fatalf("unexpected cross-tenant token owner %q", tok.UserID)
			}
		}
		// No hash, no raw secret, anywhere in the org-wide body.
		assert.NotContains(t, rec.Body.String(), "token_hash")
		assert.NotContains(t, rec.Body.String(), tenancy.HashToken("a-ci"))
	})

	t.Run("member no user_id returns only own tokens (no owner_email)", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens", env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]tokenDTO](t, rec)

		// memberA auth + m-ci = 2; every token is the member's own.
		require.Len(t, got, 2)
		for _, tok := range got {
			assert.Equal(t, env.memberA.ID, tok.UserID)
			assert.Empty(t, tok.OwnerEmail, "owner_email omitted on the self path")
		}
		// owner_email is omitempty: absent from the wire entirely.
		assert.NotContains(t, rec.Body.String(), "owner_email")
	})

	t.Run("admin user_id filter still scopes to that user", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens?user_id="+env.adminA.ID, env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]tokenDTO](t, rec)
		require.Len(t, got, 2, "adminA auth + a-ci")
		for _, tok := range got {
			assert.Equal(t, env.adminA.ID, tok.UserID)
		}
		assert.Equal(t, adminTokenRec.UserID, env.adminA.ID)
	})

	t.Run("member cannot list another user's tokens via user_id 403", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens?user_id="+env.adminA.ID, env.memberTok, nil)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("member can list own tokens via user_id", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens?user_id="+env.memberA.ID, env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]tokenDTO](t, rec)
		require.Len(t, got, 2)
	})

	t.Run("cross-tenant user_id 404", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens?user_id="+env.adminB.ID, env.adminTok, nil)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})

	t.Run("admin org-wide list never includes another tenant's tokens", func(t *testing.T) {
		// Tenant B admin lists org-wide: only b-ci + adminB auth = 2, all owned by B.
		rec := env.do(t, http.MethodGet, "/api/v1/tokens", env.otherTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[[]tokenDTO](t, rec)
		require.Len(t, got, 2)
		for _, tok := range got {
			assert.Equal(t, env.adminB.ID, tok.UserID)
			assert.Equal(t, "admin@globex", tok.OwnerEmail)
		}
	})

	t.Run("unauthenticated 401", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/tokens", "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}
