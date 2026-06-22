// membership.go — MembershipRepo data-access over the user_tenants table
// (migration 0009, Phase 20). user_tenants is the home of the GLOBAL identity's
// multi-tenant membership: each row is a (user, tenant) pair carrying a
// PER-MEMBERSHIP role (TEN-03), so one global identity can be an admin in one
// tenant and a member in another. The composite PRIMARY KEY (user_id, tenant_id)
// means there is at most one membership per pair and NO surrogate id — unlike
// every other Create in this package, Add mints nothing via newID().
//
// This is schema-adjacent DAL ONLY (Phase 20). The active-tenant Principal,
// /me memberships, the switch endpoint, and member-management HTTP all live in
// Phases 21-23 and CONSUME this repo; nothing here touches HTTP/middleware.
//
// SECURITY: the list methods scope strictly by the bound user_id / tenant_id
// parameter (parameterized, never string-built), so ListTenantsForUser returns
// only the bound user's memberships and ListUsersForTenant only the bound
// tenant's members — no cross-tenant over-return (T-20-05-XT). Both FKs are
// ON DELETE CASCADE, so deleting a user or a tenant structurally purges its
// memberships (T-20-06-CASCADE).
package tenancy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MembershipRepo is the data-access layer over the user_tenants membership table.
type MembershipRepo struct{ pool *pgxpool.Pool }

// NewMembershipRepo wraps pool. The pool must already be migrated.
func NewMembershipRepo(pool *pgxpool.Pool) *MembershipRepo { return &MembershipRepo{pool: pool} }

// Add inserts (or, on a re-add, updates) the membership for a (user, tenant)
// pair, returning the populated Membership (created_at from the DB). The role
// defaults to "member" when m.Role is "". Because user_tenants has a composite
// PK, Add is an UPSERT: ON CONFLICT (user_id, tenant_id) DO UPDATE SET role,
// so re-adding an existing membership updates its role rather than erroring —
// the DAL primitive must not fail on a re-add (member-management semantics
// themselves land in Phase 22). created_at is preserved on conflict (only role
// changes), and RETURNING surfaces whichever created_at is now stored. role must
// be one of {"admin", "member"}; the user_tenants.role CHECK rejects anything
// else.
func (r *MembershipRepo) Add(ctx context.Context, m Membership) (*Membership, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if m.Role == "" {
		m.Role = "member"
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO user_tenants (user_id, tenant_id, role)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (user_id, tenant_id) DO UPDATE SET role = EXCLUDED.role
		 RETURNING role, created_at`,
		m.UserID, m.TenantID, m.Role,
	).Scan(&m.Role, &m.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("tenancy: add membership (user %q, tenant %q): %w", m.UserID, m.TenantID, err)
	}
	return &m, nil
}

// GetRole returns the PER-MEMBERSHIP role for a (user, tenant) pair (TEN-03).
// The boolean reports whether the membership EXISTS:
//   - no membership -> ("", false, nil)
//   - a membership  -> (role, true, nil)
//
// pgx.ErrNoRows is translated to the (zero, false, nil) not-found contract used
// throughout this package — the raw error never escapes.
func (r *MembershipRepo) GetRole(ctx context.Context, userID, tenantID string) (string, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var role string
	err := r.pool.QueryRow(ctx,
		`SELECT role FROM user_tenants WHERE user_id = $1 AND tenant_id = $2`,
		userID, tenantID,
	).Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("tenancy: get membership role (user %q, tenant %q): %w", userID, tenantID, err)
	}
	return role, true, nil
}

// ListTenantsForUser returns the tenants a user belongs to, each enriched with
// the user's PER-MEMBERSHIP role — the join user_tenants ⋈ tenants on tenant_id
// (TEN-01). It is scoped strictly to the bound user_id, so it never leaks another
// user's memberships (T-20-05-XT). Ordered by tenant slug for a stable list (the
// shape the /me memberships response and the in-app switcher consume). An empty
// slice (not an error) when the user has no memberships.
func (r *MembershipRepo) ListTenantsForUser(ctx context.Context, userID string) ([]TenantMembership, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT t.id, t.slug, t.name, ut.role
		   FROM user_tenants ut
		   JOIN tenants t ON t.id = ut.tenant_id
		  WHERE ut.user_id = $1
		  ORDER BY t.slug`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list tenants for user %q: %w", userID, err)
	}
	defer rows.Close()
	var out []TenantMembership
	for rows.Next() {
		var tm TenantMembership
		if err := rows.Scan(&tm.TenantID, &tm.Slug, &tm.Name, &tm.Role); err != nil {
			return nil, fmt.Errorf("tenancy: list tenants for user %q: %w", userID, err)
		}
		out = append(out, tm)
	}
	return out, rows.Err()
}

// ListUsersForTenant returns the users that belong to a tenant via membership —
// the join user_tenants ⋈ users on user_id, scoped strictly to the bound
// tenant_id (the member-management list path; T-20-05-XT keeps it from
// over-returning). It is bounded by the user_tenants_tenant_id_idx index.
//
// RETURN-SHAPE CONTRACT: each returned User has its Role OVERWRITTEN with the
// PER-MEMBERSHIP role from user_tenants.role — NOT the legacy users.role column.
// The membership role is the source of truth for a user's role within a tenant
// going forward (TEN-03), so callers reading .Role on these rows get the role in
// THIS tenant. All other User fields (including DefaultTenantID, NULL → "") are
// the user's global identity. Ordered by users.created_at, matching
// UserRepo.ListByTenant. An empty slice (not an error) when the tenant has no
// members.
func (r *MembershipRepo) ListUsersForTenant(ctx context.Context, tenantID string) ([]User, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT u.id, u.tenant_id, u.email, ut.role, u.status, u.default_tenant_id, u.created_at
		   FROM user_tenants ut
		   JOIN users u ON u.id = ut.user_id
		  WHERE ut.tenant_id = $1
		  ORDER BY u.created_at`,
		tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list users for tenant %q via membership: %w", tenantID, err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var defaultTenant *string // NULL default_tenant_id scans into a nil pointer.
		// u.Role is the MEMBERSHIP role (ut.role), per the return-shape contract.
		if err := rows.Scan(&u.ID, &u.TenantID, &u.Email, &u.Role, &u.Status, &defaultTenant, &u.CreatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: list users for tenant %q via membership: %w", tenantID, err)
		}
		u.DefaultTenantID = derefID(defaultTenant)
		out = append(out, u)
	}
	return out, rows.Err()
}

// Remove deletes exactly ONE membership — the (user, tenant) row — leaving the
// global user identity and the user's OTHER-tenant memberships untouched (the
// TEN-07 removal primitive). A missing pair affects zero rows and returns no
// error, matching SetStatus/SetRole's shape, so a double-remove is idempotent.
// It does NOT delete the user row (that is UserRepo.Delete, which cascades all of
// a user's memberships).
func (r *MembershipRepo) Remove(ctx context.Context, userID, tenantID string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`DELETE FROM user_tenants WHERE user_id = $1 AND tenant_id = $2`,
		userID, tenantID); err != nil {
		return fmt.Errorf("tenancy: remove membership (user %q, tenant %q): %w", userID, tenantID, err)
	}
	return nil
}
