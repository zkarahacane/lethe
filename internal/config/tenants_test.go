package config_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/config"
)

// These tests exercise the declarative document parsing and validation with no
// database, so they run even when Docker/Postgres is unavailable.

func TestLoadTenantsConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tenants.yaml")
	yaml := `
tenants:
  - slug: acme
    name: Acme Corp
    repos:
      - path: payments/api
        upstream: https://github.com/acme/payments.git
      - path: web
        upstream: https://github.com/acme/web.git
  - slug: globex
    name: Globex
    repos:
      - path: core
        upstream: https://github.com/globex/core.git
`
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))

	cfg, err := config.LoadTenantsConfig(path)
	require.NoError(t, err)
	require.Len(t, cfg.Tenants, 2)
	require.Equal(t, "acme", cfg.Tenants[0].Slug)
	require.Len(t, cfg.Tenants[0].Repos, 2)
	require.Equal(t, "payments/api", cfg.Tenants[0].Repos[0].Path)
	require.Equal(t, "https://github.com/globex/core.git", cfg.Tenants[1].Repos[0].Upstream)
	require.NoError(t, cfg.Validate())
}

func TestLoadTenantsConfig_Missing(t *testing.T) {
	_, err := config.LoadTenantsConfig(filepath.Join(t.TempDir(), "nope.yaml"))
	require.Error(t, err)
}

func TestTenantsConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.TenantsConfig
		wantErr string
	}{
		{
			name: "valid",
			cfg: config.TenantsConfig{Tenants: []config.TenantDecl{
				{Slug: "acme", Name: "Acme", Repos: []config.RepoDecl{{Path: "web", Upstream: "https://x.example.com/web.git"}}},
			}},
		},
		{
			name:    "invalid slug",
			cfg:     config.TenantsConfig{Tenants: []config.TenantDecl{{Slug: "Acme", Name: "Acme"}}},
			wantErr: "invalid slug",
		},
		{
			name:    "empty name",
			cfg:     config.TenantsConfig{Tenants: []config.TenantDecl{{Slug: "acme", Name: ""}}},
			wantErr: "empty name",
		},
		{
			name: "duplicate slug",
			cfg: config.TenantsConfig{Tenants: []config.TenantDecl{
				{Slug: "acme", Name: "A"}, {Slug: "acme", Name: "B"},
			}},
			wantErr: "duplicate tenant slug",
		},
		{
			name: "empty repo path",
			cfg: config.TenantsConfig{Tenants: []config.TenantDecl{
				{Slug: "acme", Name: "A", Repos: []config.RepoDecl{{Path: "", Upstream: "https://x.example.com/a.git"}}},
			}},
			wantErr: "empty path",
		},
		{
			name: "non-https upstream",
			cfg: config.TenantsConfig{Tenants: []config.TenantDecl{
				{Slug: "acme", Name: "A", Repos: []config.RepoDecl{{Path: "web", Upstream: "http://x.example.com/a.git"}}},
			}},
			wantErr: "unsupported scheme",
		},
		{
			name: "duplicate repo path",
			cfg: config.TenantsConfig{Tenants: []config.TenantDecl{
				{Slug: "acme", Name: "A", Repos: []config.RepoDecl{
					{Path: "web", Upstream: "https://x.example.com/a.git"},
					{Path: "web", Upstream: "https://x.example.com/b.git"},
				}},
			}},
			wantErr: "duplicate repo path",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestReconcile_NilGuards(t *testing.T) {
	ctx := context.Background()
	// nil declaration and nil pool are guarded before any DB access, so these
	// run without Postgres.
	_, err := config.Reconcile(ctx, nil, nil, nil, nil, config.ReconcileOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "nil declaration")

	_, err = config.Reconcile(ctx, nil, nil, nil, &config.TenantsConfig{}, config.ReconcileOptions{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "nil pool")
}
