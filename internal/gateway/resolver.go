// DB-backed multi-tenant repo resolution (Phase 10).
//
// When a RepoResolver is wired via WithRepoResolver, the gateway routes
// /<tenant>/<repo...> by resolving the tenant slug and tenant-relative repo
// path against the Postgres-backed registry (Phase 8 tenancy data-access
// layer) instead of the in-memory repoMap built from repos.yaml. The
// single-tenant repoMap path is left fully intact: when no resolver is set,
// routing behaves exactly as before.
//
// Fail-closed: an unknown tenant OR an unknown repo resolves to found=false,
// which routeRequest turns into a 404 "repository not found" — the same
// fail-closed contract as the single-tenant D-04 routing.
package gateway

import (
	"context"
	"errors"
	"fmt"

	"github.com/zkarahacane/lethe/internal/crypto"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// ErrTenantSuspended is the sentinel a resolver returns when a tenant exists but
// its org status is "suspended" (D-11 / MGMT-04 / SC#4). routeTenant maps it to
// 403 — DISTINCT from the unknown-tenant found=false path that maps to 404. The
// distinction matters: a suspended org's git ops must be denied with 403 (the
// org is known to exist), while an unknown tenant must not have its existence
// revealed (404). The message names nothing secret.
var ErrTenantSuspended = errors.New("gateway: tenant suspended")

// ResolvedRepo is the result of resolving a (tenantSlug, repoPath) pair. It
// carries the upstream Git URL the gateway proxies to, the tenant/repo IDs
// (Phase 12 RBAC authorizes on these), and — new in Phase 15 — the per-repo
// upstream auth type plus the DECRYPTED credential when the repo authenticates
// to a private upstream.
//
// A small result struct (rather than a wide multi-value return) keeps the
// RepoResolver signature readable as more fields accrue (PATTERNS.md).
//
// Security (D-04): Credential is the PLAINTEXT upstream credential, decrypted
// inside the gateway. It is a transient field that crosses to the clone/fetch
// injection point and is NEVER serialized into a DTO, written to the persisted
// git remote, placed in the cache key, or logged. Upstream stays the CLEAN URL
// — the credential travels alongside it, never concatenated into it.
type ResolvedRepo struct {
	Upstream         string
	TenantID         string
	RepoID           string
	UpstreamAuthType string
	Credential       []byte
}

// RepoResolver resolves a (tenantSlug, repoPath) pair to a ResolvedRepo.
//
// This is a consumer-defined interface: the gateway declares exactly the shape
// it needs and the DB-backed implementation (dbRepoResolver) satisfies it.
// Tests substitute a fast in-memory fake without a database.
//
// Resolve MUST return found=false (and a nil error) for an unknown tenant or
// an unknown repo, so the caller fails closed with a 404. A non-nil error is
// reserved for infrastructure failures (e.g. the database is unreachable, or a
// credential fails to decrypt), which the caller surfaces as a 502 rather than
// a 404 — never a silent unauthenticated fallback.
type RepoResolver interface {
	Resolve(ctx context.Context, tenantSlug, repoPath string) (ResolvedRepo, bool, error)
}

// tenantBySlug is the narrow slice of tenancy.TenantRepo the resolver consumes:
// resolve a tenant by its slug. Declared here (consumer-defined) so the decrypt
// behavior is unit-testable with a fast fake, while *tenancy.TenantRepo
// satisfies it in production.
type tenantBySlug interface {
	GetBySlug(ctx context.Context, slug string) (*tenancy.Tenant, bool, error)
}

// repoByPath is the narrow slice of tenancy.RepoRepo the resolver consumes:
// resolve a repo by tenant-relative path. *tenancy.RepoRepo satisfies it.
type repoByPath interface {
	GetByPath(ctx context.Context, tenantID, path string) (*tenancy.Repo, bool, error)
}

// dbRepoResolver is the Postgres-backed RepoResolver. It composes the Phase 8
// tenancy data-access layer: GetBySlug resolves the tenant, then GetByPath
// resolves the repo within that tenant. Both lookups fail closed. For a
// token-auth repo it decrypts repos.upstream_credential with the gateway's
// derived credential key (credKey) — the decrypt happens ONLY here, inside the
// gateway.
type dbRepoResolver struct {
	tenants tenantBySlug
	repos   repoByPath
	credKey []byte
}

// NewDBRepoResolver constructs a DB-backed RepoResolver over the Phase 8
// tenancy repos. All arguments must be non-nil/non-empty: tenants and repos are
// the data-access layer; credKey is the gateway's derived credential key
// (crypto.DeriveCredentialKey from LETHE_SECRET) used to decrypt token repos.
func NewDBRepoResolver(tenants *tenancy.TenantRepo, repos *tenancy.RepoRepo, credKey []byte) RepoResolver {
	if tenants == nil || repos == nil {
		panic("gateway: NewDBRepoResolver requires non-nil tenant and repo repos")
	}
	if len(credKey) == 0 {
		panic("gateway: NewDBRepoResolver requires a non-empty credential key")
	}
	return &dbRepoResolver{tenants: tenants, repos: repos, credKey: credKey}
}

// Resolve looks up the tenant by slug, then the repo by tenant-relative path.
// Unknown tenant or unknown repo => found=false (fail-closed 404). A genuine
// query failure — or a credential that fails to decrypt — is returned as an
// error and surfaced as a 502 by the caller (never a silent public fallback).
//
// For a token-auth repo with a non-nil ciphertext, the credential is decrypted
// here with the gateway's credential key and placed in ResolvedRepo.Credential.
// The credential and key are NEVER included in an error message (D-04).
func (r *dbRepoResolver) Resolve(ctx context.Context, tenantSlug, repoPath string) (ResolvedRepo, bool, error) {
	tenant, ok, err := r.tenants.GetBySlug(ctx, tenantSlug)
	if err != nil {
		return ResolvedRepo{}, false, fmt.Errorf("gateway: resolve tenant %q: %w", tenantSlug, err)
	}
	if !ok {
		return ResolvedRepo{}, false, nil
	}

	// D-11 / MGMT-04 / SC#4: a known-but-suspended org is denied at the single
	// resolution chokepoint (every git op flows through GetBySlug — there is no
	// cached resolution that skips it, T-16-14). The distinct ErrTenantSuspended
	// sentinel makes routeTenant respond 403, NOT the 404 reserved for an unknown
	// tenant. Re-activation (status back to "active") restores access with no data
	// mutation — this is a pure read of the soft status flag.
	if tenant.Status == "suspended" {
		return ResolvedRepo{}, false, ErrTenantSuspended
	}

	repo, ok, err := r.repos.GetByPath(ctx, tenant.ID, repoPath)
	if err != nil {
		return ResolvedRepo{}, false, fmt.Errorf("gateway: resolve repo %q/%q: %w", tenantSlug, repoPath, err)
	}
	if !ok {
		return ResolvedRepo{}, false, nil
	}

	out := ResolvedRepo{
		Upstream:         repo.Upstream,
		TenantID:         tenant.ID,
		RepoID:           repo.ID,
		UpstreamAuthType: repo.UpstreamAuthType,
	}

	// Decrypt only a token repo that actually carries ciphertext. A decrypt
	// failure is an error (-> 502), NOT a silent public fallback (T-15-14).
	// The error message intentionally names only the tenant/repo, never the
	// credential bytes or the key (D-04).
	if repo.UpstreamAuthType == string(tenancy.UpstreamAuthToken) && len(repo.UpstreamCredential) > 0 {
		plaintext, derr := crypto.Decrypt(r.credKey, repo.UpstreamCredential)
		if derr != nil {
			return ResolvedRepo{}, false, fmt.Errorf("gateway: decrypt credential for %q/%q: %w", tenantSlug, repoPath, derr)
		}
		out.Credential = plaintext
	}

	return out, true, nil
}

// splitTenantRepo splits a routing candidate (already stripped of the Smart
// HTTP suffix and .git tail by parseGitPath) into its first segment (the
// tenant slug) and the remainder (the tenant-relative repo path, which may
// itself contain slashes, e.g. "payments/api").
//
// Returns ok=false when there is no remainder after the first segment — a bare
// tenant slug with no repo path is not routable and must fail closed.
func splitTenantRepo(candidate string) (tenantSlug, repoPath string, ok bool) {
	for i := 0; i < len(candidate); i++ {
		if candidate[i] == '/' {
			tenantSlug = candidate[:i]
			repoPath = candidate[i+1:]
			if tenantSlug == "" || repoPath == "" {
				return "", "", false
			}
			return tenantSlug, repoPath, true
		}
	}
	// No slash: only a tenant slug, no repo path — not routable.
	return "", "", false
}
