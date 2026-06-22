// store_repo_grant.go — RepoRepo and GrantRepo data-access.
package tenancy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// --- RepoRepo --------------------------------------------------------------

// RepoRepo is the data-access layer over the repos table. Phase 10 migrates
// repos from repos.yaml into this table; the domain type mirrors
// config.RepoEntry.
type RepoRepo struct{ pool *pgxpool.Pool }

// NewRepoRepo wraps pool.
func NewRepoRepo(pool *pgxpool.Pool) *RepoRepo { return &RepoRepo{pool: pool} }

// Create inserts a repo (id generated when empty). Returns the populated Repo.
// UpstreamAuthType defaults to "public" when empty so existing callers (which
// do not set it) keep working; UpstreamCredential is nil unless a token is set.
func (r *RepoRepo) Create(ctx context.Context, rp Repo) (*Repo, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if rp.ID == "" {
		rp.ID = newID()
	}
	if rp.UpstreamAuthType == "" {
		rp.UpstreamAuthType = string(UpstreamAuthPublic)
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO repos (id, tenant_id, path, upstream, upstream_auth_type, upstream_credential)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
		rp.ID, rp.TenantID, rp.Path, rp.Upstream, rp.UpstreamAuthType, rp.UpstreamCredential,
	).Scan(&rp.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("tenancy: create repo %q: %w", rp.Path, err)
	}
	return &rp, nil
}

// GetByID returns the repo with the given id, or (nil, false, nil).
func (r *RepoRepo) GetByID(ctx context.Context, id string) (*Repo, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var rp Repo
	err := r.pool.QueryRow(ctx,
		`SELECT id, tenant_id, path, upstream, upstream_auth_type, upstream_credential, created_at FROM repos WHERE id = $1`, id,
	).Scan(&rp.ID, &rp.TenantID, &rp.Path, &rp.Upstream, &rp.UpstreamAuthType, &rp.UpstreamCredential, &rp.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("tenancy: get repo %q: %w", id, err)
	}
	return &rp, true, nil
}

// GetByPath returns the repo with (tenant_id, path) — the routing lookup Phase
// 10 needs to resolve /<tenant>/<repo>. Returns (nil, false, nil) when none.
func (r *RepoRepo) GetByPath(ctx context.Context, tenantID, path string) (*Repo, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var rp Repo
	err := r.pool.QueryRow(ctx,
		`SELECT id, tenant_id, path, upstream, upstream_auth_type, upstream_credential, created_at FROM repos WHERE tenant_id = $1 AND path = $2`,
		tenantID, path,
	).Scan(&rp.ID, &rp.TenantID, &rp.Path, &rp.Upstream, &rp.UpstreamAuthType, &rp.UpstreamCredential, &rp.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("tenancy: get repo by path %q: %w", path, err)
	}
	return &rp, true, nil
}

// ListByTenant returns all repos in a tenant ordered by path.
func (r *RepoRepo) ListByTenant(ctx context.Context, tenantID string) ([]Repo, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT id, tenant_id, path, upstream, upstream_auth_type, upstream_credential, created_at FROM repos WHERE tenant_id = $1 ORDER BY path`,
		tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list repos for tenant %q: %w", tenantID, err)
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		var rp Repo
		if err := rows.Scan(&rp.ID, &rp.TenantID, &rp.Path, &rp.Upstream, &rp.UpstreamAuthType, &rp.UpstreamCredential, &rp.CreatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: list repos for tenant %q: %w", tenantID, err)
		}
		out = append(out, rp)
	}
	return out, rows.Err()
}

// Update mutates a repo's editable fields — upstream URL, upstream auth type,
// and the (already-encrypted) upstream credential — by id. The path and tenant
// are IMMUTABLE on update (the path is the routing key; Phase 15 D-14 makes it
// read-only on edit), so they are neither updated nor required here. The caller
// supplies the new column values in rp (rp.ID selects the row); a nil
// rp.UpstreamCredential clears the stored credential (e.g. switching a repo back
// to public). Returns the refreshed Repo.
//
// UpstreamAuthType defaults to "public" when empty, mirroring Create, so an
// update that omits it does not violate the CHECK constraint.
func (r *RepoRepo) Update(ctx context.Context, rp Repo) (*Repo, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if rp.UpstreamAuthType == "" {
		rp.UpstreamAuthType = string(UpstreamAuthPublic)
	}
	var out Repo
	err := r.pool.QueryRow(ctx,
		`UPDATE repos SET upstream = $2, upstream_auth_type = $3, upstream_credential = $4
		 WHERE id = $1
		 RETURNING id, tenant_id, path, upstream, upstream_auth_type, upstream_credential, created_at`,
		rp.ID, rp.Upstream, rp.UpstreamAuthType, rp.UpstreamCredential,
	).Scan(&out.ID, &out.TenantID, &out.Path, &out.Upstream, &out.UpstreamAuthType, &out.UpstreamCredential, &out.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("tenancy: update repo %q: not found", rp.ID)
		}
		return nil, fmt.Errorf("tenancy: update repo %q: %w", rp.ID, err)
	}
	return &out, nil
}

// Delete removes a repo by id; cascades to grants via FK.
func (r *RepoRepo) Delete(ctx context.Context, id string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx, `DELETE FROM repos WHERE id = $1`, id); err != nil {
		return fmt.Errorf("tenancy: delete repo %q: %w", id, err)
	}
	return nil
}

// --- GrantRepo -------------------------------------------------------------

// GrantRepo is the data-access layer over the grants table.
type GrantRepo struct{ pool *pgxpool.Pool }

// NewGrantRepo wraps pool.
func NewGrantRepo(pool *pgxpool.Pool) *GrantRepo { return &GrantRepo{pool: pool} }

// Create inserts a grant binding a user to a repo with a permission. The
// permission is validated application-side before the DB CHECK fires. id is
// generated when empty. Returns the populated Grant.
//
// Before inserting, it enforces the intra-tenant invariant at the storage layer
// (defense-in-depth): the user and the repo must belong to the same tenant. A
// grants table has no tenant column, so a caller that skips the API/CLI scoping
// could otherwise bind a user in tenant A to a repo in tenant B. A single query
// resolves both tenant_ids; a mismatch — or a missing user/repo — is rejected
// without an INSERT. This guards BOTH callers (REST API and lethe-admin CLI).
func (r *GrantRepo) Create(ctx context.Context, g Grant) (*Grant, error) {
	if !g.Permission.Valid() {
		return nil, fmt.Errorf("tenancy: create grant: invalid permission %q", g.Permission)
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	// Resolve both tenant_ids in one round trip. The scalar subqueries yield
	// NULL when the user or repo does not exist, which we treat as a rejection
	// (never a silent insert).
	var userTenant, repoTenant *string
	if err := r.pool.QueryRow(ctx,
		`SELECT (SELECT tenant_id FROM users WHERE id = $1),
		        (SELECT tenant_id FROM repos WHERE id = $2)`,
		g.UserID, g.RepoID,
	).Scan(&userTenant, &repoTenant); err != nil {
		return nil, fmt.Errorf("tenancy: create grant: resolve tenants: %w", err)
	}
	if userTenant == nil || repoTenant == nil || *userTenant != *repoTenant {
		return nil, fmt.Errorf("tenancy: cross-tenant grant rejected (user %q and repo %q belong to different tenants)", g.UserID, g.RepoID)
	}

	if g.ID == "" {
		g.ID = newID()
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO grants (id, user_id, repo_id, permission) VALUES ($1, $2, $3, $4) RETURNING created_at`,
		g.ID, g.UserID, g.RepoID, string(g.Permission),
	).Scan(&g.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("tenancy: create grant: %w", err)
	}
	return &g, nil
}

