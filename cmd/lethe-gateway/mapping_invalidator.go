// mapping_invalidator.go assembles the concrete api.MappingInvalidator (Phase 26
// Plan 02, Task 2) over the gateway's on-disk bare-repo *cache.Cache and the repo
// registry. It is the wire that makes a REST freeze (POST /repos/{id}/mapping/
// freeze) LIVE for the next clone: after inspect.Freeze writes original→fake rows
// into the per-tenant store, the freeze handler calls InvalidateRepo here, which
// clears that repo's per-(tenant,repo) cache subtree so the next clone rebuilds
// the anonymized mirror from the new table (FRONT 1 of
// RUNTIME-INSPECT-DIAGNOSIS.md, end-to-end on the management API — API-01).
//
// Why this lives in cmd (not internal/api): the api package must stay free of the
// cache wiring (it defines only the MappingInvalidator consumer interface). This
// adapter, in cmd, already imports cache + tenancy, so it supplies the concrete
// implementation and injects it into api.Deps.MappingInvalidator.
//
// SCOPE / SECURITY: InvalidateRepo is called ONLY from the admin-gated,
// active-tenant, tenant-scoped freeze handler, AFTER a successful store write. It
// resolves the repo's upstream the SAME way the suggest/freeze path does (the
// repoRepo lookup that yields repo.Upstream) and invalidates strictly the
// (tenantID, repoID, upstream) per-repo cache key — never another tenant's or
// repo's subtree (T-26.2-03). The store stays server-side; this only wipes a
// derived on-disk anonymized mirror so it is rebuilt from the live table.
package main

import (
	"context"
	"fmt"

	"github.com/zkarahacane/lethe/internal/cache"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// mappingInvalidatorAdapter satisfies api.MappingInvalidator over the bare-repo
// cache + the repo registry. It holds no mutable state and is safe for concurrent
// use (the cache's per-repo locking serializes the invalidate against an in-flight
// clone, and the repoRepo is pool-backed).
type mappingInvalidatorAdapter struct {
	cache    *cache.Cache
	repoRepo *tenancy.RepoRepo
}

// newMappingInvalidatorAdapter wires the adapter. Both backends are required; a
// nil either side is a programmer error at the call site (main.go only builds
// this when both the cache and the repo registry exist).
func newMappingInvalidatorAdapter(c *cache.Cache, repoRepo *tenancy.RepoRepo) *mappingInvalidatorAdapter {
	return &mappingInvalidatorAdapter{cache: c, repoRepo: repoRepo}
}

// InvalidateRepo clears the per-(tenant,repo) cache so the next clone rebuilds
// from the freshly-frozen table. It resolves the repo's upstream from the
// registry (the same upstream the clone/suggest path keys on) and forwards to
// cache.InvalidateForRepo, which removes the per-repo subtree + clears its TTL
// entry under the per-repo lock.
//
// Tenant guard (defense-in-depth): the handler already loaded the repo
// tenant-scoped (404 cross-tenant) before calling here, but this re-asserts the
// repo belongs to tenantID so a future caller cannot invalidate across tenants.
// A repo that is not found (or belongs to a different tenant) returns a wrapped
// error that the handler logs + swallows (the freeze write is authoritative).
func (a *mappingInvalidatorAdapter) InvalidateRepo(ctx context.Context, tenantID, repoID string) error {
	repo, ok, err := a.repoRepo.GetByID(ctx, repoID)
	if err != nil {
		return fmt.Errorf("mapping invalidator: resolve repo: %w", err)
	}
	if !ok {
		return fmt.Errorf("mapping invalidator: repo %q not found", repoID)
	}
	if repo.TenantID != tenantID {
		// Never invalidate across tenants — fail closed (T-26.2-03).
		return fmt.Errorf("mapping invalidator: repo %q not in tenant %q", repoID, tenantID)
	}
	return a.cache.InvalidateForRepo(tenantID, repoID, repo.Upstream)
}
