// tenant_integration_test.go is the Phase 13A isolation E2E. It proves the
// tenant-scoped data-path: two tenants resolving the SAME upstream produce
// DIFFERENT anonymized bare-repo content (the same original infrastructure
// string maps to different fakes per tenant) via the tenant-scoped cache +
// gateway.WithTenantData over a 2-tenant engine.Registry. A FAST registry is
// used whose newStore returns an isolated in-memory store per tenantID — no
// Postgres, no testcontainers.
//
// It also asserts the negative: with NO registry (resolver only), the data-path
// is unchanged (shared single cache/runner) so the Phase 10/12 behaviour and the
// single-tenant on-disk layout are preserved.
package gateway_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/engine"
	"github.com/zkarahacane/lethe/internal/gateway"
	"github.com/zkarahacane/lethe/internal/pipeline"
	"github.com/zkarahacane/lethe/internal/types"
)

// tenantGatewayHarness bundles the constructed handler + cache for the Phase
// 13A tenant E2E tests (black-box: only the exported *cache.Cache surface and
// the http.Handler are reachable).
type tenantGatewayHarness struct {
	Handler http.Handler
	Cache   *cache.Cache
}

// tenantE2EResolver is a black-box (package gateway_test) RepoResolver mapping
// "<slug>/<repo>" -> upstream and synthesizing a deterministic tenantID
// ("tid-<slug>") so the test can assert the on-disk per-tenant dirs. It mirrors
// the internal fakeResolver, which is not visible from gateway_test.
type tenantE2EResolver struct {
	byKey map[string]string // "slug/repo" -> upstream
}

func (r *tenantE2EResolver) Resolve(_ context.Context, tenantSlug, repoPath string) (gateway.ResolvedRepo, bool, error) {
	up, ok := r.byKey[tenantSlug+"/"+repoPath]
	if !ok {
		return gateway.ResolvedRepo{}, false, nil
	}
	return gateway.ResolvedRepo{
		Upstream:         up,
		TenantID:         "tid-" + tenantSlug,
		RepoID:           "rid-" + tenantSlug + "-" + repoPath,
		UpstreamAuthType: "public",
	}, true, nil
}

// tenantMemStore is a minimal in-memory engine.Store for the isolation E2E. The
// registry hands a SEPARATE instance to each tenant (one per newStore call), so
// tenant isolation comes from (a) the per-tenant derived secret and (b) the
// per-tenant store — exactly the production model, minus Postgres.
type tenantMemStore struct {
	mu  sync.Mutex
	fwd map[string]types.Entry
	rev map[string]string
}

func newTenantMemStore() *tenantMemStore {
	return &tenantMemStore{fwd: make(map[string]types.Entry), rev: make(map[string]string)}
}

func (m *tenantMemStore) Get(original string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.fwd[original]
	if !ok {
		return "", false, nil
	}
	return e.Fake, true, nil
}

func (m *tenantMemStore) GetReverse(fake string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.rev[fake]
	return o, ok, nil
}

func (m *tenantMemStore) Put(original, fake string, cat types.Category) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner, ok := m.rev[fake]; ok && owner != original {
		return fmt.Errorf("bijection violation: fake %q already maps to %q", fake, owner)
	}
	m.fwd[original] = types.Entry{Original: original, Fake: fake, Category: cat}
	m.rev[fake] = original
	return nil
}

func (m *tenantMemStore) List() ([]types.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]types.Entry, 0, len(m.fwd))
	for _, e := range m.fwd {
		out = append(out, e)
	}
	return out, nil
}

func (m *tenantMemStore) Export() (map[string]types.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]types.Entry, len(m.fwd))
	for k, v := range m.fwd {
		out[k] = v
	}
	return out, nil
}

func (m *tenantMemStore) Close() error { return nil }

// tenantFingerprint derives a per-tenant fingerprint from the tenant's derived
// secret. Distinct tenants get distinct secrets (HKDF over the master), so this
// yields distinct fingerprints — the per-tenant invalidation lever.
func tenantFingerprint(master []byte, tenantID string) (string, error) {
	secret, err := engine.DeriveTenantSecret(master, tenantID)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(secret)
	return "tfp-" + hex.EncodeToString(sum[:]), nil
}

// build2TenantRegistry constructs a fast 2-tenant registry whose newStore hands
// each tenantID an isolated in-memory store. Returns the registry, the master
// secret, and a per-tenant fingerprint function suitable for the provider.
func build2TenantRegistry(t *testing.T) (*engine.Registry, func(string) (string, error)) {
	t.Helper()
	master := []byte("phase-13a-isolation-master-secret-32b!")

	var mu sync.Mutex
	stores := make(map[string]*tenantMemStore)
	newStore := func(tenantID string) (engine.Store, error) {
		mu.Lock()
		defer mu.Unlock()
		s, ok := stores[tenantID]
		if !ok {
			s = newTenantMemStore()
			stores[tenantID] = s
		}
		return s, nil
	}

	reg, err := engine.NewRegistry(master, engine.PatternSet{}, newStore)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reg.Close() })

	fpFor := func(tenantID string) (string, error) { return tenantFingerprint(master, tenantID) }
	return reg, fpFor
}

