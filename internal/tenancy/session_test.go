package tenancy

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- DB-free assertions ----------------------------------------------------

// TestSession_ZeroValue — a freshly-declared Session is "live but unset": its
// RevokedAt pointer is nil (the not-revoked sentinel) and its secret fields are
// empty until the session service populates them.
func TestSession_ZeroValue(t *testing.T) {
	var s Session
	assert.Nil(t, s.RevokedAt, "zero-value session is not revoked (nil RevokedAt)")
	assert.Empty(t, s.ID, "id is supplied by the session service, not defaulted")
	assert.Empty(t, s.CSRFToken)
	assert.True(t, s.CreatedAt.IsZero())
	assert.True(t, s.IdleExpiresAt.IsZero())
	assert.True(t, s.AbsoluteExpiresAt.IsZero())
}

// TestSession_RevokedAtSemantics — RevokedAt is a *time.Time so "never revoked"
// (nil) is distinguishable from "revoked at T" (a set pointer). This is the
// nil-vs-set distinction the Plan 03 session service branches on.
func TestSession_RevokedAtSemantics(t *testing.T) {
	live := Session{}
	assert.Nil(t, live.RevokedAt, "a live session has nil RevokedAt")

	when := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	revoked := Session{RevokedAt: &when}
	require.NotNil(t, revoked.RevokedAt)
	assert.True(t, revoked.RevokedAt.Equal(when), "revoked session carries the revocation time")
}

// --- DB-backed round-trips (skip without testcontainers) -------------------

// TestSessionRepo_CRUD — Create inserts the caller-supplied id verbatim (no
// newID()); GetByID round-trips every column including the dual expiries and a
// nil RevokedAt; a missing id returns found=false (not an error).
func TestSessionRepo_CRUD(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()

	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "sess-org"})
	require.NoError(t, err)
	user, err := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@sess.test"})
	require.NoError(t, err)

	sessions := NewSessionRepo(pool)
	now := time.Now().UTC()
	in := Session{
		ID:                "opaque-csprng-session-id-supplied-by-service",
		UserID:            user.ID,
		TenantID:          tenant.ID,
		CSRFToken:         "opaque-csrf-secret",
		IdleExpiresAt:     now.Add(30 * time.Minute),
		AbsoluteExpiresAt: now.Add(12 * time.Hour),
		UserAgent:         "Mozilla/5.0",
		ClientIP:          "203.0.113.7",
	}

	created, err := sessions.Create(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, in.ID, created.ID, "Create inserts the caller-supplied id verbatim (no newID)")
	assert.False(t, created.CreatedAt.IsZero(), "created_at populated from DB default")
	assert.False(t, created.LastSeenAt.IsZero(), "last_seen_at populated from DB default")
	assert.Nil(t, created.RevokedAt, "a fresh session is not revoked")

	got, found, err := sessions.GetByID(ctx, in.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, user.ID, got.UserID)
	assert.Equal(t, tenant.ID, got.TenantID)
	assert.Equal(t, "opaque-csrf-secret", got.CSRFToken)
	assert.WithinDuration(t, in.IdleExpiresAt, got.IdleExpiresAt, time.Second)
	assert.WithinDuration(t, in.AbsoluteExpiresAt, got.AbsoluteExpiresAt, time.Second)
	assert.Equal(t, "Mozilla/5.0", got.UserAgent)
	assert.Equal(t, "203.0.113.7", got.ClientIP)
	assert.Nil(t, got.RevokedAt)

	_, found, err = sessions.GetByID(ctx, "no-such-session")
	require.NoError(t, err)
	assert.False(t, found, "missing id returns found=false, not error")
}