// Check is the RBAC lookup Phase 12 needs: does (user, repo) have a grant, and
// at what permission? Returns (permission, true, nil) when a grant exists,
// ("", false, nil) when none (fail-closed: caller denies on !found). A read
// grant blocks push; a write grant allows both — that policy lives in the
// caller, not here.
func (r *GrantRepo) Check(ctx context.Context, userID, repoID string) (Permission, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var perm string
	err := r.pool.QueryRow(ctx,
		`SELECT permission FROM grants WHERE user_id = $1 AND repo_id = $2`, userID, repoID,
	).Scan(&perm)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("tenancy: check grant (user %q, repo %q): %w", userID, repoID, err)
	}
	return Permission(perm), true, nil
}

// ListByUser returns all grants held by a user ordered by creation time.
func (r *GrantRepo) ListByUser(ctx context.Context, userID string) ([]Grant, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT id, user_id, repo_id, permission, created_at FROM grants WHERE user_id = $1 ORDER BY created_at`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list grants for user %q: %w", userID, err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var perm string
		if err := rows.Scan(&g.ID, &g.UserID, &g.RepoID, &perm, &g.CreatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: list grants for user %q: %w", userID, err)
		}
		g.Permission = Permission(perm)
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListByTenant returns every grant whose repo belongs to tenantID, ordered by
// creation time. The grants table has no tenant column, so it joins through
// repos and filters rp.tenant_id — this is the single tenant-wide fetch the
// user×repo grants matrix is assembled from (D-08). A grant on a repo in any
// other tenant is excluded by the join filter (cross-tenant-safe, T-15-04).
func (r *GrantRepo) ListByTenant(ctx context.Context, tenantID string) ([]Grant, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT g.id, g.user_id, g.repo_id, g.permission, g.created_at
		 FROM grants g JOIN repos rp ON rp.id = g.repo_id
		 WHERE rp.tenant_id = $1 ORDER BY g.created_at`,
		tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list grants for tenant %q: %w", tenantID, err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var perm string
		if err := rows.Scan(&g.ID, &g.UserID, &g.RepoID, &perm, &g.CreatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: list grants for tenant %q: %w", tenantID, err)
		}
		g.Permission = Permission(perm)
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListByRepo returns every grant on repoID ordered by creation time — the
// repo-detail grants tab (D-08).
func (r *GrantRepo) ListByRepo(ctx context.Context, repoID string) ([]Grant, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT id, user_id, repo_id, permission, created_at FROM grants WHERE repo_id = $1 ORDER BY created_at`,
		repoID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list grants for repo %q: %w", repoID, err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var perm string
		if err := rows.Scan(&g.ID, &g.UserID, &g.RepoID, &perm, &g.CreatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: list grants for repo %q: %w", repoID, err)
		}
		g.Permission = Permission(perm)
		out = append(out, g)
	}
	return out, rows.Err()
}

// Delete removes a grant by id (revokes the user's access to that repo).
func (r *GrantRepo) Delete(ctx context.Context, id string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx, `DELETE FROM grants WHERE id = $1`, id); err != nil {
		return fmt.Errorf("tenancy: delete grant %q: %w", id, err)
	}
	return nil
}
