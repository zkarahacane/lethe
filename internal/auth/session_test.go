package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// fakeSessionStore is an in-memory SessionStore mirroring *tenancy.SessionRepo
// semantics: Create stores the caller-supplied id verbatim, GetByID returns the
// RAW row (including a set RevokedAt and both expiries — validity is the
// service's job), Touch slides last_seen/idle only, Revoke/RevokeAllForUser
// stamp revoked_at idempotently. No Postgres — mirrors the cmd/lethe-admin fake
// pattern.
type fakeSessionStore struct {
	mu        sync.Mutex
	rows      map[string]tenancy.Session
	now       func() time.Time
	createErr error
	touchErr  error
	// touches counts Touch() calls so a test can prove Peek does NOT slide the idle
	// window while Validate does (WR-06).
	touches int
}

func newFakeSessionStore(now func() time.Time) *fakeSessionStore {
	return &fakeSessionStore{rows: map[string]tenancy.Session{}, now: now}
}

func (f *fakeSessionStore) Create(_ context.Context, s tenancy.Session) (*tenancy.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return nil, f.createErr
	}
	now := f.now()
	s.CreatedAt = now
	s.LastSeenAt = now
	cp := s
	f.rows[s.ID] = cp
	return &cp, nil
}

func (f *fakeSessionStore) GetByID(_ context.Context, id string) (*tenancy.Session, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.rows[id]
	if !ok {
		return nil, false, nil
	}
	cp := s
	return &cp, true, nil
}

func (f *fakeSessionStore) Touch(_ context.Context, id string, lastSeen, idleExpires time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches++
	if f.touchErr != nil {
		return f.touchErr
	}
	s, ok := f.rows[id]
	if !ok {
		return nil // zero rows affected, like the SQL UPDATE
	}
	s.LastSeenAt = lastSeen
	s.IdleExpiresAt = idleExpires
	f.rows[id] = s
	return nil
}

func (f *fakeSessionStore) Revoke(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.rows[id]
	if !ok {
		return nil
	}
	now := f.now()
	s.RevokedAt = &now
	f.rows[id] = s
	return nil
}

func (f *fakeSessionStore) RevokeAllForUser(_ context.Context, userID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	now := f.now()
	for id, s := range f.rows {
		if s.UserID == userID && s.RevokedAt == nil {
			s.RevokedAt = &now
			f.rows[id] = s
			n++
		}
	}
	return n, nil
}

// SetActiveTenant mutates a session row's active_tenant_id in place, mirroring
// the real SessionRepo.SetActiveTenant single-column UPDATE. A missing id is a
// no-op (no error), matching the store's UPDATE-affecting-zero-rows shape.
func (f *fakeSessionStore) SetActiveTenant(_ context.Context, id, tenantID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.rows[id]; ok {
		s.ActiveTenantID = tenantID
		f.rows[id] = s
	}
	return nil
}

// at returns a fixed-clock function for deterministic expiry tests.
func at(t time.Time) func() time.Time { return func() time.Time { return t } }

func newTestService(store SessionStore, now func() time.Time) *SessionService {
	return NewSessionService(store, WithSessionClock(now))
}

// fakeActiveTenantResolver is an in-memory ActiveTenantResolver: it maps a user
// id to a default tenant id and an ordered membership list, mirroring what
// *tenancy.UserRepo (GetByID -> DefaultTenantID) + *tenancy.MembershipRepo
// (ListTenantsForUser) provide. err lets a test exercise the backend-failure path.
type fakeActiveTenantResolver struct {
	defaults    map[string]string                     // userID -> default_tenant_id ("" == none)
	memberships map[string][]tenancy.TenantMembership // userID -> ordered memberships
	err         error
}

func newFakeActiveTenantResolver() *fakeActiveTenantResolver {
	return &fakeActiveTenantResolver{
		defaults:    map[string]string{},
		memberships: map[string][]tenancy.TenantMembership{},
	}
}

func (f *fakeActiveTenantResolver) DefaultTenant(_ context.Context, userID string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.defaults[userID], nil
}

