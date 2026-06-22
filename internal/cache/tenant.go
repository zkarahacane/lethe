// tenant.go adds the OPT-IN tenant-scoped surface of the cache (Phase 13A).
//
// Motivation: Phase 9 mints a distinct per-tenant engine (per-tenant HKDF
// secret → per-tenant fakes for the same original infrastructure value). For
// that isolation to actually take effect on the clone/push data-path, two
// tenants cloning the SAME upstream must land in SEPARATE on-disk bare repos,
// each anonymized with its OWN engine. This file provides that without
// touching the single-tenant surface:
//
//   - A consumer-defined RunnerProvider yields the per-tenant Runner (and its
//     per-tenant fingerprint) on demand.
//   - The tenant path key is sha256(tenantID || NUL || upstream), DISJOINT from
//     the single-tenant key sha256(upstream), so the existing single-tenant
//     layout is never reused or collided with.
//   - GetForTenant / RunReverseForTenant / RepoDirForTenant / MarksDirForTenant
//     / AcquirePushLockForTenant mirror their single-tenant counterparts and
//     reuse the SAME locking / double-checked-refresh / fingerprint-sentinel /
//     reap internals via the shared getScope helper in cache.go.
//
// When a Cache is built WITHOUT a provider (the single-tenant default), the
// tenant-scoped methods are simply never called by the gateway — the existing
// Get/RunReverse path is byte-identical.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"time"
)

// RunnerProvider is the consumer-defined contract (per CLAUDE.md "Interfaces
// defined by the consumer") that yields the per-tenant refresh pipeline and the
// per-tenant fingerprint. internal/pipeline (or the gateway) provides a concrete
// implementation backed by an *engine.Registry; placing the interface here keeps
// the cache free of any engine/pipeline import.
//
// RunnerFor returns the Runner bound to tenantID's engine. FingerprintFor
// returns the tenant's pattern/secret fingerprint — a tenant's cache must
// invalidate when ITS engine's fingerprint changes (per-tenant HKDF secret →
// per-tenant fingerprint), so the fingerprint is threaded per tenant rather than
// reusing the single-tenant c.fingerprint. Both may return a wrapped error when
// the tenant's engine cannot be built (e.g. a transient store-factory failure),
// in which case the tenant-scoped Get fails closed and a later retry can succeed.
type RunnerProvider interface {
	RunnerFor(tenantID string) (Runner, error)
	FingerprintFor(tenantID string) (string, error)
}

// RepoRunnerProvider is the per-repo extension of RunnerProvider (Phase 17,
// D-03/D-04). It yields the runner + fingerprint for a (tenantID, repoID) pair
// so a repo with a per-repo mapping-config override clones from its OWN engine
// (its resolved PatternSet) into its OWN on-disk bare repo, while a repo with no
// override resolves byte-identically to the per-tenant path (Alt B).
//
// It is a SEPARATE interface from RunnerProvider rather than a widening so the
// existing tenant-scoped path is untouched: GetForRepoWithAuth type-asserts the
// stored provider to RepoRunnerProvider and fails closed if the provider does
// not implement it (the tenant-only providers used by older wiring). The gateway
// supplies a registryRunnerProvider that satisfies BOTH interfaces.
//
// RunnerForRepo returns the Runner bound to (tenantID, repoID)'s engine.
// FingerprintForRepo returns that repo's pattern/secret fingerprint — folding
// the resolved per-repo config hash — so a per-repo toggle rotates the
// fingerprint and the existing sentinel-mismatch invalidation re-anonymizes on
// the next clone (SC#2). A repo with no override returns the SAME fingerprint as
// the tenant default, keeping its cache warm.
type RepoRunnerProvider interface {
	RunnerForRepo(tenantID, repoID string) (Runner, error)
	FingerprintForRepo(tenantID, repoID string) (string, error)
}

