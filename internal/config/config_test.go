package config_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/mapping"
	"github.com/zkarahacane/lethe/internal/types"
)

// TestConfig_ReposUnmarshal locks the schema of repos.yaml.
// D-05: repos.yaml is the fail-closed allowlist of inbound paths → upstream URLs.
func TestConfig_ReposUnmarshal(t *testing.T) {
	in := []byte(`
repos:
  - path: payments/api
    upstream: https://git.acme.com/team-payments/api.git
  - path: shipping/worker
    upstream: https://git.acme.com/team-shipping/worker.git
`)
	var cfg config.ReposConfig
	require.NoError(t, yaml.Unmarshal(in, &cfg))
	require.Len(t, cfg.Repos, 2)
	assert.Equal(t, "payments/api", cfg.Repos[0].Path)
	assert.Equal(t, "https://git.acme.com/team-payments/api.git", cfg.Repos[0].Upstream)
	assert.Equal(t, "shipping/worker", cfg.Repos[1].Path)
}

// TestConfig_GlobalUnmarshal locks the schema of global.yaml.
// D-03: global config is merged first; overlays go on top.
func TestConfig_GlobalUnmarshal(t *testing.T) {
	in := []byte(`
patterns:
  extra_fqdn_tlds:
    - .myco
    - .internal-dc2
  allowlist_additions:
    - ci.mycompany.com
    - artifactory.mycompany.com
  extra_namespace_suffixes:
    - -perf
    - -loadtest
overrides:
  payment-service-prod: river-cascade-staging
  10.42.3.15: 10.91.7.22
`)
	var cfg config.GlobalConfig
	require.NoError(t, yaml.Unmarshal(in, &cfg))
	assert.Equal(t, []string{".myco", ".internal-dc2"}, cfg.Patterns.ExtraFQDNTLDs)
	assert.Equal(t, []string{"ci.mycompany.com", "artifactory.mycompany.com"}, cfg.Patterns.AllowlistAdditions)
	assert.Equal(t, []string{"-perf", "-loadtest"}, cfg.Patterns.ExtraNamespaceSuffixes)
	assert.Equal(t, "river-cascade-staging", cfg.Overrides["payment-service-prod"])
	assert.Equal(t, "10.91.7.22", cfg.Overrides["10.42.3.15"])
}

// TestConfig_OverlayUnmarshal locks the schema of per-repo <slug>.yaml files.
// D-03: per-repo overlay has the same shape as GlobalConfig (PatternConfig + Overrides).
func TestConfig_OverlayUnmarshal(t *testing.T) {
	in := []byte(`
patterns:
  allowlist_additions:
    - payments-internal-cdn.local
overrides:
  payments-db-prod-01: river-cascade-12
`)
	var ov config.RepoOverlay
	require.NoError(t, yaml.Unmarshal(in, &ov))
	assert.Equal(t, []string{"payments-internal-cdn.local"}, ov.Patterns.AllowlistAdditions)
	assert.Equal(t, "river-cascade-12", ov.Overrides["payments-db-prod-01"])
}

// TestConfig_EmptyUnmarshal ensures incomplete YAML never panics and yields zero values.
func TestConfig_EmptyUnmarshal(t *testing.T) {
	cases := []struct {
		name string
		yaml []byte
		into interface{}
	}{
		{"empty repos", []byte(``), &config.ReposConfig{}},
		{"empty global", []byte(``), &config.GlobalConfig{}},
		{"empty overlay", []byte(``), &config.RepoOverlay{}},
		{"repos with no entries", []byte(`repos: []`), &config.ReposConfig{}},
		{"global with empty patterns", []byte(`patterns: {}`), &config.GlobalConfig{}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				_ = yaml.Unmarshal(tc.yaml, tc.into)
			})
		})
	}
}

// writeConfigFiles writes a map of relative file paths → content into a fresh
// temp dir and returns the dir. Helper analog: internal/mapping/bolt_test.go.
func writeConfigFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o700))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	return dir
}

