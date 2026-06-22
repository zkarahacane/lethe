// store.go — Postgres-backed data-access layer for the management plane.
//
// Each repository (TenantRepo, UserRepo, TokenRepo, RepoRepo, GrantRepo) wraps
// a shared *pgxpool.Pool and exposes context-aware CRUD over one entity, in the
// style of internal/mapping/postgres.go: every method takes a context.Context,
// scopes it to opTimeout, and wraps errors "tenancy: %w".
//
// The pool is owned by the caller (the migrator has already run against it via
// the mapping store bootstrap, or the caller runs db.Migrate explicitly). These
// repositories never open or close the pool.
//
// Lookups that find nothing return (nil, false, nil) or (zero, false, nil) —
// never pgx.ErrNoRows — so callers branch on the boolean, matching the
// PostgresStore.Get convention.
package tenancy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// opTimeout is the per-call context budget for every data-access method. Mirror
// of internal/mapping.opTimeout: management-plane queries are single-row indexed
// lookups or small inserts that complete in milliseconds; a multi-second stall
// is a real ops problem that should fail fast rather than back up auth/RBAC.
const opTimeout = 5 * time.Second

// withTimeout derives an opTimeout-bounded child of ctx. Callers defer the
// returned cancel.
func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, opTimeout)
}

// nullableID maps an application id string to a *string for binding a NULLABLE
// FK column: "" becomes a typed nil (stored as SQL NULL), any non-empty value is
// bound as-is. This keeps a nullable FK (e.g. users.default_tenant_id,
// sessions.active_tenant_id) valid — it stores NULL for "no value" rather than
// the empty string, which would be a dangling foreign key. Mirrors the NULL
// handling pattern in GetPasswordHash.
func nullableID(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

// derefID maps a *string scanned from a NULLABLE column back to a plain string:
// a SQL NULL (nil pointer) becomes "". The inverse of nullableID, mirroring how
// GetPasswordHash collapses a NULL password_hash to "".
func derefID(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// --- TenantRepo ------------------------------------------------------------

// TenantRepo is the data-access layer over the tenants table.
type TenantRepo struct{ pool *pgxpool.Pool }

// NewTenantRepo wraps pool. The pool must already be migrated.
func NewTenantRepo(pool *pgxpool.Pool) *TenantRepo { return &TenantRepo{pool: pool} }

// Create inserts a tenant. id is generated when t.ID is empty. The populated
// Tenant (with id and created_at from the DB) is returned.
func (r *TenantRepo) Create(ctx context.Context, t Tenant) (*Tenant, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if t.ID == "" {
		t.ID = newID()
	}
	if t.Status == "" {
		t.Status = "active"
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO tenants (id, slug, name, status) VALUES ($1, $2, $3, $4) RETURNING created_at`,
		t.ID, t.Slug, t.Name, t.Status,
	).Scan(&t.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("tenancy: create tenant %q: %w", t.Slug, err)
	}
	return &t, nil
}

// GetByID returns the tenant with the given id, or (nil, false, nil) if none.
func (r *TenantRepo) GetByID(ctx context.Context, id string) (*Tenant, bool, error) {
	return r.getBy(ctx, "id", id)
}

// GetBySlug returns the tenant with the given slug, or (nil, false, nil).
func (r *TenantRepo) GetBySlug(ctx context.Context, slug string) (*Tenant, bool, error) {
	return r.getBy(ctx, "slug", slug)
}

func (r *TenantRepo) getBy(ctx context.Context, col, val string) (*Tenant, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var t Tenant
	// col is a fixed internal literal ("id"/"slug"), never user input — safe.
	err := r.pool.QueryRow(ctx,
		`SELECT id, slug, name, status, created_at FROM tenants WHERE `+col+` = $1`, val,
	).Scan(&t.ID, &t.Slug, &t.Name, &t.Status, &t.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("tenancy: get tenant by %s %q: %w", col, val, err)
	}
	return &t, true, nil
}

// List returns all tenants ordered by creation time.
func (r *TenantRepo) List(ctx context.Context) ([]Tenant, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT id, slug, name, status, created_at FROM tenants ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list tenants: %w", err)
	}
	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		var t Tenant
		if err := rows.Scan(&t.ID, &t.Slug, &t.Name, &t.Status, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: list tenants: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetStatus mutates ONLY a tenant's status column — the org-lifecycle soft flag
// (Phase 16, D-10/D-12). Suspension and re-activation flip this single field
// and never touch any other column, so re-activating a suspended tenant restores
// access with no data loss (MGMT-04 / SC#4). status must be one of
// {"active", "suspended"}; the tenants.status CHECK rejects anything else.
func (r *TenantRepo) SetStatus(ctx context.Context, id, status string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE tenants SET status = $2 WHERE id = $1`, id, status); err != nil {
		return fmt.Errorf("tenancy: set tenant %q status: %w", id, err)
	}
	return nil
}

// Delete removes a tenant by id; cascades to users/repos (and onward) via FK.
func (r *TenantRepo) Delete(ctx context.Context, id string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1`, id); err != nil {
		return fmt.Errorf("tenancy: delete tenant %q: %w", id, err)
	}
	return nil
}

// --- UserRepo --------------------------------------------------------------

// UserRepo is the data-access layer over the users table.
type UserRepo struct{ pool *pgxpool.Pool }

// NewUserRepo wraps pool.
func NewUserRepo(pool *pgxpool.Pool) *UserRepo { return &UserRepo{pool: pool} }

// Create inserts a user (id generated when empty, role defaulted to "member"
// when empty). Returns the populated User.
func (r *UserRepo) Create(ctx context.Context, u User) (*User, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if u.ID == "" {
		u.ID = newID()
	}
	if u.Role == "" {
		u.Role = "member"
	}
	if u.Status == "" {
		u.Status = "active"
	}
	// default_tenant_id is a nullable FK: write a typed NULL (a nil *string) when
	// DefaultTenantID is "" so the column stores SQL NULL, never the empty string
	// (which would be a dangling FK). Mirrors the *string NULL handling in
	// GetPasswordHash.
	err := r.pool.QueryRow(ctx,
		`INSERT INTO users (id, tenant_id, email, role, status, default_tenant_id)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
		u.ID, u.TenantID, u.Email, u.Role, u.Status, nullableID(u.DefaultTenantID),
	).Scan(&u.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("tenancy: create user %q: %w", u.Email, err)
	}
	return &u, nil
}

// GetByID returns the user with the given id, or (nil, false, nil).
func (r *UserRepo) GetByID(ctx context.Context, id string) (*User, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var u User
	var defaultTenant *string // NULL default_tenant_id scans into a nil pointer.
	err := r.pool.QueryRow(ctx,
		`SELECT id, tenant_id, email, role, status, default_tenant_id, created_at FROM users WHERE id = $1`, id,
	).Scan(&u.ID, &u.TenantID, &u.Email, &u.Role, &u.Status, &defaultTenant, &u.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("tenancy: get user %q: %w", id, err)
	}
	u.DefaultTenantID = derefID(defaultTenant)
	return &u, true, nil
}

// GetByEmail returns the user with (tenant_id, email), or (nil, false, nil).
// Email is unique per tenant, so the pair is the natural lookup key.
func (r *UserRepo) GetByEmail(ctx context.Context, tenantID, email string) (*User, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var u User
	var defaultTenant *string // NULL default_tenant_id scans into a nil pointer.
	err := r.pool.QueryRow(ctx,
		`SELECT id, tenant_id, email, role, status, default_tenant_id, created_at FROM users WHERE tenant_id = $1 AND email = $2`,
		tenantID, email,
	).Scan(&u.ID, &u.TenantID, &u.Email, &u.Role, &u.Status, &defaultTenant, &u.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("tenancy: get user by email %q: %w", email, err)
	}
	u.DefaultTenantID = derefID(defaultTenant)
	return &u, true, nil
}

// GetByEmailGlobal returns the SINGLE user with the given email, IGNORING tenant
// (AUTH-16 global-identity lookup). It is the email-only counterpart of GetByEmail
// (which stays tenant-scoped for the PAT/legacy/member-management paths). This is
// safe because the phase-20 migration 0009 collision guard REFUSED to apply when
// any email existed across more than one tenant, so an email now maps to exactly
// one users row — the lookup is unambiguous. A NULL default_tenant_id scans into
// "" (mirrors GetByID/GetByEmail); pgx.ErrNoRows is translated to the
// (nil, false, nil) not-found contract. The wrap echoes only the email, matching
// the existing GetByEmail pattern.
func (r *UserRepo) GetByEmailGlobal(ctx context.Context, email string) (*User, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var u User
	var defaultTenant *string // NULL default_tenant_id scans into a nil pointer.
	err := r.pool.QueryRow(ctx,
		`SELECT id, tenant_id, email, role, status, default_tenant_id, created_at FROM users WHERE email = $1`,
		email,
	).Scan(&u.ID, &u.TenantID, &u.Email, &u.Role, &u.Status, &defaultTenant, &u.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("tenancy: get user by global email %q: %w", email, err)
	}
	u.DefaultTenantID = derefID(defaultTenant)
	return &u, true, nil
}

// ListByTenant returns all users in a tenant ordered by creation time.
func (r *UserRepo) ListByTenant(ctx context.Context, tenantID string) ([]User, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT id, tenant_id, email, role, status, default_tenant_id, created_at FROM users WHERE tenant_id = $1 ORDER BY created_at`,
		tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list users for tenant %q: %w", tenantID, err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var defaultTenant *string // NULL default_tenant_id scans into a nil pointer.
		if err := rows.Scan(&u.ID, &u.TenantID, &u.Email, &u.Role, &u.Status, &defaultTenant, &u.CreatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: list users for tenant %q: %w", tenantID, err)
		}
		u.DefaultTenantID = derefID(defaultTenant)
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetStatus mutates ONLY a user's status column — the invite-flow soft flag
// (Phase 16, D-13/D-14). It powers the invite redeem: an invited user is created
// "pending" and flips to "active" when they accept. status must be one of
// {"active", "pending"}; the users.status CHECK rejects anything else.
func (r *UserRepo) SetStatus(ctx context.Context, id, status string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE users SET status = $2 WHERE id = $1`, id, status); err != nil {
		return fmt.Errorf("tenancy: set user %q status: %w", id, err)
	}
	return nil
}

