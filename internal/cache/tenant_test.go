// tenant_test.go exercises the OPT-IN tenant-scoped cache surface (Phase 13A):
// tenant-scoped keying, per-tenant lock isolation, per-tenant fingerprint
// invalidation, and the provider-less fail-closed behaviour. It uses the same
// stubRunner the single-tenant tests use, wrapped in a tenantStubProvider.
package cache_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/cache"
)

// tenantStubProvider is a cache.RunnerProvider that hands out a distinct
// stubRunner per tenantID and a per-tenant fingerprint. Tests configure the
// per-tenant fingerprint via the fps map so per-tenant invalidation can be
// exercised deterministically.
type tenantStubProvider struct {
	mu      sync.Mutex
	runners map[string]*stubRunner // tenantID -> runner (created on demand)
	fps     map[string]string      // tenantID -> fingerprint
	runErr  error                  // optional: RunnerFor returns this
	fpErr   error                  // optional: FingerprintFor returns this
}

func newTenantStubProvider() *tenantStubProvider {
	return &tenantStubProvider{
		runners: make(map[string]*stubRunner),
		fps:     make(map[string]string),
	}
}

func (p *tenantStubProvider) runnerForTenant(tenantID string) *stubRunner {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.runners[tenantID]
	if !ok {
		r = &stubRunner{}
		p.runners[tenantID] = r
	}
	return r
}

func (p *tenantStubProvider) RunnerFor(tenantID string) (cache.Runner, error) {
	if p.runErr != nil {
		return nil, p.runErr
	}
	return p.runnerForTenant(tenantID), nil
}