// TestSessionRepo_Touch — Touch advances last_seen_at and idle_expires_at but
// never absolute_expires_at; a missing id is a no-op (no error).
func TestSessionRepo_Touch(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "sess-org"})
	require.NoError(t, err)
	user, err := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@sess.test"})
	require.NoError(t, err)

	sessions := NewSessionRepo(pool)
	now := time.Now().UTC()
	absolute := now.Add(12 * time.Hour)
	created, err := sessions.Create(ctx, Session{
		ID: "s1", UserID: user.ID, TenantID: tenant.ID, CSRFToken: "c",
		IdleExpiresAt: now.Add(30 * time.Minute), AbsoluteExpiresAt: absolute,
	})
	require.NoError(t, err)

	newSeen := now.Add(10 * time.Minute)
	newIdle := now.Add(40 * time.Minute)
	require.NoError(t, sessions.Touch(ctx, "s1", newSeen, newIdle))

	got, found, err := sessions.GetByID(ctx, "s1")
	require.NoError(t, err)
	require.True(t, found)
	assert.WithinDuration(t, newSeen, got.LastSeenAt, time.Second, "last_seen_at advanced")
	assert.WithinDuration(t, newIdle, got.IdleExpiresAt, time.Second, "idle window slid forward")
	assert.WithinDuration(t, absolute, got.AbsoluteExpiresAt, time.Second, "absolute ceiling unchanged by Touch")
	_ = created

	// A missing id is a no-op, not an error.
	require.NoError(t, sessions.Touch(ctx, "no-such-session", newSeen, newIdle))
}

// TestSessionRepo_Revoke — Revoke stamps revoked_at; GetByID returns the row
// as-is (revoked_at set, not found=false); a missing id is a no-op.
func TestSessionRepo_Revoke(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "sess-org"})
	require.NoError(t, err)
	user, err := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@sess.test"})
	require.NoError(t, err)

	sessions := NewSessionRepo(pool)
	now := time.Now().UTC()
	_, err = sessions.Create(ctx, Session{
		ID: "s1", UserID: user.ID, TenantID: tenant.ID, CSRFToken: "c",
		IdleExpiresAt: now.Add(30 * time.Minute), AbsoluteExpiresAt: now.Add(12 * time.Hour),
	})
	require.NoError(t, err)

	require.NoError(t, sessions.Revoke(ctx, "s1"))

	got, found, err := sessions.GetByID(ctx, "s1")
	require.NoError(t, err)
	require.True(t, found, "a revoked session still exists — the DAL returns the raw row")
	require.NotNil(t, got.RevokedAt, "revoked_at is stamped after Revoke")

	// Idempotent re-revoke + missing-id no-op.
	require.NoError(t, sessions.Revoke(ctx, "s1"))
	require.NoError(t, sessions.Revoke(ctx, "no-such-session"))
}

// TestSessionRepo_RevokeAllForUser — revokes only the user's not-yet-revoked
// sessions, returns the count, and never touches another user's sessions or an
// already-revoked session's original timestamp.
func TestSessionRepo_RevokeAllForUser(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "sess-org"})
	require.NoError(t, err)
	users := NewUserRepo(pool)
	target, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "target@sess.test"})
	require.NoError(t, err)
	bystander, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "by@sess.test"})
	require.NoError(t, err)

	sessions := NewSessionRepo(pool)
	now := time.Now().UTC()
	mk := func(id, uid string) {
		_, e := sessions.Create(ctx, Session{
			ID: id, UserID: uid, TenantID: tenant.ID, CSRFToken: "c",
			IdleExpiresAt: now.Add(30 * time.Minute), AbsoluteExpiresAt: now.Add(12 * time.Hour),
		})
		require.NoError(t, e)
	}
	mk("t1", target.ID)
	mk("t2", target.ID)
	mk("b1", bystander.ID)

	// Pre-revoke t2 so RevokeAllForUser must skip it (count only the live ones).
	require.NoError(t, sessions.Revoke(ctx, "t2"))
	t2Before, _, err := sessions.GetByID(ctx, "t2")
	require.NoError(t, err)
	require.NotNil(t, t2Before.RevokedAt)

	n, err := sessions.RevokeAllForUser(ctx, target.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "only the one live session (t1) is revoked")

	t1, _, err := sessions.GetByID(ctx, "t1")
	require.NoError(t, err)
	assert.NotNil(t, t1.RevokedAt, "t1 now revoked")

	t2After, _, err := sessions.GetByID(ctx, "t2")
	require.NoError(t, err)
	require.NotNil(t, t2After.RevokedAt)
	assert.True(t, t2Before.RevokedAt.Equal(*t2After.RevokedAt), "an already-revoked session keeps its original revoked_at")

	b1, _, err := sessions.GetByID(ctx, "b1")
	require.NoError(t, err)
	assert.Nil(t, b1.RevokedAt, "another user's session is never revoked")
}