// buildTenantGateway wires the full tenant-aware gateway stack: a provider-backed
// cache (cache.NewWithProvider) + resolver + WithTenantData over the registry.
// The resolver maps both tenant slugs to the SAME upstream so the test proves
// the per-tenant content divergence.
func buildTenantGateway(t *testing.T, upstream string, ttl time.Duration, reg *engine.Registry, fpFor func(string) (string, error), res gateway.RepoResolver, withRegistry bool) *tenantGatewayHarness {
	t.Helper()
	gitHTTPBackendPath := resolveGitHTTPBackendOrSkip(t)

	// nil per-repo closures → the per-repo surface falls back to the tenant
	// runner/fingerprint (Alt B no-override path), so this tenant integration
	// harness exercises the unchanged tenant-scoped anonymization.
	provider, err := gateway.NewRegistryRunnerProvider(reg, fpFor, nil, nil)
	require.NoError(t, err)

	cacheRoot := t.TempDir()
	c, err := cache.NewWithProvider(cacheRoot, ttl, mustSingleRunner(t), "single-tenant-fp", provider)
	require.NoError(t, err)

	cfg := &config.Config{Repos: config.ReposConfig{}}
	logger := log.New(io.Discard, "", 0)

	opts := []gateway.Option{gateway.WithRepoResolver(res)}
	if withRegistry {
		opts = append(opts, gateway.WithTenantData(reg))
	}
	handler, _ := gateway.New(c, cfg, gitHTTPBackendPath, logger, opts...)
	return &tenantGatewayHarness{Handler: handler, Cache: c}
}

// TestTenantIsolation_SameUpstreamDifferentFakes is the core Phase 13A E2E.
// Two tenants clone the SAME upstream (same original FQDN); each gets a fake
// FQDN, and the two fakes DIFFER — proving per-tenant engine isolation lands on
// the data-path.
func TestTenantIsolation_SameUpstreamDifferentFakes(t *testing.T) {
	src := buildTestRepo(t, map[string]string{
		"config.yaml": "endpoint: api.prod.company.internal\n",
	})
	upstream := "file://" + src

	reg, fpFor := build2TenantRegistry(t)

	// Resolver maps acme/web AND globex/web to the SAME upstream.
	res := &tenantE2EResolver{byKey: map[string]string{
		"acme/web":   upstream,
		"globex/web": upstream,
	}}

	h := buildTenantGateway(t, upstream, 0, reg, fpFor, res, true)
	srv := httptest.NewServer(h.Handler)
	t.Cleanup(srv.Close)

	// Phase 26 ("the vanne"): the clone is a pure store-driven table-applier, so
	// each tenant must FREEZE the FQDN into its own per-tenant store before
	// cloning. The per-tenant secrets make engine.Mint derive DIFFERENT fakes —
	// which is exactly the isolation property under test.
	engA, err := reg.For("tid-acme")
	require.NoError(t, err)
	engB, err := reg.For("tid-globex")
	require.NoError(t, err)
	_, err = engA.Mint("api.prod.company.internal", engine.CategoryFQDN)
	require.NoError(t, err)
	_, err = engB.Mint("api.prod.company.internal", engine.CategoryFQDN)
	require.NoError(t, err)

	cloneA := cloneViaGateway(t, srv.URL+"/acme/web")
	cloneB := cloneViaGateway(t, srv.URL+"/globex/web")

	fakeA := readFakeFQDN(t, filepath.Join(cloneA, "config.yaml"))
	fakeB := readFakeFQDN(t, filepath.Join(cloneB, "config.yaml"))

	assert.NotEqual(t, "api.prod.company.internal", fakeA, "tenant A must see an anonymized FQDN")
	assert.NotEqual(t, "api.prod.company.internal", fakeB, "tenant B must see an anonymized FQDN")
	assert.NotEqual(t, fakeA, fakeB,
		"the SAME original FQDN must anonymize to DIFFERENT fakes for two tenants (isolation)")

	// And the on-disk bare repos are distinct per repo for the same upstream.
	// Phase 17: the resolved repoID now keys a PER-REPO cache entry
	// (RepoDirForRepo), so the bare.git lands under the (tenant, repo) digest, not
	// the tenant-only digest. The resolver yields repoID = "rid-"+slug+"-"+repoPath.
	dirA := h.Cache.RepoDirForRepo("tid-acme", "rid-acme-web", upstream)
	dirB := h.Cache.RepoDirForRepo("tid-globex", "rid-globex-web", upstream)
	assert.NotEqual(t, dirA, dirB, "two repos on the same upstream use distinct bare repos")
	_, err = os.Stat(dirA)
	require.NoError(t, err, "tenant A repo bare repo must exist on disk")
	_, err = os.Stat(dirB)
	require.NoError(t, err, "tenant B repo bare repo must exist on disk")
}