func (f *fakeActiveTenantResolver) ListTenantsForUser(_ context.Context, userID string) ([]tenancy.TenantMembership, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.memberships[userID], nil
}

// newServiceWithResolver wires a SessionService with the active-tenant resolver.
func newServiceWithResolver(store SessionStore, now func() time.Time, r ActiveTenantResolver) *SessionService {
	return NewSessionService(store, WithSessionClock(now), WithActiveTenantResolver(r))
}

// TestSessionService_IssueResolvesDefaultTenant — Issue uses the user's
// default_tenant_id (T1) as the session's active tenant when it is a tenant the
// user is still a member of.
func TestSessionService_IssueResolvesDefaultTenant(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	res := newFakeActiveTenantResolver()
	res.defaults["user-1"] = "T1"
	res.memberships["user-1"] = []tenancy.TenantMembership{
		{TenantID: "T1", Slug: "t1", Role: "admin"},
		{TenantID: "T2", Slug: "t2", Role: "member"},
	}
	svc := newServiceWithResolver(store, at(t0), res)

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	require.NoError(t, err)

	row, ok, err := store.GetByID(context.Background(), issued.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "T1", row.ActiveTenantID, "active tenant must be the default tenant")
	assert.Equal(t, "T1", row.TenantID, "legacy TenantID must be dual-written to the resolved tenant")
}

// TestSessionService_IssueFallsBackToSoleMembership — with no default tenant but
// exactly one membership, Issue picks that sole membership's tenant.
func TestSessionService_IssueFallsBackToSoleMembership(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	res := newFakeActiveTenantResolver()
	// No default; a single membership.
	res.memberships["user-1"] = []tenancy.TenantMembership{
		{TenantID: "T9", Slug: "t9", Role: "member"},
	}
	svc := newServiceWithResolver(store, at(t0), res)

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	require.NoError(t, err)

	row, ok, err := store.GetByID(context.Background(), issued.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "T9", row.ActiveTenantID, "active tenant must fall back to the sole membership")
	assert.Equal(t, "T9", row.TenantID)
}

// TestSessionService_IssueDefaultNotAMemberFallsBack — a non-empty default that
// is NOT in the membership set is ignored; with a sole OTHER membership, that one
// is used.
func TestSessionService_IssueDefaultNotAMemberFallsBack(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	res := newFakeActiveTenantResolver()
	res.defaults["user-1"] = "GHOST" // default points at a tenant the user no longer belongs to
	res.memberships["user-1"] = []tenancy.TenantMembership{
		{TenantID: "T5", Slug: "t5", Role: "admin"},
	}
	svc := newServiceWithResolver(store, at(t0), res)

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	require.NoError(t, err)

	row, ok, err := store.GetByID(context.Background(), issued.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "T5", row.ActiveTenantID, "an orphaned default falls back to the sole membership")
}

// TestSessionService_IssueZeroMembershipRefused — a user with ZERO memberships
// cannot get a session: Issue returns ErrNoMembership and no row is created.
func TestSessionService_IssueZeroMembershipRefused(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	res := newFakeActiveTenantResolver() // no default, no memberships
	svc := newServiceWithResolver(store, at(t0), res)

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	assert.Nil(t, issued, "no session may be issued for a user with zero memberships")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNoMembership), "zero memberships must return ErrNoMembership, got %v", err)
	assert.NotErrorIs(t, err, ErrInvalidCredentials, "ErrNoMembership must be distinct from ErrInvalidCredentials")

	// No row was persisted.
	_, ok, gerr := store.GetByID(context.Background(), "")
	require.NoError(t, gerr)
	assert.False(t, ok)
	assert.Empty(t, store.rows, "no session row may be created on a refused issuance")
}

// TestSessionService_IssueDefaultMultipleMembershipsNoDefault — with multiple
// memberships and NO default, Issue refuses (the in-app switch picks one later;
// there is no unambiguous active tenant at issuance).
func TestSessionService_IssueMultipleMembershipsNoDefaultRefused(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	res := newFakeActiveTenantResolver()
	res.memberships["user-1"] = []tenancy.TenantMembership{
		{TenantID: "T1", Slug: "t1", Role: "admin"},
		{TenantID: "T2", Slug: "t2", Role: "member"},
	}
	svc := newServiceWithResolver(store, at(t0), res)

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	assert.Nil(t, issued)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNoMembership),
		"multiple memberships with no valid default has no unambiguous active tenant -> ErrNoMembership, got %v", err)
}

