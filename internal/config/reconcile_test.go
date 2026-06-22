package config_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// declared returns a small two-tenant declaration used across the tests.
func declared() *config.TenantsConfig {
	return &config.TenantsConfig{
		Tenants: []config.TenantDecl{
			{
				Slug: "acme",
				Name: "Acme Corp",
				Repos: []config.RepoDecl{
					{Path: "payments/api", Upstream: "https://github.com/acme/payments.git"},
					{Path: "web", Upstream: "https://github.com/acme/web.git"},
				},
			},
			{
				Slug:  "globex",
				Name:  "Globex",
				Repos: []config.RepoDecl{{Path: "core", Upstream: "https://github.com/globex/core.git"}},
			},
		},
	}
}

func TestReconcile_CreatesThenIdempotent(t *testing.T) {
	pool := skipIfNoPostgres(t)
	ctx := context.Background()

	tenantRepo := tenancy.NewTenantRepo(pool)
	repoRepo := tenancy.NewRepoRepo(pool)
	doc := declared()

	// First run creates everything.
	res, err := config.Reconcile(ctx, pool, tenantRepo, repoRepo, doc, config.ReconcileOptions{})
	require.NoError(t, err)
	require.Equal(t, 2, res.TenantsCreated)
	require.Equal(t, 3, res.ReposCreated)
	require.Equal(t, 0, res.ReposUpdated)
	require.Equal(t, 0, res.ReposUnchanged)

	// Second run with the SAME input is a no-op (hard requirement).
	res2, err := config.Reconcile(ctx, pool, tenantRepo, repoRepo, doc, config.ReconcileOptions{})
	require.NoError(t, err)
	require.Equal(t, 0, res2.TenantsCreated)
	require.Equal(t, 2, res2.TenantsUnchanged)
	require.Equal(t, 0, res2.ReposCreated)
	require.Equal(t, 0, res2.ReposUpdated)
	require.Equal(t, 3, res2.ReposUnchanged)

	// Verify the registry resolves as declared.
	tn, found, err := tenantRepo.GetBySlug(ctx, "acme")
	require.NoError(t, err)
	require.True(t, found)
	rp, found, err := repoRepo.GetByPath(ctx, tn.ID, "payments/api")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "https://github.com/acme/payments.git", rp.Upstream)
}

func TestReconcile_UpdatesChangedUpstreamStableID(t *testing.T) {
	pool := skipIfNoPostgres(t)
	ctx := context.Background()

	tenantRepo := tenancy.NewTenantRepo(pool)
	repoRepo := tenancy.NewRepoRepo(pool)

	_, err := config.Reconcile(ctx, pool, tenantRepo, repoRepo, declared(), config.ReconcileOptions{})
	require.NoError(t, err)

	tn, _, err := tenantRepo.GetBySlug(ctx, "acme")
	require.NoError(t, err)
	before, _, err := repoRepo.GetByPath(ctx, tn.ID, "web")
	require.NoError(t, err)

	// Change the upstream of acme/web only.
	doc := declared()
	doc.Tenants[0].Repos[1].Upstream = "https://github.com/acme/web-v2.git"

	res, err := config.Reconcile(ctx, pool, tenantRepo, repoRepo, doc, config.ReconcileOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, res.ReposUpdated)
	require.Equal(t, 2, res.ReposUnchanged) // payments/api + globex/core

	after, found, err := repoRepo.GetByPath(ctx, tn.ID, "web")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "https://github.com/acme/web-v2.git", after.Upstream)
	require.Equal(t, before.ID, after.ID, "upstream update must keep repo ID stable")
}

func TestReconcile_PruneRemovesUndeclared(t *testing.T) {
	pool := skipIfNoPostgres(t)
	ctx := context.Background()

	tenantRepo := tenancy.NewTenantRepo(pool)
	repoRepo := tenancy.NewRepoRepo(pool)

	_, err := config.Reconcile(ctx, pool, tenantRepo, repoRepo, declared(), config.ReconcileOptions{})
	require.NoError(t, err)

	// Drop acme/web from the declaration.
	doc := declared()
	doc.Tenants[0].Repos = doc.Tenants[0].Repos[:1] // keep only payments/api

	// Without prune: the undeclared repo survives.
	res, err := config.Reconcile(ctx, pool, tenantRepo, repoRepo, doc, config.ReconcileOptions{Prune: false})
	require.NoError(t, err)
	require.Equal(t, 0, res.ReposPruned)
	tn, _, err := tenantRepo.GetBySlug(ctx, "acme")
	require.NoError(t, err)
	_, found, err := repoRepo.GetByPath(ctx, tn.ID, "web")
	require.NoError(t, err)
	require.True(t, found, "without prune the undeclared repo must remain")

	// With prune: the undeclared repo is removed; declared tenants untouched.
	res, err = config.Reconcile(ctx, pool, tenantRepo, repoRepo, doc, config.ReconcileOptions{Prune: true})
	require.NoError(t, err)
	require.Equal(t, 1, res.ReposPruned)
	_, found, err = repoRepo.GetByPath(ctx, tn.ID, "web")
	require.NoError(t, err)
	require.False(t, found, "with prune the undeclared repo must be deleted")
	// globex tenant is untouched.
	gx, found, err := tenantRepo.GetBySlug(ctx, "globex")
	require.NoError(t, err)
	require.True(t, found)
	_, found, err = repoRepo.GetByPath(ctx, gx.ID, "core")
	require.NoError(t, err)
	require.True(t, found)
}

func TestReconcile_InvalidUpstreamRejected(t *testing.T) {
	pool := skipIfNoPostgres(t)
	ctx := context.Background()

	tenantRepo := tenancy.NewTenantRepo(pool)
	repoRepo := tenancy.NewRepoRepo(pool)

	doc := &config.TenantsConfig{
		Tenants: []config.TenantDecl{{
			Slug:  "acme",
			Name:  "Acme",
			Repos: []config.RepoDecl{{Path: "web", Upstream: "http://insecure.example.com/web.git"}},
		}},
	}
	_, err := config.Reconcile(ctx, pool, tenantRepo, repoRepo, doc, config.ReconcileOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported scheme")

	// No partial mutation: the tenant must NOT have been created.
	_, found, err := tenantRepo.GetBySlug(ctx, "acme")
	require.NoError(t, err)
	require.False(t, found, "validation failure must not create the tenant")
}