// TestTenantData_NotSet_UsesSharedPath asserts the negative: when WithTenantData
// is NOT wired (resolver only), two tenants resolving the same upstream share the
// SINGLE-TENANT cache entry (keyed on upstream alone), so they see the SAME fake
// — the Phase 10/12 behaviour, unchanged. The tenant-scoped dirs are NOT created.
func TestTenantData_NotSet_UsesSharedPath(t *testing.T) {
	src := buildTestRepo(t, map[string]string{
		"config.yaml": "endpoint: api.prod.company.internal\n",
	})
	upstream := "file://" + src

	reg, fpFor := build2TenantRegistry(t)
	res := &tenantE2EResolver{byKey: map[string]string{
		"acme/web":   upstream,
		"globex/web": upstream,
	}}

	// withRegistry=false → resolver-only, shared single cache/runner path.
	h := buildTenantGateway(t, upstream, 0, reg, fpFor, res, false)
	srv := httptest.NewServer(h.Handler)
	t.Cleanup(srv.Close)

	cloneA := cloneViaGateway(t, srv.URL+"/acme/web")
	cloneB := cloneViaGateway(t, srv.URL+"/globex/web")

	fakeA := readFakeFQDN(t, filepath.Join(cloneA, "config.yaml"))
	fakeB := readFakeFQDN(t, filepath.Join(cloneB, "config.yaml"))

	assert.Equal(t, fakeA, fakeB,
		"without WithTenantData both tenants share the single-tenant cache → same fake")

	// The tenant-scoped dirs were never created (shared path keys on upstream).
	_, errA := os.Stat(h.Cache.RepoDirForTenant("tid-acme", upstream))
	_, errB := os.Stat(h.Cache.RepoDirForTenant("tid-globex", upstream))
	assert.True(t, os.IsNotExist(errA), "no tenant-scoped dir for A on the shared path")
	assert.True(t, os.IsNotExist(errB), "no tenant-scoped dir for B on the shared path")

	// The single-tenant entry DID get created (the shared runner path).
	_, err := os.Stat(h.Cache.RepoDir(upstream))
	require.NoError(t, err, "shared single-tenant bare repo must exist")
}

// mustSingleRunner builds a real single-tenant pipeline runner (used as the
// cache's stored single-tenant runner). The shared-path negative test exercises
// it; the isolation test never invokes it (tenant path uses the provider).
func mustSingleRunner(t *testing.T) cache.Runner {
	return mustSingleRunnerSeeded(t)
}

// mustSingleRunnerSeeded is mustSingleRunner with a set of FQDNs FROZEN into the
// runner's engine store before it is returned. Phase 26 ("the vanne"): the clone
// is a pure store-driven table-applier, so an end-to-end clone test that asserts
// anonymized content must seed the table first. The fakes are minted by the
// engine's own generator, so they keep the fake FQDN shape readFakeFQDN expects.
func mustSingleRunnerSeeded(t *testing.T, fqdns ...string) cache.Runner {
	t.Helper()
	master := []byte("phase-13a-single-tenant-runner-secret!")
	store := newTenantMemStore()
	eng, err := engine.NewWithPatterns(master, store, engine.PatternSet{})
	require.NoError(t, err)
	for _, f := range fqdns {
		_, mErr := eng.Mint(f, engine.CategoryFQDN)
		require.NoError(t, mErr, "freeze %q", f)
	}
	return pipeline.NewRunner(eng)
}

// cloneViaGateway runs `git clone <url>` into a fresh temp dir and returns it.
func cloneViaGateway(t *testing.T, url string) string {
	t.Helper()
	dest := t.TempDir()
	cmd := exec.Command("git", "clone", "-q", url, dest)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git clone %s failed: %s", url, out)
	return dest
}

// readFakeFQDN reads config.yaml and extracts the anonymized FQDN from the
// "endpoint: <fqdn>" line, asserting it is fake-shaped.
func readFakeFQDN(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	s := string(content)
	require.True(t, fakeFQDNPattern.MatchString(s),
		"config.yaml must contain a fake-shaped FQDN; got %q", s)
	return fakeFQDNPattern.FindString(s)
}
