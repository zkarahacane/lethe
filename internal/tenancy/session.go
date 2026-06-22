// session.go — SessionRepo data-access over the sessions table (Phase 19,
// Plan 01). The console session-cookie auth (Plan 03) is the only consumer.
//
// This layer is deliberately dumb: it stores and retrieves rows. It does NOT
// decide whether a session is valid, expired, or revoked — GetByID returns the
// raw row (including a set revoked_at and both expiry timestamps) and the Plan 03
// session service applies the clock/policy. Keeping validity out of the DAL
// mirrors TokenRepo.FindByHash, which returns the token row and lets the auth
// layer call Token.Expired.
//
// SECURITY: a Session's ID and CSRFToken are secret material. Error wraps in
// this file use only the opaque id-as-context or no value at all — they NEVER
// embed the csrf_token, and they treat the id only as an opaque correlation
// token, never logging it as a credential. (The id IS the credential, so callers
// must not log the wrapped error at a level that leaks it; the DAL keeps the
// surface minimal regardless.)
package tenancy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionRepo is the data-access layer over the sessions table.
type SessionRepo struct{ pool *pgxpool.Pool }

// NewSessionRepo wraps pool. The pool must already be migrated.
func NewSessionRepo(pool *pgxpool.Pool) *SessionRepo { return &SessionRepo{pool: pool} }

// scanSession reads a full session row from a pgx.Row-like scanner. The nullable
// active_tenant_id column is scanned through a *string and collapsed to "" on SQL
// NULL (via derefID), mirroring the nullable-FK handling in UserRepo.
func scanSession(row pgx.Row, s *Session) error {
	var activeTenant *string // NULL active_tenant_id scans into a nil pointer.
	err := row.Scan(&s.ID, &s.UserID, &s.TenantID, &s.CSRFToken,
		&s.CreatedAt, &s.LastSeenAt, &s.IdleExpiresAt, &s.AbsoluteExpiresAt,
		&s.RevokedAt, &s.UserAgent, &s.ClientIP, &activeTenant)
	if err != nil {
		return err
	}
	s.ActiveTenantID = derefID(activeTenant)
	return nil
}

const sessionCols = `id, user_id, tenant_id, csrf_token, created_at, last_seen_at, ` +
	`idle_expires_at, absolute_expires_at, revoked_at, user_agent, client_ip, active_tenant_id`

// Create persists a session and returns the populated row (created_at /
// last_seen_at from the DB defaults). Unlike every other Create in this package,
// it does NOT call newID(): s.ID is the opaque CSPRNG secret minted by the
// session service (Plan 03) and is inserted verbatim. The caller also supplies
// s.CSRFToken, s.IdleExpiresAt, and s.AbsoluteExpiresAt.
func (r *SessionRepo) Create(ctx context.Context, s Session) (*Session, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	// active_tenant_id is a nullable FK: write a typed NULL (a nil *string) when
	// ActiveTenantID is "" so the column stores SQL NULL, never the empty string.
	err := r.pool.QueryRow(ctx,
		`INSERT INTO sessions (id, user_id, tenant_id, csrf_token, idle_expires_at, absolute_expires_at, user_agent, client_ip, active_tenant_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING created_at, last_seen_at`,
		s.ID, s.UserID, s.TenantID, s.CSRFToken, s.IdleExpiresAt, s.AbsoluteExpiresAt, s.UserAgent, s.ClientIP, nullableID(s.ActiveTenantID),
	).Scan(&s.CreatedAt, &s.LastSeenAt)
	if err != nil {
		// Do NOT embed the session id or csrf_token in the error — both are secret.
		return nil, fmt.Errorf("tenancy: create session: %w", err)
	}
	return &s, nil
}

// GetByID returns the session with the given id, or (nil, false, nil) when no
// row matches. The row is returned AS-IS, including a non-nil RevokedAt and both
// expiry timestamps; the session service decides validity. found=false means
// "no such session", never "revoked/expired".
func (r *SessionRepo) GetByID(ctx context.Context, id string) (*Session, bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var s Session
	err := scanSession(r.pool.QueryRow(ctx,
		`SELECT `+sessionCols+` FROM sessions WHERE id = $1`, id), &s)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil
		}
		// Do NOT embed the session id — it is the credential.
		return nil, false, fmt.Errorf("tenancy: get session: %w", err)
	}
	return &s, true, nil
}

// Touch advances the sliding idle window: it sets last_seen_at and
// idle_expires_at for an id. Best-effort bookkeeping the request path calls on
// each authenticated hit; a missing id affects zero rows (no error), mirroring
// TokenRepo.TouchLastUsed. It never touches absolute_expires_at (the hard
// ceiling).
func (r *SessionRepo) Touch(ctx context.Context, id string, lastSeen, idleExpires time.Time) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE sessions SET last_seen_at = $2, idle_expires_at = $3 WHERE id = $1`,
		id, lastSeen, idleExpires); err != nil {
		return fmt.Errorf("tenancy: touch session: %w", err)
	}
	return nil
}

// SetActiveTenant mutates ONLY a session's active_tenant_id column — the
// in-app tenant switch (Phase 21+ calls this on a switch request). tenantID ""
// stores SQL NULL (a typed nil via nullableID); a real tenant id points the
// session at that tenant. A missing session id affects zero rows (no error),
// mirroring Touch. It never touches tenant_id (the legacy scoped tenant) or any
// expiry — switching the active tenant is independent of the session lifecycle
// (expand-contract: the two tenant columns are mutated independently until the
// CONTRACT migration reconciles them). The FK is ON DELETE CASCADE, so a deleted
// tenant removes the session entirely rather than leaving a dangling pointer.
func (r *SessionRepo) SetActiveTenant(ctx context.Context, id, tenantID string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE sessions SET active_tenant_id = $2 WHERE id = $1`, id, nullableID(tenantID)); err != nil {
		// Do NOT embed the session id — it is the credential.
		return fmt.Errorf("tenancy: set session active tenant: %w", err)
	}
	return nil
}

// Revoke sets revoked_at = now() for an id — server-side logout. Idempotent: a
// re-revoke just rewrites revoked_at; a missing id affects zero rows (no error).
func (r *SessionRepo) Revoke(ctx context.Context, id string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := r.pool.Exec(ctx,
		`UPDATE sessions SET revoked_at = now() WHERE id = $1`, id); err != nil {
		return fmt.Errorf("tenancy: revoke session: %w", err)
	}
	return nil
}

// RevokeAllForUser sets revoked_at = now() for every not-yet-revoked session of
// a user — session rotation on password change or privilege change. Already-
// revoked sessions are left untouched (their original revoked_at is preserved).
// Returns the number of sessions revoked by this call.
func (r *SessionRepo) RevokeAllForUser(ctx context.Context, userID string) (int64, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	tag, err := r.pool.Exec(ctx,
		`UPDATE sessions SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, userID)
	if err != nil {
		return 0, fmt.Errorf("tenancy: revoke all sessions for user %q: %w", userID, err)
	}
	return tag.RowsAffected(), nil
}

// DeleteExpired removes every session whose absolute_expires_at is strictly
// before cutoff — the housekeeping sweep (a future ticker calls it). Returns the
// number of rows deleted. Bounded by the sessions_absolute_expires_at_idx index.
func (r *SessionRepo) DeleteExpired(ctx context.Context, cutoff time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM sessions WHERE absolute_expires_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("tenancy: delete expired sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}
