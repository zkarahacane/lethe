// repo_test.go exercises the OPT-IN per-repo cache surface (Phase 17): per-repo
// keying disjoint from the tenant + single-tenant keyspaces, distinct on-disk
// bare repos per (tenant, repo), per-repo fingerprint invalidation, empty-
// fingerprint fail-closed, and the fail-closed behaviour when the wired provider
// does not implement RepoRunnerProvider. It reuses the stubRunner the single-
// tenant tests use, wrapped in a repoStubProvider that satisfies BOTH the
// tenant-scoped RunnerProvider and the per-repo RepoRunnerProvider.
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

// repoStubProvider satisfies cache.RunnerProvider AND cache.RepoRunnerProvider.
// It hands out a distinct stubRunner per (tenantID, repoID) and a per-repo
// fingerprint configurable via the fps map (keyed "tenantID\x00repoID") so the
// per-repo invalidation path can be exercised deterministically. The tenant-only
// RunnerFor/FingerprintFor are present so the same provider can back both
// surfaces of a NewWithProvider cache.
type repoStubProvider struct {
	mu          sync.Mutex
	repoRunners map[string]*stubRunner // "tid\x00rid" -> runner
	fps         map[string]string      // "tid\x00rid" -> fingerprint
	runErr      error                  // optional: RunnerForRepo returns this
	fpErr       error                  // optional: FingerprintForRepo returns this
}

func newRepoStubProvider() *repoStubProvider {
	return &repoStubProvider{
		repoRunners: make(map[string]*stubRunner),
		fps:         make(map[string]string),
	}
}

func repoStubKey(tenantID, repoID string) string { return tenantID + "\x00" + repoID }

// tenant-scoped surface (used only so NewWithProvider accepts the provider).
func (p *repoStubProvider) RunnerFor(tenantID string) (cache.Runner, error) {
	return p.runnerForRepo(tenantID, ""), nil
}

func (p *repoStubProvider) FingerprintFor(tenantID string) (string, error) {
	return "fp-tenant-" + tenantID, nil
}

func (p *repoStubProvider) runnerForRepo(tenantID, repoID string) *stubRunner {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := repoStubKey(tenantID, repoID)
	r, ok := p.repoRunners[k]
	if !ok {
		r = &stubRunner{}
		p.repoRunners[k] = r
	}
	return r
}

func (p *repoStubProvider) RunnerForRepo(tenantID, repoID string) (cache.Runner, error) {
	if p.runErr != nil {
		return nil, p.runErr
	}
	return p.runnerForRepo(tenantID, repoID), nil
}