// SetRole mutates ONLY a user's role column — the admin↔member switch (BL-05).
// role must be one of {"admin", "member"}; the users.role CHECK rejects anything
// else. A missing id affects zero rows (no error), matching SetStatus's shape.
func (r *UserRepo) SetRole(ctx context.Context, id, role string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE users SET role = $2 WHERE id = $1`, id, role); err != nil {
		return fmt.Errorf("tenancy: set user %q role: %w", id, err)
	}
	return nil
}

// SetDefaultTenant mutates ONLY a user's default_tenant_id column — the global
// identity's default-tenant pointer (TEN-02). tenantID "" stores SQL NULL (a
// typed nil via nullableID) so the column is a valid nullable FK, never the empty
// string; passing a real tenant id sets the default. A missing user id affects
// zero rows (no error), matching SetRole/SetStatus's shape. The FK is
// ON DELETE SET NULL, so deleting the pointed-at tenant clears this back to NULL
// without touching the identity.
func (r *UserRepo) SetDefaultTenant(ctx context.Context, id, tenantID string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE users SET default_tenant_id = $2 WHERE id = $1`, id, nullableID(tenantID)); err != nil {
		return fmt.Errorf("tenancy: set user %q default tenant: %w", id, err)
	}
	return nil
}

// SetPasswordHash mutates ONLY a user's password_hash column — the local-
// password provider's write path (Phase 19, Plan 02). hash is an opaque
// argon2id-encoded string and is SECRET material: it is the credential, so it is
// NEVER logged and NEVER embedded in an error (the wrap below carries only the
// user id). A missing id affects zero rows (no error), mirroring SetRole.
func (r *UserRepo) SetPasswordHash(ctx context.Context, id, hash string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE users SET password_hash = $2 WHERE id = $1`, id, hash); err != nil {
		// Never embed hash — it is secret. Only the id appears.
		return fmt.Errorf("tenancy: set user %q password hash: %w", id, err)
	}
	return nil
}

// GetPasswordHash returns the stored password hash for a user id. The boolean
// reports whether the USER ROW EXISTS, not whether a hash is set:
//   - missing user row      -> ("", false, nil)
//   - user with NULL hash   -> ("", true, nil)   (PAT-only / invited / SSO user)
//   - user with a hash      -> (hash, true, nil)
//
// The NULL → "" mapping is done by scanning into a *string, so callers can
// distinguish "no such user" (found=false) from "user has no local password"
// (found=true, hash==""). The returned hash is SECRET and must never be logged.
func (r *UserRepo) GetPasswordHash(ctx context.Context, id string) (string, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var hash *string // NULL password_hash scans into a nil pointer.
	err := r.pool.QueryRow(ctx,
		`SELECT password_hash FROM users WHERE id = $1`, id).Scan(&hash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("tenancy: get user %q password hash: %w", id, err)
	}
	if hash == nil {
		return "", true, nil
	}
	return *hash, true, nil
}

// Delete removes a user by id; cascades to tokens/grants via FK.
func (r *UserRepo) Delete(ctx context.Context, id string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, id); err != nil {
		return fmt.Errorf("tenancy: delete user %q: %w", id, err)
	}
	return nil
}