// NewWithProvider constructs a Cache that supports BOTH the single-tenant
// surface (Get/RunReverse/...) AND the tenant-scoped surface
// (GetForTenant/RunReverseForTenant/...). It is a strict superset of New: the
// runner + fingerprint back the single-tenant path exactly as New wires them,
// and provider backs the tenant-scoped path. A nil provider is rejected — use
// New for the provider-less single-tenant cache.
//
// Validation mirrors New (non-empty root, non-nil runner, non-negative ttl,
// non-empty fingerprint) plus the non-nil provider gate.
func NewWithProvider(root string, ttl time.Duration, runner Runner, fingerprint string, provider RunnerProvider) (*Cache, error) {
	if provider == nil {
		return nil, fmt.Errorf("cache: provider must not be nil")
	}
	c, err := New(root, ttl, runner, fingerprint)
	if err != nil {
		return nil, err
	}
	c.provider = provider
	return c, nil
}

// tenantKey is the disjoint per-tenant cache key: sha256(tenantID || NUL ||
// upstream). The NUL separator prevents any (tenantID, upstream) pair from
// colliding with a different pair whose concatenation happens to coincide.
// Because the single-tenant key is sha256(upstream) — no tenant prefix, no NUL
// — the two keyspaces are disjoint and the single-tenant on-disk layout is
// never reused by a tenant-scoped entry.
func tenantKey(tenantID, upstream string) [sha256.Size]byte {
	return sha256.Sum256([]byte(tenantID + "\x00" + upstream))
}

// tenantDir is the per-(tenant,upstream) cache directory under <root>/repos/.
func (c *Cache) tenantDir(tenantID, upstream string) string {
	return c.dirForKey(tenantKey(tenantID, upstream))
}

// RepoDirForTenant is the bare-repo path for (tenantID, upstream) — the
// tenant-scoped mirror of RepoDir.
func (c *Cache) RepoDirForTenant(tenantID, upstream string) string {
	return filepath.Join(c.tenantDir(tenantID, upstream), "bare.git")
}

// MarksDirForTenant is the parent directory of the tenant's bare.git (marks,
// lockfiles, sidecar) — the tenant-scoped mirror of MarksDir.
func (c *Cache) MarksDirForTenant(tenantID, upstream string) string {
	return c.tenantDir(tenantID, upstream)
}

// tenantLockKey is the lock/lastFetch map key for a tenant entry. It embeds the
// hex tenant-scoped digest so it can never collide with a single-tenant key
// (which is the raw upstream URL string) nor with another tenant's key.
func tenantLockKey(tenantID, upstream string) string {
	sum := tenantKey(tenantID, upstream)
	return "tenant:" + hex.EncodeToString(sum[:])
}

// GetForTenant is the tenant-scoped mirror of Get: it serves (tenantID,
// upstream) from a DISTINCT on-disk bare repo, refreshing via the tenant's own
// Runner (from the provider) and validating the tenant's own fingerprint
// sentinel. It reuses the shared get() body, so the locking, double-checked
// refresh, fingerprint invalidation, lockfile and sidecar discipline are
// identical to the single-tenant path.
//
// Requires a provider (NewWithProvider); a provider-less cache returns an error.
func (c *Cache) GetForTenant(ctx context.Context, tenantID, upstream string) (string, error) {
	return c.GetForTenantWithAuth(ctx, tenantID, upstream, "", nil)
}