// TestSessionService_IssueStillMintsFreshIDsWithResolver — the session-fixation
// and expiry policy is intact when the resolver is wired.
func TestSessionService_IssueStillMintsFreshIDsWithResolver(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	res := newFakeActiveTenantResolver()
	res.defaults["user-1"] = "T1"
	res.memberships["user-1"] = []tenancy.TenantMembership{{TenantID: "T1", Slug: "t1", Role: "admin"}}
	svc := newServiceWithResolver(store, at(t0), res)

	a, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	require.NoError(t, err)
	b, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	require.NoError(t, err)
	assert.NotEqual(t, a.ID, b.ID, "fresh CSPRNG id per Issue (no fixation)")
	assert.NotEqual(t, a.CSRFToken, b.CSRFToken)
	assert.Equal(t, t0.Add(defaultIdleTTL), a.IdleExpiresAt)
	assert.Equal(t, t0.Add(defaultAbsoluteTTL), a.AbsoluteExpiresAt)
}

// TestSessionService_ValidateExposesActiveTenantID — Validate and Peek surface the
// session's ActiveTenantID alongside the existing fields.
func TestSessionService_ValidateExposesActiveTenantID(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	res := newFakeActiveTenantResolver()
	res.defaults["user-1"] = "T1"
	res.memberships["user-1"] = []tenancy.TenantMembership{{TenantID: "T1", Slug: "t1", Role: "admin"}}
	svc := newServiceWithResolver(store, at(t0), res)

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "", SessionMeta{})
	require.NoError(t, err)

	vs, err := svc.Validate(context.Background(), issued.ID)
	require.NoError(t, err)
	assert.Equal(t, "T1", vs.ActiveTenantID, "Validate must expose ActiveTenantID")
	assert.Equal(t, "T1", vs.TenantID)

	pk, err := svc.Peek(context.Background(), issued.ID)
	require.NoError(t, err)
	assert.Equal(t, "T1", pk.ActiveTenantID, "Peek must expose ActiveTenantID")
}

// TestSessionService_ValidateActiveTenantFallsBackToTenantID — defensive: a row
// whose ActiveTenantID is "" (pre-0009-backfill) falls back to the legacy
// TenantID so callers always get a usable tenant.
func TestSessionService_ValidateActiveTenantFallsBackToTenantID(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	// Inject a row directly with an empty ActiveTenantID but a set legacy TenantID.
	_, err := store.Create(context.Background(), tenancy.Session{
		ID: "sess-legacy", UserID: "user-1", TenantID: "T-legacy", CSRFToken: "csrf",
		IdleExpiresAt: t0.Add(time.Hour), AbsoluteExpiresAt: t0.Add(2 * time.Hour),
	})
	require.NoError(t, err)
	svc := newTestService(store, at(t0))

	vs, err := svc.Validate(context.Background(), "sess-legacy")
	require.NoError(t, err)
	assert.Equal(t, "T-legacy", vs.ActiveTenantID,
		"an empty ActiveTenantID must fall back to the legacy TenantID")
}

func TestSessionService_IssueMintsOpaqueIDAndCSRF(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{UserAgent: "ua", ClientIP: "10.0.0.1"})
	require.NoError(t, err)
	require.NotNil(t, issued)

	// 32 bytes base64url (RawURLEncoding) → 43 chars.
	assert.GreaterOrEqual(t, len(issued.ID), 43, "session id must be >=43 base64url chars (>=256 bits)")
	assert.GreaterOrEqual(t, len(issued.CSRFToken), 43, "csrf token must be >=43 base64url chars")
	assert.NotEqual(t, issued.ID, issued.CSRFToken, "id and csrf token must differ")

	// Expiries set from the injected clock.
	assert.Equal(t, t0.Add(defaultIdleTTL), issued.IdleExpiresAt)
	assert.Equal(t, t0.Add(defaultAbsoluteTTL), issued.AbsoluteExpiresAt)

	// A row was persisted with the identity + meta.
	row, ok, err := store.GetByID(context.Background(), issued.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "user-1", row.UserID)
	assert.Equal(t, "tenant-1", row.TenantID)
	assert.Equal(t, issued.CSRFToken, row.CSRFToken)
	assert.Equal(t, "ua", row.UserAgent)
	assert.Equal(t, "10.0.0.1", row.ClientIP)
}

