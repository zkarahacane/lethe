// GitOps declarative tenant+repo registry (Phase 10).
//
// This file defines a declarative document (tenants.yaml shape) describing the
// desired state of tenants and their repositories, plus a Reconcile function
// that idempotently drives the Postgres-backed registry toward that state. It
// is purely additive: repos.yaml / RepoEntry / LoadAndInject keep working
// unchanged, and the single-tenant gateway path is unaffected.
//
// Design (locked 2026-05-30):
//   - tenant = team/org, addressed by a URL-safe slug.
//   - Repos move from repos.yaml into a DB-backed registry owned by a tenant.
//   - Management is GitOps declarative: a YAML document is the source of truth;
//     Reconcile upserts it into the DB (create missing, update changed
//     upstreams, prune repos absent from the declaration when pruning is on).
//   - Re-running Reconcile with the same input is a no-op (hard requirement).
package config

import (
	"context"
	"fmt"
	"os"
	"regexp"

	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/yaml.v3"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// slugRE matches a URL-safe tenant slug: lowercase alphanumerics separated by
// single hyphens, no leading/trailing/double hyphens. The slug is the first
// path segment in /<tenant>/<repo>, so it must be unambiguous and free of
// slashes or characters that would alter routing.
var slugRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidateSlug enforces the slug shape. Defined here (not in tenancy) so the
// config package owns the slug grammar end to end; it is exported so the
// imperative REST API (internal/api) and the declarative GitOps path share one
// validator rather than diverging.
func ValidateSlug(slug string) error {
	if slug == "" {
		return fmt.Errorf("empty slug")
	}
	if !slugRE.MatchString(slug) {
		return fmt.Errorf("invalid slug %q (want lowercase alphanumerics and single hyphens, e.g. \"acme\" or \"team-x\")", slug)
	}
	return nil
}

// TenantsConfig is the top-level structure of tenants.yaml — the declarative
// GitOps document describing the desired tenant/repo registry state.
//
// Example:
//
//	tenants:
//	  - slug: acme
//	    name: Acme Corp
//	    repos:
//	      - path: payments/api
//	        upstream: https://github.com/acme/payments.git
//	  - slug: globex
//	    name: Globex
//	    repos:
//	      - path: web
//	        upstream: https://github.com/globex/web.git
type TenantsConfig struct {
	Tenants []TenantDecl `yaml:"tenants"`
}

// TenantDecl is one declared tenant and the repos it owns.
type TenantDecl struct {
	Slug  string     `yaml:"slug"`
	Name  string     `yaml:"name"`
	Repos []RepoDecl `yaml:"repos"`
}

// RepoDecl is one declared repository within a tenant. Path is the
// tenant-relative route segment (may contain slashes, e.g. "payments/api");
// Upstream is the real HTTPS Git URL the gateway proxies to.
type RepoDecl struct {
	Path     string `yaml:"path"`
	Upstream string `yaml:"upstream"`
}

// ReconcileResult summarises what Reconcile changed, for operator logging.
// All counts are across the whole document (every tenant).
type ReconcileResult struct {
	TenantsCreated   int
	TenantsUnchanged int
	ReposCreated     int
	ReposUpdated     int
	ReposUnchanged   int
	ReposPruned      int
}

// ReconcileOptions tunes Reconcile behaviour.
type ReconcileOptions struct {
	// Prune deletes repos that exist in the DB for a declared tenant but are
	// absent from that tenant's declared repo list. Off by default so an
	// incomplete document can never silently drop repos; GitOps callers that
	// treat the document as the full source of truth opt in.
	//
	// Pruning is scoped to declared tenants only: a tenant that does not
	// appear in the document is never touched (its repos are left intact).
	Prune bool
}

// LoadTenantsConfig reads tenants.yaml from path. Returns a clear error if the
// file is missing — unlike global.yaml/overlays, the GitOps document is the
// explicit input to a reconcile and a missing file is almost always operator
// error rather than an intentional "no tenants" state.
func LoadTenantsConfig(path string) (*TenantsConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read tenants.yaml: %w", err)
	}
	var cfg TenantsConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: parse tenants.yaml: %w", err)
	}
	return &cfg, nil
}

// Validate checks the declarative document for structural errors before any DB
// mutation: valid slugs, non-empty names, non-empty repo paths, https-only
// upstreams (reusing validateUpstreamURL, the same rule the single-tenant
// loader enforces), and no duplicate slugs or duplicate repo paths within a
// tenant. Validation runs fully before Reconcile touches the DB so a malformed
// document can never partially mutate the registry.
func (c *TenantsConfig) Validate() error {
	seenSlug := make(map[string]bool, len(c.Tenants))
	for _, td := range c.Tenants {
		if err := ValidateSlug(td.Slug); err != nil {
			return fmt.Errorf("config: tenant %q: %w", td.Slug, err)
		}
		if td.Name == "" {
			return fmt.Errorf("config: tenant %q: empty name", td.Slug)
		}
		if seenSlug[td.Slug] {
			return fmt.Errorf("config: duplicate tenant slug %q", td.Slug)
		}
		seenSlug[td.Slug] = true

		seenPath := make(map[string]bool, len(td.Repos))
		for _, rd := range td.Repos {
			if rd.Path == "" {
				return fmt.Errorf("config: tenant %q: repo entry has empty path", td.Slug)
			}
			if err := validateUpstreamURL(rd.Upstream); err != nil {
				return fmt.Errorf("config: tenant %q repo %q: %w", td.Slug, rd.Path, err)
			}
			if seenPath[rd.Path] {
				return fmt.Errorf("config: tenant %q: duplicate repo path %q", td.Slug, rd.Path)
			}
			seenPath[rd.Path] = true
		}
	}
	return nil
}

