// session.go — the provider-agnostic SessionService (Phase 19, Plan 03).
//
// This is the reusable core the login/logout/middleware layer (Plan 04) wires
// into HTTP. It is deliberately decoupled from WHICH provider verified the
// human: Issue takes a bare auth.Identity (a user id) + tenant id + request
// meta — NEVER a password or an IdentityProvider — so a future OIDC/LDAP
// provider's verified Identity mints a session through this EXACT path. That
// provider-agnostic issuance is the BL-12 architectural requirement.
//
// Validity policy (kept OUT of the tenancy DAL, which stores raw rows): a
// session is valid only if it is not revoked, is within its sliding idle window
// AND within its hard absolute ceiling. Validate folds all three failure modes
// into ONE sentinel (ErrSessionInvalid) so the caller cannot build an oracle
// that distinguishes "revoked" from "expired" from "absent".
//
// SECURITY: the session id and csrf token are secret material minted from
// crypto/rand. They are NEVER logged and NEVER embedded in an error here —
// errors carry only opaque context. (The id IS the credential.)
package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// ErrSessionInvalid is the SINGLE sentinel Validate returns for EVERY reason a
// session is not usable — absent, revoked, idle-expired, OR absolute-expired.
// Callers MUST compare with errors.Is and MUST NOT distinguish the underlying
// cause: collapsing the modes denies an attacker an oracle (e.g. telling a
// revoked id from an expired one, or a known id from an unknown one). A backend
// failure (store unavailable) is a DIFFERENT wrapped error, never collapsed into
// this sentinel.
var ErrSessionInvalid = errors.New("auth: session invalid")

// ErrNoMembership is returned by Issue when the authenticated user has NO tenant
// membership: there is no tenant the session could be active in, so login MUST be
// refused (AUTH-17). It is DISTINCT from ErrInvalidCredentials — the login
// handler maps both to the SAME uniform 401 (no "no tenant" vs "bad password"
// enumeration oracle, T-21-02-NOMEM), but the service keeps them separate so an
// operator log can record the real reason. It is never returned for a user who
// has at least one membership.
var ErrNoMembership = errors.New("auth: user has no tenant membership")

// Default session TTLs.
//
//   - defaultIdleTTL is the SLIDING inactivity window: a session unused for this
//     long is dead, but each authenticated hit slides it forward. 30 minutes
//     balances a low-friction console against a short hijack window after a
//     walk-away.
//   - defaultAbsoluteTTL is the HARD ceiling regardless of activity: even a
//     continuously-active session must re-authenticate after this long. 12 hours
//     caps a single working day, bounding the lifetime of a stolen-but-active
//     session and forcing a fresh credential check daily.
const (
	defaultIdleTTL     = 30 * time.Minute
	defaultAbsoluteTTL = 12 * time.Hour
)

// sessionIDBytes is the entropy of the opaque session id and csrf token: 32
// bytes = 256 bits, base64url-encoded to 43 chars. This matches the existing
// PAT entropy budget (tenancy.tokenEntropyBytes) — computationally infeasible to
// guess, non-sequential, opaque.
const sessionIDBytes = 32

// SessionMeta is the non-secret request context recorded with a session for
// auditing/forensics. It is informational only — NOT used in any validity check.
type SessionMeta struct {
	UserAgent string
	ClientIP  string
}

// IssuedSession is the result of Issue: the opaque secrets the caller hands to
// the browser (Plan 04 sets them as cookies) plus the computed expiries. The id
// is the session cookie value; the CSRFToken is the double-submit token.
type IssuedSession struct {
	ID                string
	CSRFToken         string
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
}

// ValidatedSession is the non-secret result of a successful Validate: the
// authenticated principal (user + tenant) plus the session's csrf token so the
// middleware can run the double-submit check on unsafe requests.
type ValidatedSession struct {
	UserID   string
	TenantID string
	// ActiveTenantID is the session's active tenant (AUTH-17) — the tenant the
	// management Principal is scoped to. It is sourced from the session row's
	// ActiveTenantID, falling back to the legacy TenantID when ActiveTenantID is
	// "" (defensive for any pre-0009-backfill row). The middleware uses it to
	// resolve the Principal's tenant + per-membership role.
	ActiveTenantID string
	CSRFToken      string
}