// GetForTenantWithAuth is the upstream-auth variant of GetForTenant (Phase 15).
// It is identical to GetForTenant — SAME tenant-scoped lockKey/marksDir/repoDir
// (sha256(tenantID || NUL || clean-upstream), T-15-12), SAME per-tenant runner +
// fingerprint from the provider — except that it threads the resolved per-repo
// auth type + decrypted credential through the slow path so a token repo's
// per-tenant clone and every incremental fetch authenticate to the real upstream
// (MGMT-06). An empty authType is exactly GetForTenant (the public path).
//
// The credential is a transient secret injected via a `-c http.<base>.extraHeader`
// flag by the tenant's runner; it never enters the (tenant-scoped) cache key,
// the persisted git remote, a log line, or a sidecar.
func (c *Cache) GetForTenantWithAuth(ctx context.Context, tenantID, upstream, authType string, credential []byte) (string, error) {
	if c.provider == nil {
		return "", fmt.Errorf("cache: GetForTenant requires a RunnerProvider")
	}
	runner, err := c.provider.RunnerFor(tenantID)
	if err != nil {
		return "", fmt.Errorf("cache: runner for tenant %s: %w", tenantID, err)
	}
	fp, err := c.provider.FingerprintFor(tenantID)
	if err != nil {
		return "", fmt.Errorf("cache: fingerprint for tenant %s: %w", tenantID, err)
	}
	if fp == "" {
		return "", fmt.Errorf("cache: empty fingerprint for tenant %s", tenantID)
	}
	return c.get(ctx, getScope{
		lockKey:     tenantLockKey(tenantID, upstream),
		marksDir:    c.MarksDirForTenant(tenantID, upstream),
		repoDir:     c.RepoDirForTenant(tenantID, upstream),
		upstream:    upstream,
		runner:      runner,
		fingerprint: fp,
		authType:    authType,
		credential:  credential,
	})
}

// repoKey is the disjoint per-repo cache key: sha256(tenantID || NUL || repoID
// || NUL || upstream). The two NUL separators prevent any (tenantID, repoID,
// upstream) triple from colliding with a different triple whose concatenation
// happens to coincide, AND keep the keyspace disjoint from tenantKey (which
// hashes only two NUL-separated fields) and from the single-tenant key
// (sha256(upstream), no tenant prefix). So two repos in one tenant cloning the
// same upstream land in two distinct on-disk bare repos when their resolved
// configs differ (D-03/D-04/SC#2 cross-repo isolation).
func repoKey(tenantID, repoID, upstream string) [sha256.Size]byte {
	return sha256.Sum256([]byte(tenantID + "\x00" + repoID + "\x00" + upstream))
}

// repoDir is the per-(tenant,repo,upstream) cache directory under <root>/repos/.
func (c *Cache) repoDir(tenantID, repoID, upstream string) string {
	return c.dirForKey(repoKey(tenantID, repoID, upstream))
}

// RepoDirForRepo is the bare-repo path for (tenantID, repoID, upstream) — the
// per-repo mirror of RepoDirForTenant.
func (c *Cache) RepoDirForRepo(tenantID, repoID, upstream string) string {
	return filepath.Join(c.repoDir(tenantID, repoID, upstream), "bare.git")
}

// MarksDirForRepo is the parent directory of the repo's bare.git (marks,
// lockfiles, sidecar, patterns.fp sentinel) — the per-repo mirror of
// MarksDirForTenant.
func (c *Cache) MarksDirForRepo(tenantID, repoID, upstream string) string {
	return c.repoDir(tenantID, repoID, upstream)
}

// repoLockKey is the lock/lastFetch map key for a per-repo entry. It embeds the
// hex per-repo digest under a distinct "repo:" prefix so it can never collide
// with a tenant entry ("tenant:" prefix) nor a single-tenant key (the raw
// upstream URL string) nor another repo's key. The distinct prefix is what keeps
// the three keyspaces provably disjoint (T-17-05).
func repoLockKey(tenantID, repoID, upstream string) string {
	sum := repoKey(tenantID, repoID, upstream)
	return "repo:" + hex.EncodeToString(sum[:])
}

// GetForRepo is the per-repo mirror of GetForTenant: it serves (tenantID,
// repoID, upstream) from a DISTINCT on-disk bare repo, refreshing via the repo's
// own Runner (from a RepoRunnerProvider) and validating the repo's own
// fingerprint sentinel. It reuses the shared get() body, so the locking,
// double-checked refresh, fingerprint invalidation, lockfile and sidecar
// discipline are identical to the single-tenant and tenant-scoped paths.
//
// Requires a provider that implements RepoRunnerProvider; a provider that does
// not (or a provider-less cache) returns an error (fail closed).
func (c *Cache) GetForRepo(ctx context.Context, tenantID, repoID, upstream string) (string, error) {
	return c.GetForRepoWithAuth(ctx, tenantID, repoID, upstream, "", nil)
}