func (p *tenantStubProvider) FingerprintFor(tenantID string) (string, error) {
	if p.fpErr != nil {
		return "", p.fpErr
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if fp, ok := p.fps[tenantID]; ok {
		return fp, nil
	}
	return "fp-" + tenantID, nil
}

func (p *tenantStubProvider) setFingerprint(tenantID, fp string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fps[tenantID] = fp
}

// newTenantCache builds a provider-backed cache rooted in a fresh t.TempDir.
func newTenantCache(t *testing.T, ttl time.Duration, provider cache.RunnerProvider) (*cache.Cache, string) {
	t.Helper()
	root := t.TempDir()
	c, err := cache.NewWithProvider(root, ttl, &stubRunner{}, "single-tenant-fp", provider)
	require.NoError(t, err)
	return c, root
}

// TestNewWithProvider_RejectsNilProvider — fail-fast gate.
func TestNewWithProvider_RejectsNilProvider(t *testing.T) {
	_, err := cache.NewWithProvider(t.TempDir(), time.Second, &stubRunner{}, "fp", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider must not be nil")
}

// TestNewWithProvider_InheritsBaseValidation — the same gates as New apply.
func TestNewWithProvider_InheritsBaseValidation(t *testing.T) {
	_, err := cache.NewWithProvider("", time.Second, &stubRunner{}, "fp", newTenantStubProvider())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "root")
}

// TestTenantKeying_DistinctFromSingleTenant — the same upstream cloned by a
// tenant lands in a DIFFERENT on-disk dir than the single-tenant entry, and two
// tenants get two distinct dirs.
func TestTenantKeying_DistinctFromSingleTenant(t *testing.T) {
	provider := newTenantStubProvider()
	c, root := newTenantCache(t, 0, provider)

	const upstream = "https://git.acme.com/payments/api.git"

	single := c.RepoDir(upstream)
	tenantA := c.RepoDirForTenant("tenant-a", upstream)
	tenantB := c.RepoDirForTenant("tenant-b", upstream)

	assert.NotEqual(t, single, tenantA, "tenant entry must not reuse the single-tenant dir")
	assert.NotEqual(t, tenantA, tenantB, "two tenants on same upstream must use distinct dirs")
	assert.Equal(t, tenantA, c.RepoDirForTenant("tenant-a", upstream), "same (tenant,upstream) → same dir")

	// All three live under <root>/repos/<64-hex>/bare.git.
	for _, dir := range []string{single, tenantA, tenantB} {
		rel, err := filepath.Rel(root, dir)
		require.NoError(t, err)
		parts := strings.Split(rel, string(filepath.Separator))
		require.Len(t, parts, 3)
		assert.Equal(t, "repos", parts[0])
		assert.Len(t, parts[1], 64, "dir name is sha256 hex (64 chars)")
		assert.Equal(t, "bare.git", parts[2])
	}

	// MarksDirForTenant is the parent of the tenant bare.git.
	assert.Equal(t, filepath.Dir(tenantA), c.MarksDirForTenant("tenant-a", upstream))
}

// TestGetForTenant_IsolatesRunners — two tenants cloning the SAME upstream each
// invoke their OWN runner exactly once, in their OWN dir.
func TestGetForTenant_IsolatesRunners(t *testing.T) {
	provider := newTenantStubProvider()
	c, _ := newTenantCache(t, time.Hour, provider)

	const upstream = "https://git.acme.com/same.git"

	pathA, err := c.GetForTenant(context.Background(), "tenant-a", upstream)
	require.NoError(t, err)
	pathB, err := c.GetForTenant(context.Background(), "tenant-b", upstream)
	require.NoError(t, err)

	assert.NotEqual(t, pathA, pathB, "distinct tenants serve from distinct bare repos")
	assert.Equal(t, int32(1), provider.runnerForTenant("tenant-a").Count(),
		"tenant-a runner runs exactly once")
	assert.Equal(t, int32(1), provider.runnerForTenant("tenant-b").Count(),
		"tenant-b runner runs exactly once")

	// The per-tenant fingerprint sentinel is written under each tenant's marks dir.
	fpA, err := os.ReadFile(filepath.Join(c.MarksDirForTenant("tenant-a", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-tenant-a", string(fpA))
	fpB, err := os.ReadFile(filepath.Join(c.MarksDirForTenant("tenant-b", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-tenant-b", string(fpB))
}

// TestGetForTenant_LockIsolation — 100 concurrent Gets for the same
// (tenant,upstream) coalesce into ONE runner call (per-tenant lock works), and a
// DIFFERENT tenant on the same upstream is not blocked into the same entry.
func TestGetForTenant_LockIsolation(t *testing.T) {
	provider := newTenantStubProvider()
	// Make each tenant's runner sleep so the slow-path race window is wide.
	c, _ := newTenantCache(t, time.Hour, provider)
	provider.runnerForTenant("tenant-a").sleep = 30 * time.Millisecond
	provider.runnerForTenant("tenant-b").sleep = 30 * time.Millisecond

	const upstream = "https://git.acme.com/same.git"
	const N = 100
	var wg sync.WaitGroup
	wg.Add(2 * N)
	for i := 0; i < N; i++ {
		go func() { defer wg.Done(); _, _ = c.GetForTenant(context.Background(), "tenant-a", upstream) }()
		go func() { defer wg.Done(); _, _ = c.GetForTenant(context.Background(), "tenant-b", upstream) }()
	}
	wg.Wait()

	assert.Equal(t, int32(1), provider.runnerForTenant("tenant-a").Count(),
		"concurrent Gets for tenant-a coalesce into one runner call (per-tenant lock)")
	assert.Equal(t, int32(1), provider.runnerForTenant("tenant-b").Count(),
		"concurrent Gets for tenant-b coalesce into one runner call (per-tenant lock)")
}

// TestGetForTenant_PerTenantFingerprintInvalidation — when a tenant's
// fingerprint changes, ITS cache invalidates and the runner reruns; the OTHER
// tenant's cache is untouched.
func TestGetForTenant_PerTenantFingerprintInvalidation(t *testing.T) {
	provider := newTenantStubProvider()
	provider.setFingerprint("tenant-a", "fp-a-v1")
	provider.setFingerprint("tenant-b", "fp-b-v1")
	c, _ := newTenantCache(t, 0, provider) // ttl=0 so every Get hits the slow path

	const upstream = "https://git.acme.com/same.git"

	_, err := c.GetForTenant(context.Background(), "tenant-a", upstream)
	require.NoError(t, err)
	_, err = c.GetForTenant(context.Background(), "tenant-b", upstream)
	require.NoError(t, err)
	require.Equal(t, int32(1), provider.runnerForTenant("tenant-a").Count())
	require.Equal(t, int32(1), provider.runnerForTenant("tenant-b").Count())

	// Rotate ONLY tenant-a's fingerprint. The next Get for tenant-a must wipe +
	// rebuild (runner runs again); tenant-b is unaffected by the rotation but
	// (ttl=0) reruns on its own slow path — assert tenant-a's sentinel is the new
	// value to prove the invalidation+rebuild happened.
	beforeB := provider.runnerForTenant("tenant-b").Count()
	provider.setFingerprint("tenant-a", "fp-a-v2")

	_, err = c.GetForTenant(context.Background(), "tenant-a", upstream)
	require.NoError(t, err)
	assert.Equal(t, int32(2), provider.runnerForTenant("tenant-a").Count(),
		"tenant-a fingerprint rotation must trigger a rebuild")

	fpA, err := os.ReadFile(filepath.Join(c.MarksDirForTenant("tenant-a", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-a-v2", string(fpA), "tenant-a sentinel rewritten to the rotated fingerprint")

	// tenant-b's on-disk sentinel is still its v1 value — the rotation of
	// tenant-a never touched tenant-b's dir.
	fpB, err := os.ReadFile(filepath.Join(c.MarksDirForTenant("tenant-b", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-b-v1", string(fpB), "tenant-b sentinel untouched by tenant-a rotation")
	_ = beforeB
}

// TestProviderlessCache_TenantMethodsFailClosed — a cache built via New (no
// provider) rejects the tenant-scoped Get/RunReverse rather than panicking.
func TestProviderlessCache_TenantMethodsFailClosed(t *testing.T) {
	c, _ := newCache(t, time.Second, &stubRunner{})

	_, err := c.GetForTenant(context.Background(), "tenant-a", "https://git.acme.com/x.git")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RunnerProvider")

	err = c.RunReverseForTenant(context.Background(), "tenant-a", "/src", "/dst", []string{"a"}, nil, nil, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RunnerProvider")
}

// TestSingleTenantUnchanged_WithProvider — building a cache WITH a provider must
// not alter the single-tenant on-disk layout: Get still uses the bare
// sha256(upstream) path (no tenant prefix), byte-identical to a New() cache.
func TestSingleTenantUnchanged_WithProvider(t *testing.T) {
	provider := newTenantStubProvider()

	withProvider, _ := newTenantCache(t, 0, provider)
	plain, _ := newCache(t, 0, &stubRunner{})

	const upstream = "https://git.acme.com/payments/api.git"

	// The single-tenant RepoDir is computed identically (relative to each root)
	// whether or not a provider is attached — assert the repos/<sha>/bare.git
	// tail matches.
	relWith, err := filepath.Rel(filepathDir2(withProvider.RepoDir(upstream)), withProvider.RepoDir(upstream))
	require.NoError(t, err)
	relPlain, err := filepath.Rel(filepathDir2(plain.RepoDir(upstream)), plain.RepoDir(upstream))
	require.NoError(t, err)
	assert.Equal(t, relPlain, relWith)

	// The sha segment must be IDENTICAL (provider attachment must not change the
	// single-tenant key).
	assert.Equal(t, shaSegment(plain.RepoDir(upstream)), shaSegment(withProvider.RepoDir(upstream)),
		"attaching a provider must not change the single-tenant sha256(upstream) key")

	// And it must DIFFER from the tenant-scoped sha for the same upstream.
	assert.NotEqual(t, shaSegment(withProvider.RepoDir(upstream)),
		shaSegment(withProvider.RepoDirForTenant("tenant-a", upstream)),
		"single-tenant and tenant-scoped keyspaces are disjoint")

	// Single-tenant Get on the provider cache still works (uses the stored
	// single-tenant runner, not the provider).
	_, err = withProvider.Get(context.Background(), upstream)
	require.NoError(t, err)
}

// shaSegment returns the <sha> path component of <root>/repos/<sha>/bare.git.
func shaSegment(repoDir string) string {
	return filepath.Base(filepath.Dir(repoDir))
}

// filepathDir2 returns the grandparent of repoDir (the repos/ dir).
func filepathDir2(repoDir string) string {
	return filepath.Dir(filepath.Dir(repoDir))
}