func TestSessionService_IssueMintsDistinctIDsNoFixation(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	a, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)
	b, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	assert.NotEqual(t, a.ID, b.ID, "two Issue calls must mint different ids (CSPRNG, no fixation)")
	assert.NotEqual(t, a.CSRFToken, b.CSRFToken, "csrf tokens must differ per call")
}

func TestSessionService_ValidateSucceedsAndSlidesIdle(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	// 10 minutes later — within both windows.
	t1 := t0.Add(10 * time.Minute)
	svc2 := newTestService(store, at(t1))

	vs, err := svc2.Validate(context.Background(), issued.ID)
	require.NoError(t, err)
	require.NotNil(t, vs)
	assert.Equal(t, "user-1", vs.UserID)
	assert.Equal(t, "tenant-1", vs.TenantID)
	assert.Equal(t, issued.CSRFToken, vs.CSRFToken)

	// Idle window slid forward to t1 + idleTTL; absolute ceiling unchanged.
	row, ok, err := store.GetByID(context.Background(), issued.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, t1, row.LastSeenAt)
	assert.Equal(t, t1.Add(defaultIdleTTL), row.IdleExpiresAt)
	assert.Equal(t, t0.Add(defaultAbsoluteTTL), row.AbsoluteExpiresAt)
}

func TestSessionService_ValidateAbsentIsInvalid(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	_, err := svc.Validate(context.Background(), "does-not-exist")
	assert.True(t, errors.Is(err, ErrSessionInvalid))
}

func TestSessionService_ValidateRevokedIsInvalid(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)
	require.NoError(t, svc.Revoke(context.Background(), issued.ID))

	_, err = svc.Validate(context.Background(), issued.ID)
	assert.True(t, errors.Is(err, ErrSessionInvalid), "revoked session must be ErrSessionInvalid")
}

func TestSessionService_ValidateIdleExpiredIsInvalid(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	// Past the idle window (31m > 30m) but well within the absolute ceiling.
	past := t0.Add(31 * time.Minute)
	svc2 := newTestService(store, at(past))

	_, err = svc2.Validate(context.Background(), issued.ID)
	assert.True(t, errors.Is(err, ErrSessionInvalid), "idle-expired session must be ErrSessionInvalid")
}

func TestSessionService_ValidateAbsoluteExpiredIsInvalid(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	// 13h later: even with the idle window slid by recent activity, the absolute
	// 12h ceiling has passed. Simulate recent activity by sliding idle to "now".
	recent := t0.Add(13 * time.Hour)
	require.NoError(t, store.Touch(context.Background(), issued.ID, recent, recent.Add(defaultIdleTTL)))

	svc2 := newTestService(store, at(recent))
	_, err = svc2.Validate(context.Background(), issued.ID)
	assert.True(t, errors.Is(err, ErrSessionInvalid), "absolute-expired session must be ErrSessionInvalid even with recent activity")
}

func TestSessionService_RevokeThenValidateIsInvalid(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	require.NoError(t, svc.Revoke(context.Background(), issued.ID))
	require.NoError(t, svc.Revoke(context.Background(), issued.ID)) // idempotent

	_, err = svc.Validate(context.Background(), issued.ID)
	assert.True(t, errors.Is(err, ErrSessionInvalid))
}

func TestSessionService_TouchFailureDoesNotFailValidation(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	store.touchErr = errors.New("touch boom")
	t1 := t0.Add(5 * time.Minute)
	svc2 := newTestService(store, at(t1))

	vs, err := svc2.Validate(context.Background(), issued.ID)
	require.NoError(t, err, "a Touch failure must NOT fail validation (best-effort slide)")
	assert.Equal(t, "user-1", vs.UserID)
}