// GetForRepoWithAuth is the upstream-auth variant of GetForRepo. It mirrors
// GetForTenantWithAuth exactly — SAME per-repo lockKey/marksDir/repoDir
// (sha256(tenantID || NUL || repoID || NUL || clean-upstream)), the repo's own
// runner + fingerprint from the RepoRunnerProvider — except the cache key carries
// the repoID dimension. An empty authType is exactly GetForRepo (the public
// path). The credential never enters the (per-repo) cache key; it travels only
// through the transient extraHeader injection in the runner.
func (c *Cache) GetForRepoWithAuth(ctx context.Context, tenantID, repoID, upstream, authType string, credential []byte) (string, error) {
	if c.provider == nil {
		return "", fmt.Errorf("cache: GetForRepo requires a RunnerProvider")
	}
	rp, ok := c.provider.(RepoRunnerProvider)
	if !ok {
		return "", fmt.Errorf("cache: GetForRepo requires a RepoRunnerProvider")
	}
	runner, err := rp.RunnerForRepo(tenantID, repoID)
	if err != nil {
		return "", fmt.Errorf("cache: runner for repo %s/%s: %w", tenantID, repoID, err)
	}
	fp, err := rp.FingerprintForRepo(tenantID, repoID)
	if err != nil {
		return "", fmt.Errorf("cache: fingerprint for repo %s/%s: %w", tenantID, repoID, err)
	}
	if fp == "" {
		return "", fmt.Errorf("cache: empty fingerprint for repo %s/%s", tenantID, repoID)
	}
	return c.get(ctx, getScope{
		lockKey:     repoLockKey(tenantID, repoID, upstream),
		marksDir:    c.MarksDirForRepo(tenantID, repoID, upstream),
		repoDir:     c.RepoDirForRepo(tenantID, repoID, upstream),
		upstream:    upstream,
		runner:      runner,
		fingerprint: fp,
		authType:    authType,
		credential:  credential,
	})
}

// AcquirePushLockForRepo is the per-repo mirror of AcquirePushLockForTenant: it
// takes the per-(tenant,repo,upstream) write lock and returns the release
// closure. The lock is the SAME instance GetForRepo RLocks for this repo entry,
// so a clone queued behind an in-flight repo push blocks until the push releases
// it — identical ordering to the tenant path, isolated per repo.
func (c *Cache) AcquirePushLockForRepo(tenantID, repoID, upstream string) func() {
	mu := c.getOrCreateMu(repoLockKey(tenantID, repoID, upstream))
	mu.Lock()
	return mu.Unlock
}

// TryAcquirePushLockForRepo is the non-blocking variant of
// AcquirePushLockForRepo (Phase 29 ForwardHeldPush): it attempts the SAME
// per-(tenant,repo,upstream) write lock without blocking. ok=false means the
// lock is currently held (an in-flight clone's RLock or another push's Lock);
// the caller owns the retry/deadline policy — an admin approve request must
// never queue indefinitely behind a long clone. On ok=true the returned
// release closure must be called exactly once.
func (c *Cache) TryAcquirePushLockForRepo(tenantID, repoID, upstream string) (func(), bool) {
	mu := c.getOrCreateMu(repoLockKey(tenantID, repoID, upstream))
	if mu.TryLock() {
		return mu.Unlock, true
	}
	return nil, false
}

// MarkFreshForRepo advances the per-(tenant,repo,upstream) TTL clock to now() —
// the per-repo mirror of MarkFreshForTenant. Called from the repo push success
// path so a follow-up repo clone within the TTL window takes the fast path.
func (c *Cache) MarkFreshForRepo(tenantID, repoID, upstream string) {
	key := repoLockKey(tenantID, repoID, upstream)
	c.fetchMu.Lock()
	c.lastFetch[key] = time.Now()
	c.fetchMu.Unlock()
}