// TestSessionRepo_DeleteExpired — deletes only sessions whose absolute expiry is
// before the cutoff and returns the count.
func TestSessionRepo_DeleteExpired(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "sess-org"})
	require.NoError(t, err)
	user, err := NewUserRepo(pool).Create(ctx, User{TenantID: tenant.ID, Email: "u@sess.test"})
	require.NoError(t, err)

	sessions := NewSessionRepo(pool)
	now := time.Now().UTC()
	mk := func(id string, absolute time.Time) {
		_, e := sessions.Create(ctx, Session{
			ID: id, UserID: user.ID, TenantID: tenant.ID, CSRFToken: "c",
			IdleExpiresAt: now, AbsoluteExpiresAt: absolute,
		})
		require.NoError(t, e)
	}
	mk("expired", now.Add(-time.Hour))
	mk("live", now.Add(time.Hour))

	n, err := sessions.DeleteExpired(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "only the past-absolute-expiry session is swept")

	_, found, err := sessions.GetByID(ctx, "expired")
	require.NoError(t, err)
	assert.False(t, found, "expired session deleted")
	_, found, err = sessions.GetByID(ctx, "live")
	require.NoError(t, err)
	assert.True(t, found, "live session retained")
}

// TestSessionRepo_FKCascade — deleting the owning user purges the session
// (T-19-01-TI: an orphaned/cross-tenant session is structurally impossible).
func TestSessionRepo_FKCascade(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "sess-org"})
	require.NoError(t, err)
	users := NewUserRepo(pool)
	user, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "u@sess.test"})
	require.NoError(t, err)

	sessions := NewSessionRepo(pool)
	now := time.Now().UTC()
	_, err = sessions.Create(ctx, Session{
		ID: "s1", UserID: user.ID, TenantID: tenant.ID, CSRFToken: "c",
		IdleExpiresAt: now.Add(30 * time.Minute), AbsoluteExpiresAt: now.Add(12 * time.Hour),
	})
	require.NoError(t, err)

	require.NoError(t, users.Delete(ctx, user.ID))

	_, found, err := sessions.GetByID(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, found, "deleting the user cascades to purge its sessions")
}

// TestUserRepo_PasswordHash — SetPasswordHash/GetPasswordHash round-trip, and
// GetPasswordHash distinguishes NULL hash ("", true) from a missing user
// ("", false).
func TestUserRepo_PasswordHash(t *testing.T) {
	pool := newMigratedPool(t)
	ctx := context.Background()
	tenant, err := NewTenantRepo(pool).Create(ctx, Tenant{Slug: "sess-org"})
	require.NoError(t, err)
	users := NewUserRepo(pool)
	user, err := users.Create(ctx, User{TenantID: tenant.ID, Email: "u@sess.test"})
	require.NoError(t, err)

	// Freshly-created user has a NULL hash: exists (found=true) but no password.
	hash, found, err := users.GetPasswordHash(ctx, user.ID)
	require.NoError(t, err)
	assert.True(t, found, "user row exists")
	assert.Equal(t, "", hash, "NULL password_hash maps to empty string")

	// Set then read back the opaque hash.
	const stored = "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA"
	require.NoError(t, users.SetPasswordHash(ctx, user.ID, stored))
	hash, found, err = users.GetPasswordHash(ctx, user.ID)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, stored, hash)

	// A missing user row: found=false, distinguishable from NULL hash.
	hash, found, err = users.GetPasswordHash(ctx, "no-such-user")
	require.NoError(t, err)
	assert.False(t, found, "missing user returns found=false")
	assert.Equal(t, "", hash)
}