func TestSessionService_RevokeAllForUser(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	a, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)
	b, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)
	other, err := svc.Issue(context.Background(), Identity{UserID: "user-2"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	n, err := svc.RevokeAllForUser(context.Background(), "user-1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)

	_, errA := svc.Validate(context.Background(), a.ID)
	_, errB := svc.Validate(context.Background(), b.ID)
	assert.True(t, errors.Is(errA, ErrSessionInvalid))
	assert.True(t, errors.Is(errB, ErrSessionInvalid))

	// user-2's session is untouched.
	vs, err := svc.Validate(context.Background(), other.ID)
	require.NoError(t, err)
	assert.Equal(t, "user-2", vs.UserID)
}

// TestSessionService_PeekDoesNotSlideIdle proves Peek returns the same validated
// principal as Validate but WITHOUT calling Touch — the side-effect-free read the
// CSRF bootstrap uses so a token fetch does not keep an idle session alive
// (WR-06).
func TestSessionService_PeekDoesNotSlideIdle(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	idleBefore := store.rows[issued.ID].IdleExpiresAt
	store.touches = 0

	// Peek 10 minutes later — well within both windows.
	t1 := t0.Add(10 * time.Minute)
	svc2 := newTestService(store, at(t1))

	pk, err := svc2.Peek(context.Background(), issued.ID)
	require.NoError(t, err)
	require.NotNil(t, pk)
	assert.Equal(t, "user-1", pk.UserID)
	assert.Equal(t, "tenant-1", pk.TenantID)
	assert.Equal(t, issued.CSRFToken, pk.CSRFToken)

	// No Touch, no idle-window slide: the row's idle expiry is unchanged.
	assert.Equal(t, 0, store.touches, "Peek must NOT call Touch (WR-06)")
	assert.Equal(t, idleBefore, store.rows[issued.ID].IdleExpiresAt,
		"Peek must not slide the idle window")
}

// TestSessionService_PeekFailClosedSameAsValidate proves Peek runs the identical
// fail-closed validity policy as Validate (absent/revoked/expired all fold into
// ErrSessionInvalid) — it differs ONLY in not touching.
func TestSessionService_PeekFailClosedSameAsValidate(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	// absent
	_, err := svc.Peek(context.Background(), "nope")
	assert.True(t, errors.Is(err, ErrSessionInvalid), "absent → ErrSessionInvalid")

	// revoked
	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)
	require.NoError(t, svc.Revoke(context.Background(), issued.ID))
	_, err = svc.Peek(context.Background(), issued.ID)
	assert.True(t, errors.Is(err, ErrSessionInvalid), "revoked → ErrSessionInvalid")
}

// TestSessionService_SetActiveTenant — SetActiveTenant persists a new active
// tenant on the session row so a subsequent Validate exposes it (AUTH-19/TEN-04),
// and it does NOT slide any expiry (no double-touch — a switch is a real request
// the middleware already slid via Validate).
func TestSessionService_SetActiveTenant(t *testing.T) {
	t0 := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	store := newFakeSessionStore(at(t0))
	svc := newTestService(store, at(t0))

	issued, err := svc.Issue(context.Background(), Identity{UserID: "user-1"}, "tenant-1", SessionMeta{})
	require.NoError(t, err)

	// Before the switch: the active tenant is the issued tenant.
	vs, err := svc.Peek(context.Background(), issued.ID)
	require.NoError(t, err)
	assert.Equal(t, "tenant-1", vs.ActiveTenantID, "precondition: active tenant is the issued tenant")

	touchesBefore := store.touches
	require.NoError(t, svc.SetActiveTenant(context.Background(), issued.ID, "tenant-2"))
	assert.Equal(t, touchesBefore, store.touches, "SetActiveTenant must not slide the idle window (no double-touch)")

	// After the switch: Peek (and any subsequent Validate) reports the new tenant.
	vs, err = svc.Peek(context.Background(), issued.ID)
	require.NoError(t, err)
	assert.Equal(t, "tenant-2", vs.ActiveTenantID, "active tenant reflects the switch on subsequent reads")
}