// RunReverseForRepo is the per-repo mirror of RunReverseForTenant. It forwards a
// push-direction deanonymize pass to the REPO's runner (from a
// RepoRunnerProvider). Deanonymize is store-driven and the mappings bijection is
// shared per-tenant (no repo dimension, D-06), so the reverse pass restores the
// originals correctly regardless of which repo's engine drives it; routing through
// the repo runner keeps the on-disk bare dir (caller-supplied RepoDirForRepo) and
// the engine consistent with the forward clone path.
//
// Requires a provider implementing RepoRunnerProvider; otherwise it fails closed.
func (c *Cache) RunReverseForRepo(ctx context.Context, tenantID, repoID, srcBareDir, dstBareDir string, posRevs, negRevs []string, exportEnv []string, realParent string) error {
	if c.provider == nil {
		return fmt.Errorf("cache: RunReverseForRepo requires a RunnerProvider")
	}
	rp, ok := c.provider.(RepoRunnerProvider)
	if !ok {
		return fmt.Errorf("cache: RunReverseForRepo requires a RepoRunnerProvider")
	}
	runner, err := rp.RunnerForRepo(tenantID, repoID)
	if err != nil {
		return fmt.Errorf("cache: runner for repo %s/%s: %w", tenantID, repoID, err)
	}
	rev, ok := runner.(reverseRunner)
	if !ok {
		return fmt.Errorf("cache: repo runner does not support RunReverse")
	}
	return rev.RunReverse(ctx, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
}

// AcquirePushLockForTenant is the tenant-scoped mirror of AcquirePushLock: it
// takes the per-(tenant,upstream) write lock and returns the release closure.
// The lock is the SAME instance GetForTenant RLocks for this tenant entry, so a
// clone queued behind an in-flight tenant push blocks until the push releases
// it (sync.RWMutex writer preference) — identical ordering to the single-tenant
// path, isolated per tenant.
func (c *Cache) AcquirePushLockForTenant(tenantID, upstream string) func() {
	mu := c.getOrCreateMu(tenantLockKey(tenantID, upstream))
	mu.Lock()
	return mu.Unlock
}

// MarkFreshForTenant advances the per-(tenant,upstream) TTL clock to now() — the
// tenant-scoped mirror of MarkFresh. Called from the tenant push success path so
// a follow-up tenant clone within the TTL window takes the fast path.
func (c *Cache) MarkFreshForTenant(tenantID, upstream string) {
	key := tenantLockKey(tenantID, upstream)
	c.fetchMu.Lock()
	c.lastFetch[key] = time.Now()
	c.fetchMu.Unlock()
}

// RunReverseForTenant is the tenant-scoped mirror of RunReverse: it forwards a
// push-direction deanonymize pass to the TENANT's runner (from the provider)
// rather than the single stored runner, so a push deanonymizes with the correct
// tenant engine. The srcBareDir/dstBareDir are caller-supplied (the gateway
// derives them from RepoDirForTenant + the tenant shadow dir), so this method
// stays a thin runner dispatch identical in shape to RunReverse.
//
// Requires a provider (NewWithProvider); a provider-less cache returns an error.
func (c *Cache) RunReverseForTenant(ctx context.Context, tenantID, srcBareDir, dstBareDir string, posRevs, negRevs []string, exportEnv []string, realParent string) error {
	if c.provider == nil {
		return fmt.Errorf("cache: RunReverseForTenant requires a RunnerProvider")
	}
	runner, err := c.provider.RunnerFor(tenantID)
	if err != nil {
		return fmt.Errorf("cache: runner for tenant %s: %w", tenantID, err)
	}
	rev, ok := runner.(reverseRunner)
	if !ok {
		return fmt.Errorf("cache: tenant runner does not support RunReverse")
	}
	return rev.RunReverse(ctx, srcBareDir, dstBareDir, posRevs, negRevs, exportEnv, realParent)
}