func (p *repoStubProvider) FingerprintForRepo(tenantID, repoID string) (string, error) {
	if p.fpErr != nil {
		return "", p.fpErr
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if fp, ok := p.fps[repoStubKey(tenantID, repoID)]; ok {
		return fp, nil
	}
	return "fp-" + tenantID + "-" + repoID, nil
}

func (p *repoStubProvider) setRepoFingerprint(tenantID, repoID, fp string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fps[repoStubKey(tenantID, repoID)] = fp
}

// tenantOnlyProvider implements RunnerProvider but NOT RepoRunnerProvider, to
// prove the per-repo Get fails closed when the wired provider lacks the per-repo
// surface.
type tenantOnlyProvider struct{}

func (tenantOnlyProvider) RunnerFor(string) (cache.Runner, error) { return &stubRunner{}, nil }
func (tenantOnlyProvider) FingerprintFor(string) (string, error)  { return "fp", nil }

func newRepoCache(t *testing.T, ttl time.Duration, provider cache.RunnerProvider) (*cache.Cache, string) {
	t.Helper()
	root := t.TempDir()
	c, err := cache.NewWithProvider(root, ttl, &stubRunner{}, "single-tenant-fp", provider)
	require.NoError(t, err)
	return c, root
}

// TestRepoKeying_DistinctFromTenantAndSingleTenant proves the per-repo on-disk
// key is disjoint from BOTH the single-tenant key and the tenant key, and that
// two repos in one tenant cloning the same upstream get distinct dirs.
func TestRepoKeying_DistinctFromTenantAndSingleTenant(t *testing.T) {
	provider := newRepoStubProvider()
	c, root := newRepoCache(t, 0, provider)

	const upstream = "https://git.acme.com/payments/api.git"

	single := c.RepoDir(upstream)
	tenant := c.RepoDirForTenant("tenant-a", upstream)
	repoA := c.RepoDirForRepo("tenant-a", "repo-1", upstream)
	repoB := c.RepoDirForRepo("tenant-a", "repo-2", upstream)

	assert.NotEqual(t, single, repoA, "per-repo entry must not reuse the single-tenant dir")
	assert.NotEqual(t, tenant, repoA, "per-repo entry must not reuse the tenant dir (repoID dimension is real)")
	assert.NotEqual(t, repoA, repoB, "two repos in one tenant on same upstream must use distinct dirs (cross-repo isolation)")
	assert.Equal(t, repoA, c.RepoDirForRepo("tenant-a", "repo-1", upstream), "same (tenant,repo,upstream) → same dir")

	// All four live under <root>/repos/<64-hex>/bare.git.
	for _, dir := range []string{single, tenant, repoA, repoB} {
		rel, err := filepath.Rel(root, dir)
		require.NoError(t, err)
		parts := strings.Split(rel, string(filepath.Separator))
		require.Len(t, parts, 3)
		assert.Equal(t, "repos", parts[0])
		assert.Len(t, parts[1], 64, "dir name is sha256 hex (64 chars)")
		assert.Equal(t, "bare.git", parts[2])
	}

	// MarksDirForRepo is the parent of the repo bare.git.
	assert.Equal(t, filepath.Dir(repoA), c.MarksDirForRepo("tenant-a", "repo-1", upstream))
}

// TestGetForRepo_DistinctBareReposPerRepo proves two repos in the SAME tenant
// cloning the SAME upstream each resolve a DISTINCT bare.git and each invoke
// their OWN runner exactly once — the cross-repo config isolation guarantee.
func TestGetForRepo_DistinctBareReposPerRepo(t *testing.T) {
	provider := newRepoStubProvider()
	c, _ := newRepoCache(t, time.Hour, provider)

	const tenantID = "tenant-a"
	const upstream = "https://git.acme.com/same.git"

	pathA, err := c.GetForRepo(context.Background(), tenantID, "repo-1", upstream)
	require.NoError(t, err)
	pathB, err := c.GetForRepo(context.Background(), tenantID, "repo-2", upstream)
	require.NoError(t, err)

	assert.NotEqual(t, pathA, pathB, "two repos in one tenant serve from distinct bare repos")
	assert.Equal(t, int32(1), provider.runnerForRepo(tenantID, "repo-1").Count(), "repo-1 runner runs exactly once")
	assert.Equal(t, int32(1), provider.runnerForRepo(tenantID, "repo-2").Count(), "repo-2 runner runs exactly once")

	// Each repo's fingerprint sentinel is written under its OWN marks dir.
	fpA, err := os.ReadFile(filepath.Join(c.MarksDirForRepo(tenantID, "repo-1", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-tenant-a-repo-1", string(fpA))
	fpB, err := os.ReadFile(filepath.Join(c.MarksDirForRepo(tenantID, "repo-2", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-tenant-a-repo-2", string(fpB))
}

// TestGetForRepo_ToggleTakesEffectNextClone proves rotating ONLY repo-1's
// fingerprint (a per-repo toggle change) wipes + rebuilds repo-1's cache on the
// next clone, while repo-2 in the same tenant is untouched (SC#2 + cross-repo
// isolation).
func TestGetForRepo_ToggleTakesEffectNextClone(t *testing.T) {
	provider := newRepoStubProvider()
	provider.setRepoFingerprint("tenant-a", "repo-1", "fp-r1-v1")
	provider.setRepoFingerprint("tenant-a", "repo-2", "fp-r2-v1")
	c, _ := newRepoCache(t, 0, provider) // ttl=0: every Get hits the slow path

	const upstream = "https://git.acme.com/same.git"

	_, err := c.GetForRepo(context.Background(), "tenant-a", "repo-1", upstream)
	require.NoError(t, err)
	_, err = c.GetForRepo(context.Background(), "tenant-a", "repo-2", upstream)
	require.NoError(t, err)
	require.Equal(t, int32(1), provider.runnerForRepo("tenant-a", "repo-1").Count())
	require.Equal(t, int32(1), provider.runnerForRepo("tenant-a", "repo-2").Count())

	// Rotate ONLY repo-1's fingerprint (simulating a per-repo category toggle).
	provider.setRepoFingerprint("tenant-a", "repo-1", "fp-r1-v2")

	_, err = c.GetForRepo(context.Background(), "tenant-a", "repo-1", upstream)
	require.NoError(t, err)
	assert.Equal(t, int32(2), provider.runnerForRepo("tenant-a", "repo-1").Count(),
		"repo-1 fingerprint rotation must trigger a rebuild on the next clone")

	fpR1, err := os.ReadFile(filepath.Join(c.MarksDirForRepo("tenant-a", "repo-1", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-r1-v2", string(fpR1), "repo-1 sentinel rewritten to the rotated fingerprint")

	// repo-2's on-disk sentinel is still its v1 value — repo-1's rotation never
	// touched repo-2's dir (cross-repo isolation).
	fpR2, err := os.ReadFile(filepath.Join(c.MarksDirForRepo("tenant-a", "repo-2", upstream), "patterns.fp"))
	require.NoError(t, err)
	assert.Equal(t, "fp-r2-v1", string(fpR2), "repo-2 sentinel untouched by repo-1 rotation")
}

// TestGetForRepo_EmptyFingerprintFailsClosed proves an empty per-repo
// fingerprint is rejected (mirrors GetForTenantWithAuth), so the cache never
// serves an entry with a missing fingerprint sentinel.
func TestGetForRepo_EmptyFingerprintFailsClosed(t *testing.T) {
	provider := newRepoStubProvider()
	provider.setRepoFingerprint("tenant-a", "repo-1", "")
	c, _ := newRepoCache(t, time.Hour, provider)

	_, err := c.GetForRepo(context.Background(), "tenant-a", "repo-1", "https://git.acme.com/x.git")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty fingerprint")
}

// TestGetForRepo_ProviderLacksRepoSurface_FailsClosed proves that a cache wired
// with a provider that implements RunnerProvider but NOT RepoRunnerProvider
// rejects the per-repo Get rather than panicking or silently degrading.
func TestGetForRepo_ProviderLacksRepoSurface_FailsClosed(t *testing.T) {
	c, _ := newRepoCache(t, time.Hour, tenantOnlyProvider{})

	_, err := c.GetForRepo(context.Background(), "tenant-a", "repo-1", "https://git.acme.com/x.git")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RepoRunnerProvider")
}

// TestInvalidateForRepo proves the per-(tenant,repo) invalidation (Phase 26 Plan
// 02, Task 2) removes ONLY the freezing repo's on-disk subtree and clears ONLY
// its TTL entry, forcing the next clone to rebuild — while a sibling repo in the
// same tenant on the same upstream is left completely untouched (T-26.2-03,
// no cross-repo invalidation).
func TestInvalidateForRepo(t *testing.T) {
	provider := newRepoStubProvider()
	// ttl=time.Hour so a warm entry takes the FAST path — proving the invalidate
	// clears the TTL entry (the next Get must rebuild, not fast-path-serve stale).
	c, _ := newRepoCache(t, time.Hour, provider)

	const tenantID = "tenant-a"
	const upstream = "https://git.acme.com/same.git"

	// Warm BOTH repos.
	_, err := c.GetForRepo(context.Background(), tenantID, "repo-1", upstream)
	require.NoError(t, err)
	_, err = c.GetForRepo(context.Background(), tenantID, "repo-2", upstream)
	require.NoError(t, err)
	require.Equal(t, int32(1), provider.runnerForRepo(tenantID, "repo-1").Count())
	require.Equal(t, int32(1), provider.runnerForRepo(tenantID, "repo-2").Count())

	// Both per-repo subtrees exist on disk.
	dir1 := c.MarksDirForRepo(tenantID, "repo-1", upstream)
	dir2 := c.MarksDirForRepo(tenantID, "repo-2", upstream)
	require.DirExists(t, dir1)
	require.DirExists(t, dir2)

	// Invalidate ONLY repo-1 (the freeze target).
	require.NoError(t, c.InvalidateForRepo(tenantID, "repo-1", upstream))

	// repo-1's subtree is gone; repo-2's is untouched (cross-repo isolation).
	assert.NoDirExists(t, dir1, "InvalidateForRepo must remove the per-repo subtree")
	assert.DirExists(t, dir2, "InvalidateForRepo must NOT touch a sibling repo's subtree")

	// repo-1's bare.git is gone too.
	assert.NoDirExists(t, c.RepoDirForRepo(tenantID, "repo-1", upstream))

	// Next clone of repo-1 rebuilds (TTL entry cleared → slow path) and its runner
	// runs a SECOND time. repo-2 stays warm (fast path) — its runner is NOT re-run.
	_, err = c.GetForRepo(context.Background(), tenantID, "repo-1", upstream)
	require.NoError(t, err)
	assert.Equal(t, int32(2), provider.runnerForRepo(tenantID, "repo-1").Count(),
		"after InvalidateForRepo, the next clone must rebuild repo-1 (TTL entry cleared)")

	_, err = c.GetForRepo(context.Background(), tenantID, "repo-2", upstream)
	require.NoError(t, err)
	assert.Equal(t, int32(1), provider.runnerForRepo(tenantID, "repo-2").Count(),
		"repo-2 must stay warm — its TTL entry was never cleared by repo-1's invalidate")
}

// TestProviderlessCache_RepoMethodsFailClosed proves a cache built via New (no
// provider) rejects the per-repo Get/RunReverse rather than panicking.
func TestProviderlessCache_RepoMethodsFailClosed(t *testing.T) {
	c, _ := newCache(t, time.Second, &stubRunner{})

	_, err := c.GetForRepo(context.Background(), "tenant-a", "repo-1", "https://git.acme.com/x.git")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RunnerProvider")

	err = c.RunReverseForRepo(context.Background(), "tenant-a", "repo-1", "/src", "/dst", []string{"a"}, nil, nil, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RunnerProvider")
}
