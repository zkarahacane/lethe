package api

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// countingRepos decorates a RepoService and counts GetByID invocations. It backs
// the assertion that the admin grants matrix (handleListGrants) does NOT perform
// a per-grant repo lookup, while /me does (D-03). It is a transparent pass-through
// for every other method so the wired handlers behave identically.
type countingRepos struct {
	inner   RepoService
	mu      sync.Mutex
	getByID int
}

func (c *countingRepos) Create(ctx context.Context, repo tenancy.Repo) (*tenancy.Repo, error) {
	return c.inner.Create(ctx, repo)
}

func (c *countingRepos) GetByID(ctx context.Context, id string) (*tenancy.Repo, bool, error) {
	c.mu.Lock()
	c.getByID++
	c.mu.Unlock()
	return c.inner.GetByID(ctx, id)
}

func (c *countingRepos) ListByTenant(ctx context.Context, tenantID string) ([]tenancy.Repo, error) {
	return c.inner.ListByTenant(ctx, tenantID)
}

func (c *countingRepos) Update(ctx context.Context, repo tenancy.Repo) (*tenancy.Repo, error) {
	return c.inner.Update(ctx, repo)
}

func (c *countingRepos) Delete(ctx context.Context, id string) error {
	return c.inner.Delete(ctx, id)
}

func (c *countingRepos) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getByID
}

// meGrantsResponse decodes only the grants array of /me, enough to assert the
// repo_path enrichment carried by each grant DTO.
type meGrantsResponse struct {
	Grants []grantDTO `json:"grants"`
}

// TestHandleMeRepoPath proves the D-03 enrichment: /me grants carry repo_path via
// a tenant-scoped per-grant join, deleted-repo grants degrade to "", and no
// upstream/credential is ever serialized on the /me path.
func TestHandleMeRepoPath(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// A repo the member holds a grant to. Its Upstream is a recognizable sentinel
	// so the no-leak assertion can detect it if it ever reaches the wire.
	repoA, err := env.repos.Create(ctx, tenancy.Repo{
		TenantID: env.tenantA.ID,
		Path:     "team/billing",
		Upstream: "https://secret-upstream.internal/billing.git",
	})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{
		UserID: env.memberA.ID, RepoID: repoA.ID, Permission: tenancy.PermissionRead,
	})
	require.NoError(t, err)

	t.Run("each grant carries its repo path", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[meGrantsResponse](t, rec)
		require.Len(t, got.Grants, 1)
		assert.Equal(t, repoA.Path, got.Grants[0].RepoPath, "the grant must carry the repo's path")
		assert.Equal(t, repoA.ID, got.Grants[0].RepoID)
	})

	t.Run("response never exposes upstream or any credential", func(t *testing.T) {
		rec := env.do(t, http.MethodGet, "/api/v1/me", env.memberTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		body := rec.Body.String()
		assert.NotContains(t, body, "upstream", "the /me body must not carry an upstream key")
		assert.NotContains(t, body, "secret-upstream.internal", "the upstream value must never reach the wire")
		assert.NotContains(t, body, "credential", "the /me body must not carry a credential key")
	})

	t.Run("a deleted repo for a held grant degrades to an empty path (not a 500)", func(t *testing.T) {
		// Mint a grant referencing a repo id that does not resolve (deleted repo),
		// for the admin user so we can isolate it on /me.
		_, err := env.grants.Create(ctx, tenancy.Grant{
			UserID: env.adminA.ID, RepoID: "repo-deleted", Permission: tenancy.PermissionRead,
		})
		require.NoError(t, err)

		rec := env.do(t, http.MethodGet, "/api/v1/me", env.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got := decodeBody[meGrantsResponse](t, rec)
		require.Len(t, got.Grants, 1)
		assert.Equal(t, "repo-deleted", got.Grants[0].RepoID)
		assert.Equal(t, "", got.Grants[0].RepoPath, "a grant to a missing repo yields an empty path, never an error")
	})
}

// TestListGrantsNoRepoJoin proves the admin grants matrix path (handleListGrants)
// stays byte-stable: it does NOT perform the per-grant repo lookup (uses the
// unchanged toGrantDTO), so its grant objects carry repo_path == "" and no
// GetByID is invoked while serving it (T-18-01-T).
func TestListGrantsNoRepoJoin(t *testing.T) {
	counting := &countingRepos{}
	env := newTestEnv(t, func(d *Deps) {
		counting.inner = d.Repos
		d.Repos = counting
	})
	ctx := context.Background()

	repoA, err := env.repos.Create(ctx, tenancy.Repo{
		TenantID: env.tenantA.ID, Path: "team/app", Upstream: "u",
	})
	require.NoError(t, err)
	_, err = env.grants.Create(ctx, tenancy.Grant{
		UserID: env.memberA.ID, RepoID: repoA.ID, Permission: tenancy.PermissionRead,
	})
	require.NoError(t, err)

	before := counting.count()
	rec := env.do(t, http.MethodGet, "/api/v1/grants", env.adminTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeBody[[]grantDTO](t, rec)
	require.NotEmpty(t, got, "the admin matrix returns the tenant's grants")
	for _, g := range got {
		assert.Equal(t, "", g.RepoPath, "the admin matrix path must not enrich repo_path (toGrantDTO unchanged)")
	}
	assert.Equal(t, before, counting.count(),
		"handleListGrants must not invoke a per-grant GetByID (the admin matrix join is unchanged)")
}
