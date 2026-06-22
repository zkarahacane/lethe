// store_token.go — TokenRepo data-access over the tokens table.
package tenancy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TokenRepo is the data-access layer over the tokens table.
type TokenRepo struct{ pool *pgxpool.Pool }

// NewTokenRepo wraps pool.
func NewTokenRepo(pool *pgxpool.Pool) *TokenRepo { return &TokenRepo{pool: pool} }

// Create persists a token. t.TokenHash MUST already be HashToken(raw) — this
// layer never sees or stores the raw value. id is generated when empty; Scopes
// defaults to an empty slice. Returns the populated Token.
func (r *TokenRepo) Create(ctx context.Context, t Token) (*Token, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if t.ID == "" {
		t.ID = newID()
	}
	if t.Scopes == nil {
		t.Scopes = []string{}
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO tokens (id, user_id, token_hash, name, scopes, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
		t.ID, t.UserID, t.TokenHash, t.Name, t.Scopes, t.ExpiresAt,
	).Scan(&t.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("tenancy: create token %q: %w", t.Name, err)
	}
	return &t, nil
}

// scanToken reads a full token row from a pgx.Row-like scanner.
func scanToken(row pgx.Row, t *Token) error {
	return row.Scan(&t.ID, &t.UserID, &t.TokenHash, &t.Name, &t.Scopes,
		&t.ExpiresAt, &t.CreatedAt, &t.LastUsedAt)
}

const tokenCols = `id, user_id, token_hash, name, scopes, expires_at, created_at, last_used_at`

// GetByID returns the token with the given id, or (nil, false, nil).
func (r *TokenRepo) GetByID(ctx context.Context, id string) (*Token, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var t Token
	err := scanToken(r.pool.QueryRow(ctx,
		`SELECT `+tokenCols+` FROM tokens WHERE id = $1`, id), &t)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("tenancy: get token %q: %w", id, err)
	}
	return &t, true, nil
}

// FindByHash resolves a token hash to (token, user, tenant) in one join — the
// auth lookup Phase 11 needs: hash an inbound PAT, look it up here, and obtain
// the owning user and tenant in a single round-trip. Returns
// (nil, nil, nil, nil) when no token matches the hash (caller treats as
// "unauthenticated"). Expiry is NOT enforced here — the returned Token carries
// ExpiresAt so the auth layer applies its own clock/policy (Token.Expired).
func (r *TokenRepo) FindByHash(ctx context.Context, hash string) (*Token, *User, *Tenant, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var (
		t Token
		u User
		n Tenant
	)
	err := r.pool.QueryRow(ctx,
		`SELECT
		     t.id, t.user_id, t.token_hash, t.name, t.scopes, t.expires_at, t.created_at, t.last_used_at,
		     u.id, u.tenant_id, u.email, u.role, u.created_at, u.status,
		     n.id, n.slug, n.name, n.created_at, n.status
		 FROM tokens t
		 JOIN users u   ON u.id = t.user_id
		 JOIN tenants n ON n.id = u.tenant_id
		 WHERE t.token_hash = $1`,
		hash,
	).Scan(
		&t.ID, &t.UserID, &t.TokenHash, &t.Name, &t.Scopes, &t.ExpiresAt, &t.CreatedAt, &t.LastUsedAt,
		&u.ID, &u.TenantID, &u.Email, &u.Role, &u.CreatedAt, &u.Status,
		&n.ID, &n.Slug, &n.Name, &n.CreatedAt, &n.Status,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, fmt.Errorf("tenancy: find token by hash: %w", err)
	}
	return &t, &u, &n, nil
}

// ListByUser returns all tokens for a user (hash included — callers MUST NOT
// log it) ordered by creation time.
func (r *TokenRepo) ListByUser(ctx context.Context, userID string) ([]Token, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT `+tokenCols+` FROM tokens WHERE user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list tokens for user %q: %w", userID, err)
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		if err := scanToken(rows, &t); err != nil {
			return nil, fmt.Errorf("tenancy: list tokens for user %q: %w", userID, err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListByTenant returns every token whose owning user belongs to tenantID,
// ordered by creation time. The tokens table has no tenant column, so it joins
// through users and filters u.tenant_id — the same cross-tenant-safe shape
// GrantRepo.ListByTenant gets from its JOIN repos clause. A token owned by a
// user in any other tenant is excluded by the join filter. This single fetch
// backs both the admin org-wide token listing and the per-user token-count
// aggregation on the users list (no N+1). The hash IS included on each row —
// callers MUST NOT log or serialize it (the API DTO omits it by construction).
func (r *TokenRepo) ListByTenant(ctx context.Context, tenantID string) ([]Token, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := r.pool.Query(ctx,
		`SELECT t.id, t.user_id, t.token_hash, t.name, t.scopes, t.expires_at, t.created_at, t.last_used_at
		 FROM tokens t JOIN users u ON u.id = t.user_id
		 WHERE u.tenant_id = $1 ORDER BY t.created_at`,
		tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list tokens for tenant %q: %w", tenantID, err)
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		if err := scanToken(rows, &t); err != nil {
			return nil, fmt.Errorf("tenancy: list tokens for tenant %q: %w", tenantID, err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TouchLastUsed stamps last_used_at = now() for a token id. Best-effort
// bookkeeping the auth path calls after a successful match; a missing id is not
// an error (the UPDATE simply affects zero rows).
func (r *TokenRepo) TouchLastUsed(ctx context.Context, id string, now time.Time) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE tokens SET last_used_at = $2 WHERE id = $1`, id, now); err != nil {
		return fmt.Errorf("tenancy: touch token %q: %w", id, err)
	}
	return nil
}

// Delete revokes a token by id.
func (r *TokenRepo) Delete(ctx context.Context, id string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx, `DELETE FROM tokens WHERE id = $1`, id); err != nil {
		return fmt.Errorf("tenancy: delete token %q: %w", id, err)
	}
	return nil
}