// SessionStore is the consumer-defined seam over the tenancy session DAL —
// satisfied structurally by *tenancy.SessionRepo, so internal/tenancy never
// imports internal/auth and the service is unit-testable with an in-memory fake.
type SessionStore interface {
	Create(ctx context.Context, s tenancy.Session) (*tenancy.Session, error)
	GetByID(ctx context.Context, id string) (*tenancy.Session, bool, error)
	Touch(ctx context.Context, id string, lastSeen, idleExpires time.Time) error
	Revoke(ctx context.Context, id string) error
	RevokeAllForUser(ctx context.Context, userID string) (int64, error)
	// SetActiveTenant mutates a session's active_tenant_id (the in-app tenant
	// switch, AUTH-19/TEN-04). It is a pure persistence primitive — *tenancy.SessionRepo
	// implements it from Phase 20. Membership authorization is the CALLER's job (the
	// switch handler), NOT this store.
	SetActiveTenant(ctx context.Context, id, tenantID string) error
}

// ActiveTenantResolver is the consumer-defined seam Issue uses to resolve a
// session's ACTIVE tenant at issuance time (AUTH-17). It exposes exactly two
// reads — the user's default tenant and their (ordered) memberships — so
// internal/auth stays free of a concrete tenancy dependency for this lookup. The
// two methods are satisfied STRUCTURALLY by separate tenancy types (DefaultTenant
// by a *tenancy.UserRepo-backed adapter reading User.DefaultTenantID,
// ListTenantsForUser by *tenancy.MembershipRepo), so main.go wires a tiny struct
// embedding both repos. It is OPTIONAL on the service: when unset (the CLI / tests
// that mint a session for a fixed tenant), Issue uses the caller-supplied tenant
// id verbatim and the membership gate does not apply.
//
// DefaultTenant returns "" when the user has no default_tenant_id (SQL NULL).
// ListTenantsForUser returns an empty slice (not an error) for a user with no
// memberships — that is the case Issue refuses with ErrNoMembership.
type ActiveTenantResolver interface {
	DefaultTenant(ctx context.Context, userID string) (string, error)
	ListTenantsForUser(ctx context.Context, userID string) ([]tenancy.TenantMembership, error)
}

// SessionService issues, validates, and revokes server-side sessions for ANY
// verified identity. It owns the validity policy; the store owns persistence.
type SessionService struct {
	store       SessionStore
	now         func() time.Time
	idleTTL     time.Duration
	absoluteTTL time.Duration
	logger      *log.Logger
	// activeTenant resolves a session's active tenant at issuance (AUTH-17). nil
	// when not wired — Issue then uses the caller-supplied tenant id verbatim and
	// the zero-membership gate does not apply (CLI / fixed-tenant callers).
	activeTenant ActiveTenantResolver
}

// SessionOption customizes a SessionService.
type SessionOption func(*SessionService)

// WithSessionClock overrides the time source used for expiry computation and
// checks. Defaults to time.Now. Tests inject a fixed clock to exercise
// idle/absolute expiry deterministically (mirrors auth.WithClock).
func WithSessionClock(now func() time.Time) SessionOption {
	return func(s *SessionService) {
		if now != nil {
			s.now = now
		}
	}
}