// Reconcile idempotently drives the Postgres-backed registry toward the
// declared state. It:
//   - validates the whole document first (no partial mutation on bad input),
//   - creates tenants that do not yet exist (matched by slug),
//   - creates repos that do not yet exist (matched by tenant + path),
//   - updates the upstream of repos whose declared upstream differs from the DB,
//   - optionally (opts.Prune) deletes repos present in the DB for a declared
//     tenant but absent from that tenant's declared list.
//
// Re-running with the same declaration is a no-op: every tenant/repo is found
// unchanged and no writes occur.
//
// tenantRepo and repoRepo are the Phase 8 data-access layer. pool is the same
// pool those repos were constructed over and is used only for the one mutation
// the data-access layer does not expose — updating a repo's upstream in place
// (keeping the repo ID stable so Phase 12 RBAC grants that reference it survive
// an upstream change). The caller owns the pool. Errors are wrapped "config: %w".
func Reconcile(
	ctx context.Context,
	pool *pgxpool.Pool,
	tenantRepo *tenancy.TenantRepo,
	repoRepo *tenancy.RepoRepo,
	declared *TenantsConfig,
	opts ReconcileOptions,
) (ReconcileResult, error) {
	var res ReconcileResult
	if declared == nil {
		return res, fmt.Errorf("config: reconcile: nil declaration")
	}
	if pool == nil {
		return res, fmt.Errorf("config: reconcile: nil pool")
	}
	if tenantRepo == nil || repoRepo == nil {
		return res, fmt.Errorf("config: reconcile: nil data-access repo")
	}
	if err := declared.Validate(); err != nil {
		return res, err
	}

	for _, td := range declared.Tenants {
		tenant, found, err := tenantRepo.GetBySlug(ctx, td.Slug)
		if err != nil {
			return res, fmt.Errorf("config: reconcile tenant %q: %w", td.Slug, err)
		}
		if !found {
			tenant, err = tenantRepo.Create(ctx, tenancy.Tenant{Slug: td.Slug, Name: td.Name})
			if err != nil {
				return res, fmt.Errorf("config: reconcile create tenant %q: %w", td.Slug, err)
			}
			res.TenantsCreated++
		} else {
			res.TenantsUnchanged++
		}

		if err := reconcileRepos(ctx, pool, repoRepo, tenant.ID, td, opts, &res); err != nil {
			return res, err
		}
	}

	return res, nil
}

// reconcileRepos reconciles the repo set for a single (already-resolved)
// tenant. It diffs the declared repos against the DB and applies
// create/update/prune. Pruning is gated on opts.Prune.
func reconcileRepos(
	ctx context.Context,
	pool *pgxpool.Pool,
	repoRepo *tenancy.RepoRepo,
	tenantID string,
	td TenantDecl,
	opts ReconcileOptions,
	res *ReconcileResult,
) error {
	declaredByPath := make(map[string]struct{}, len(td.Repos))
	for _, rd := range td.Repos {
		declaredByPath[rd.Path] = struct{}{}
	}

	for _, rd := range td.Repos {
		existing, found, err := repoRepo.GetByPath(ctx, tenantID, rd.Path)
		if err != nil {
			return fmt.Errorf("config: reconcile tenant %q repo %q: %w", td.Slug, rd.Path, err)
		}
		switch {
		case !found:
			if _, err := repoRepo.Create(ctx, tenancy.Repo{TenantID: tenantID, Path: rd.Path, Upstream: rd.Upstream}); err != nil {
				return fmt.Errorf("config: reconcile create repo %q/%q: %w", td.Slug, rd.Path, err)
			}
			res.ReposCreated++
		case existing.Upstream != rd.Upstream:
			if err := updateRepoUpstream(ctx, pool, existing.ID, rd.Upstream); err != nil {
				return fmt.Errorf("config: reconcile update repo %q/%q: %w", td.Slug, rd.Path, err)
			}
			res.ReposUpdated++
		default:
			res.ReposUnchanged++
		}
	}

	if opts.Prune {
		current, err := repoRepo.ListByTenant(ctx, tenantID)
		if err != nil {
			return fmt.Errorf("config: reconcile list repos for tenant %q: %w", td.Slug, err)
		}
		for _, repo := range current {
			if _, declared := declaredByPath[repo.Path]; declared {
				continue
			}
			if err := repoRepo.Delete(ctx, repo.ID); err != nil {
				return fmt.Errorf("config: reconcile prune repo %q/%q: %w", td.Slug, repo.Path, err)
			}
			res.ReposPruned++
		}
	}

	return nil
}

// updateRepoUpstream updates a repo's upstream in place by ID. This is the one
// registry mutation the Phase 8 tenancy data-access layer does not expose;
// Reconcile performs it directly over the caller-owned pool so the repo ID
// stays stable across upstream changes.
func updateRepoUpstream(ctx context.Context, pool *pgxpool.Pool, repoID, upstream string) error {
	const q = `UPDATE repos SET upstream = $2 WHERE id = $1`
	ct, err := pool.Exec(ctx, q, repoID, upstream)
	if err != nil {
		return fmt.Errorf("config: update repo upstream: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return fmt.Errorf("config: update repo upstream: repo %q not found", repoID)
	}
	return nil
}