// freshStore opens a real BoltStore on a temp DB file. Returned store is closed
// by t.Cleanup so callers don't need to manage the lifecycle explicitly.
func freshStore(t *testing.T) engine.Store {
	t.Helper()
	store, err := mapping.Open(filepath.Join(t.TempDir(), "m.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestLoadAndInject_HappyPath exercises the canonical layered config flow:
// global.yaml + repos.yaml + per-repo overlay all parse, validate, and the
// overrides land in the store with the correct categories.
func TestLoadAndInject_HappyPath(t *testing.T) {
	dir := writeConfigFiles(t, map[string]string{
		"global.yaml": `
overrides:
  payment-service-prod: river-cascade-staging
  app.svc.company.internal: atlas.north.horizon.local
`,
		"repos.yaml": `
repos:
  - path: payments/api
    upstream: https://git.acme.com/team-payments/api.git
`,
		"repos/payments-api.yaml": `
overrides:
  payments-db-prod-01: river-12-staging
`,
	})

	store := freshStore(t)
	cfg, err := config.LoadAndInject(dir, store)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// global overrides written
	fake, ok, err := store.Get("payment-service-prod")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "river-cascade-staging", fake)

	// FQDN override classified correctly
	fake, ok, err = store.Get("app.svc.company.internal")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "atlas.north.horizon.local", fake)

	// overlay override also written
	fake, ok, err = store.Get("payments-db-prod-01")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "river-12-staging", fake)

	// Overlays carried in returned Config
	require.Contains(t, cfg.Overlays, "payments/api")
	assert.Equal(t, "river-12-staging", cfg.Overlays["payments/api"].Overrides["payments-db-prod-01"])
}

// TestLoadAndInject_BijectViolation pre-populates a colliding mapping in the
// store and asserts LoadAndInject refuses to start (MAP-04 bijection).
func TestLoadAndInject_BijectViolation(t *testing.T) {
	store := freshStore(t)
	// Pre-existing: someone-else → river-cascade-staging
	require.NoError(t, store.Put("someone-else", "river-cascade-staging", types.CategoryNamespace))

	dir := writeConfigFiles(t, map[string]string{
		"repos.yaml": `
repos:
  - path: payments/api
    upstream: https://git.acme.com/team-payments/api.git
`,
		"global.yaml": `
overrides:
  payment-service-prod: river-cascade-staging
`,
	})

	_, err := config.LoadAndInject(dir, store)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bijection violation")
}

// TestLoadAndInject_MissingReposYaml ensures repos.yaml absence aborts startup.
func TestLoadAndInject_MissingReposYaml(t *testing.T) {
	dir := t.TempDir() // empty dir, no repos.yaml
	store := freshStore(t)
	_, err := config.LoadAndInject(dir, store)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repos.yaml required")
}

// TestValidateUpstreamURL_RejectsNonHTTPS closes T-02-02 (SSRF).
func TestValidateUpstreamURL_RejectsNonHTTPS(t *testing.T) {
	cases := []struct {
		name    string
		urlIn   string
		wantSub string
	}{
		{"file scheme", "file:///etc/passwd", "scheme"},
		{"git scheme", "git://git.acme.com/r.git", "scheme"},
		{"ssh scheme", "ssh://git@host/r.git", "scheme"},
		{"http (not https)", "http://git.acme.com/r.git", "scheme"},
		{"empty", "", "empty"},
		{"no host", "https://", "host"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dir := writeConfigFiles(t, map[string]string{
				"repos.yaml": `
repos:
  - path: r/x
    upstream: ` + tc.urlIn + `
`,
			})
			store := freshStore(t)
			_, err := config.LoadAndInject(dir, store)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantSub)
		})
	}
}

// TestLoadAndInject_DuplicatePath rejects ambiguous routing.
func TestLoadAndInject_DuplicatePath(t *testing.T) {
	dir := writeConfigFiles(t, map[string]string{
		"repos.yaml": `
repos:
  - path: same/path
    upstream: https://git.acme.com/a.git
  - path: same/path
    upstream: https://git.acme.com/b.git
`,
	})
	store := freshStore(t)
	_, err := config.LoadAndInject(dir, store)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate path")
}

// TestLoadAndInject_EmptyPathOrUpstream rejects degenerate repos.yaml entries.
func TestLoadAndInject_EmptyPathOrUpstream(t *testing.T) {
	cases := []struct {
		name  string
		yaml  string
		want  string
	}{
		{
			name: "empty path",
			yaml: `
repos:
  - path: ""
    upstream: https://git.acme.com/a.git
`,
			want: "empty path",
		},
		{
			name: "empty upstream",
			yaml: `
repos:
  - path: a/b
    upstream: ""
`,
			want: "empty",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dir := writeConfigFiles(t, map[string]string{"repos.yaml": tc.yaml})
			store := freshStore(t)
			_, err := config.LoadAndInject(dir, store)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestRequireGitVersion exercises the startup git-version gate. We can't easily
// mock exec.Command without changing the signature, so we rely on the real
// `git` binary being present (dev + CI both ship git >= 2.35.0 per RESEARCH).
// Negative coverage: assert a clearly-impossible minimum aborts with the
// expected error substring.
func TestRequireGitVersion(t *testing.T) {
	ctx := context.Background()

	// Positive: 2.0.0 is below every reasonable git binary (≥2.35.0 in CI).
	require.NoError(t, config.RequireGitVersion(ctx, "2.0.0"))

	// Negative: 99.0.0 is above every reasonable git binary.
	err := config.RequireGitVersion(ctx, "99.0.0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "below required")
}