// WithSessionLogger sets the logger for opaque, non-secret operational notes
// (e.g. a best-effort idle-slide failure). Defaults to a discarding logger. The
// logger is NEVER given the session id or csrf token.
func WithSessionLogger(l *log.Logger) SessionOption {
	return func(s *SessionService) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithSessionTTLs overrides the idle and absolute TTLs. Non-positive values are
// ignored (the default is kept). Intended for explicit operator tuning, not env
// reads (the package stays env-free; main.go passes any override).
func WithSessionTTLs(idle, absolute time.Duration) SessionOption {
	return func(s *SessionService) {
		if idle > 0 {
			s.idleTTL = idle
		}
		if absolute > 0 {
			s.absoluteTTL = absolute
		}
	}
}

// WithActiveTenantResolver wires the seam Issue uses to resolve a session's
// active tenant from the user's default tenant + memberships (AUTH-17). When set,
// Issue IGNORES its tenantID argument and computes the active tenant itself,
// refusing issuance with ErrNoMembership for a user with zero memberships. When
// unset, Issue keeps using the supplied tenantID verbatim (CLI / fixed-tenant
// callers and the existing tests). A nil resolver is ignored (the default).
func WithActiveTenantResolver(r ActiveTenantResolver) SessionOption {
	return func(s *SessionService) {
		if r != nil {
			s.activeTenant = r
		}
	}
}

// NewSessionService constructs a SessionService over store with the default
// clock (time.Now), default TTLs (30m idle / 12h absolute), and a discarding
// logger, then applies opts.
func NewSessionService(store SessionStore, opts ...SessionOption) *SessionService {
	s := &SessionService{
		store:       store,
		now:         time.Now,
		idleTTL:     defaultIdleTTL,
		absoluteTTL: defaultAbsoluteTTL,
		logger:      log.New(io.Discard, "", 0),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// generateOpaqueID mints a 256-bit CSPRNG opaque token, base64url-encoded with
// no padding (43 chars). Reused for BOTH the session id and the csrf token. A
// crypto/rand failure is returned wrapped (treated as fatal by the caller) and
// is the ONLY error path — the value itself is never logged.
func generateOpaqueID() (string, error) {
	b := make([]byte, sessionIDBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("auth: generate session id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Issue mints a fresh session for an already-authenticated identity. It takes
// ONLY the identity (user id) + tenant id + request meta — NEVER a password or a
// provider — so any provider's verified Identity issues the same way. It mints a
// fresh opaque session id and a distinct csrf token (both 256-bit CSPRNG),
// computes idleExpiresAt = now + idleTTL and absoluteExpiresAt = now +
// absoluteTTL, persists the row, and returns the secrets + expiries.
//
// Active-tenant resolution (AUTH-17): when an ActiveTenantResolver is wired, the
// supplied tenantID is IGNORED and the session's active tenant is resolved here —
// the user's default_tenant_id when it is a tenant they still belong to, else
// their sole membership, else ErrNoMembership (a user with zero memberships
// cannot get a session, and multiple memberships with no usable default are
// ambiguous so are likewise refused — the in-app switch picks one later). When NO
// resolver is wired, the supplied tenantID is used verbatim (CLI / fixed-tenant
// callers). The resolved value is DUAL-WRITTEN to BOTH ActiveTenantID (the new,
// switchable column) and the legacy TenantID (expand-contract: nothing reading
// session.TenantID breaks until the CONTRACT migration).
//
// Session-fixation defense: the id is minted FRESH here and is never derived
// from any client-supplied value; Plan 04 calls Issue only AFTER successful
// authentication, so a pre-auth or attacker-chosen id can never be promoted to a
// valid session. The active-tenant resolution runs BEFORE the id is minted, so a
// refused issuance (ErrNoMembership) never mints an id or persists a row.
func (s *SessionService) Issue(ctx context.Context, identity Identity, tenantID string, meta SessionMeta) (*IssuedSession, error) {
	activeTenant := tenantID
	if s.activeTenant != nil {
		resolved, err := s.resolveActiveTenant(ctx, identity.UserID)
		if err != nil {
			return nil, err
		}
		activeTenant = resolved
	}

	id, err := generateOpaqueID()
	if err != nil {
		return nil, err
	}
	csrf, err := generateOpaqueID()
	if err != nil {
		return nil, err
	}

	now := s.now()
	idleExpires := now.Add(s.idleTTL)
	absoluteExpires := now.Add(s.absoluteTTL)

	row := tenancy.Session{
		ID:     id,
		UserID: identity.UserID,
		// Dual-write the resolved active tenant to BOTH columns (expand-contract):
		// ActiveTenantID is the switchable source of truth; TenantID stays populated
		// so any code still reading the legacy column keeps working.
		TenantID:          activeTenant,
		ActiveTenantID:    activeTenant,
		CSRFToken:         csrf,
		IdleExpiresAt:     idleExpires,
		AbsoluteExpiresAt: absoluteExpires,
		UserAgent:         meta.UserAgent,
		ClientIP:          meta.ClientIP,
	}
	if _, err := s.store.Create(ctx, row); err != nil {
		// Do NOT embed the id/csrf — both are secret.
		return nil, fmt.Errorf("auth: issue session: %w", err)
	}

	return &IssuedSession{
		ID:                id,
		CSRFToken:         csrf,
		IdleExpiresAt:     idleExpires,
		AbsoluteExpiresAt: absoluteExpires,
	}, nil
}

// resolveActiveTenant picks the session's active tenant for userID using the
// wired ActiveTenantResolver (AUTH-17). The rule, fail-closed:
//   - zero memberships          -> ErrNoMembership (no tenant to be active in)
//   - default_tenant_id that is in the membership set -> use the default
//   - otherwise, exactly one membership -> use that sole membership's tenant
//   - otherwise (no usable default, >1 membership)    -> ErrNoMembership
//     (ambiguous at issuance; the in-app switch chooses later)
//
// A backend error from either lookup is returned wrapped (NOT ErrNoMembership),
// so an operator can tell a store outage from a genuinely tenant-less user.
func (s *SessionService) resolveActiveTenant(ctx context.Context, userID string) (string, error) {
	memberships, err := s.activeTenant.ListTenantsForUser(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("auth: resolve active tenant: %w", err)
	}
	if len(memberships) == 0 {
		return "", ErrNoMembership
	}

	def, err := s.activeTenant.DefaultTenant(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("auth: resolve default tenant: %w", err)
	}
	if def != "" {
		for _, m := range memberships {
			if m.TenantID == def {
				return def, nil
			}
		}
	}

	// No usable default. A sole membership is unambiguous; more than one is not.
	if len(memberships) == 1 {
		return memberships[0].TenantID, nil
	}
	return "", ErrNoMembership
}

// Validate resolves a presented session id to its principal. It returns
// ErrSessionInvalid — indistinguishably — when the session is absent, revoked,
// past its idle expiry, OR past its absolute expiry. On success it slides the
// idle window (best-effort Touch; a Touch failure does NOT fail validation) and
// returns the user id, tenant id, and csrf token (so the Plan 04 middleware can
// run the double-submit check).
//
// A backend failure on the load is returned as a wrapped error that does NOT
// satisfy errors.Is(err, ErrSessionInvalid): an operator can distinguish a store
// outage from a bad credential, but a remote attacker cannot.
func (s *SessionService) Validate(ctx context.Context, sessionID string) (*ValidatedSession, error) {
	_, vs, err := s.resolveValid(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	// Slide the idle window best-effort: a Touch failure must not deny an
	// otherwise-valid session (the row stays valid until its existing idle
	// expiry). Log only an opaque note — never the id.
	now := s.now()
	if err := s.store.Touch(ctx, sessionID, now, now.Add(s.idleTTL)); err != nil {
		s.logger.Printf("auth: session idle-slide failed (continuing)")
	}

	return vs, nil
}

// Peek resolves a presented session id to its principal WITHOUT sliding the idle
// window — the side-effect-free counterpart of Validate (WR-06). It runs the
// identical fail-closed validity policy (absent / revoked / idle-expired /
// absolute-expired all fold into ErrSessionInvalid; a backend failure is a
// distinct wrapped error) but deliberately does NOT call Touch. It exists for
// reads that must NOT count as authenticated activity — notably the CSRF-token
// bootstrap (GET /auth/csrf), which must reflect the session's csrf without
// keeping an otherwise-idle session alive by polling. Normal request validation
// stays on Validate so real activity still slides the idle window.
func (s *SessionService) Peek(ctx context.Context, sessionID string) (*ValidatedSession, error) {
	_, vs, err := s.resolveValid(ctx, sessionID)
	return vs, err
}

// resolveValid loads a session row and applies the validity policy, returning the
// raw row plus the non-secret ValidatedSession on success. It is the shared core
// of Validate (which then slides the idle window) and Peek (which does not), so
// the fail-closed, no-oracle policy lives in ONE place. A backend load failure is
// a wrapped error that does NOT satisfy errors.Is(err, ErrSessionInvalid).
func (s *SessionService) resolveValid(ctx context.Context, sessionID string) (*tenancy.Session, *ValidatedSession, error) {
	row, found, err := s.store.GetByID(ctx, sessionID)
	if err != nil {
		// Backend failure — operationally distinct, never collapsed into the
		// invalid-session sentinel. Do NOT embed the id.
		return nil, nil, fmt.Errorf("auth: load session: %w", err)
	}
	if !found {
		return nil, nil, ErrSessionInvalid
	}

	now := s.now()
	// Fold revoked / idle-expired / absolute-expired into ONE sentinel — no oracle.
	if row.RevokedAt != nil ||
		!now.Before(row.IdleExpiresAt) ||
		!now.Before(row.AbsoluteExpiresAt) {
		return nil, nil, ErrSessionInvalid
	}

	// Expose the active tenant, defaulting to the legacy TenantID when the
	// ActiveTenantID column is empty (pre-0009-backfill defensiveness; 0009 did
	// backfill it from tenant_id, so this branch is belt-and-suspenders).
	activeTenant := row.ActiveTenantID
	if activeTenant == "" {
		activeTenant = row.TenantID
	}

	return row, &ValidatedSession{
		UserID:         row.UserID,
		TenantID:       row.TenantID,
		ActiveTenantID: activeTenant,
		CSRFToken:      row.CSRFToken,
	}, nil
}

// Revoke performs server-side logout: it stamps revoked_at so the session is
// dead instantly regardless of the cookie. Idempotent — re-revoking a revoked or
// absent session is a no-op (no error).
func (s *SessionService) Revoke(ctx context.Context, sessionID string) error {
	if err := s.store.Revoke(ctx, sessionID); err != nil {
		// Do NOT embed the id.
		return fmt.Errorf("auth: revoke session: %w", err)
	}
	return nil
}

// RevokeAllForUser revokes every not-yet-revoked session of a user — session
// rotation on password change or privilege change (called by Plan 04/05).
// Returns the number of sessions revoked by this call.
func (s *SessionService) RevokeAllForUser(ctx context.Context, userID string) (int64, error) {
	n, err := s.store.RevokeAllForUser(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("auth: revoke all sessions for user %q: %w", userID, err)
	}
	return n, nil
}

// SetActiveTenant persists a new active tenant for a session (the in-app tenant
// switch, AUTH-19/TEN-04). It is a thin wrapper over the store's SetActiveTenant
// primitive: it mutates ONLY the session row's active_tenant_id, scoping every
// subsequent management request on this session to the new tenant (the
// middleware re-resolves the active-tenant Principal per request).
//
// AUTHORIZATION IS THE CALLER'S RESPONSIBILITY: this mutator is a pure
// persistence primitive (like *tenancy.SessionRepo) and performs NO membership
// check — the switch handler MUST verify the user is a member of tenantID BEFORE
// calling this, else it would let a session point at a tenant the user does not
// belong to. It is a deliberate non-goal to re-implement that gate here.
//
// EXPIRY IS UNTOUCHED: a switch is a real authenticated request that already slid
// the idle window via Validate in the middleware, so SetActiveTenant does NOT
// touch any expiry (no double-slide) and is NOT a fixation concern (the id is not
// rotated — the SAME authenticated session simply changes its active tenant).
//
// The session id is secret material — it is NEVER logged or embedded in the
// wrapped error ("auth: %w" carries only opaque context).
func (s *SessionService) SetActiveTenant(ctx context.Context, sessionID, tenantID string) error {
	if err := s.store.SetActiveTenant(ctx, sessionID, tenantID); err != nil {
		// Do NOT embed the session id; it is secret.
		return fmt.Errorf("auth: set active tenant: %w", err)
	}
	return nil
}

// compile-time assertion: *tenancy.SessionRepo satisfies SessionStore.
var _ SessionStore = (*tenancy.SessionRepo)(nil)
