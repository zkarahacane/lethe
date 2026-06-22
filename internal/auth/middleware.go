package auth

import (
	"context"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// realm is the HTTP Basic auth realm advertised on 401 so git clients re-prompt
// for credentials. It is advertised ONLY on the git smart-HTTP plane (the
// standalone Middleware); the browser-facing management plane (DualMiddleware)
// SUPPRESSES it — see config.suppressChallenge.
const realm = `Basic realm="lethe"`

// unauthorizedBody is the single generic 401 body. It is identical for missing,
// unknown, and expired credentials so the response leaks no oracle.
const unauthorizedBody = "401 Unauthorized\n"

// MembershipRoleResolver is the OPTIONAL consumer-defined seam the PAT path uses
// to read a user's PER-MEMBERSHIP role for a tenant (AUTH-20 / TEN-03). It is
// satisfied structurally by *tenancy.MembershipRepo (and the api MembershipService
// fake) via GetRole. When wired (WithMembershipRoles), the PAT Principal's role is
// the membership role for the TOKEN's tenant — consistent with the session path —
// instead of the legacy User.Role. It is wired ONLY into the management
// DualMiddleware; the git-proxy Middleware leaves it nil, so the data-plane PAT
// behavior is byte-unchanged (a PAT is always pinned to its token tenant — it
// NEVER resolves the session's active tenant).
type MembershipRoleResolver interface {
	GetRole(ctx context.Context, userID, tenantID string) (string, bool, error)
}

// config holds resolved middleware options.
type config struct {
	now    func() time.Time
	logger *log.Logger

	// suppressChallenge, when true, omits the WWW-Authenticate: Basic re-prompt
	// header from a 401. The ZERO VALUE (false) MUST mean "challenge ON" so the
	// git smart-HTTP plane keeps re-prompting the git CLI with NO change and no
	// field-init regression can silently drop it; only the browser-facing
	// management plane (DualMiddleware) deliberately opts INTO suppression.
	suppressChallenge bool

	// membershipRoles, when set, makes authenticatePAT stamp the PAT Principal's
	// role from the membership for the TOKEN's tenant (AUTH-20). nil (the git-proxy
	// default) keeps the legacy User.Role verbatim, so the data-plane PAT behavior
	// is byte-unchanged. It is read for token.tenant_id ONLY — never a session's
	// active tenant (a PAT carries no session).
	membershipRoles MembershipRoleResolver
}

// Option customizes the middleware.
type Option func(*config)

// WithClock overrides the time source used for expiry checks. Defaults to
// time.Now. Tests inject a fixed clock to exercise expired/non-expired tokens
// deterministically.
func WithClock(now func() time.Time) Option {
	return func(c *config) {
		if now != nil {
			c.now = now
		}
	}
}

// WithLogger sets the logger for opaque rejection notes. Defaults to a logger
// that discards output. The logger is only ever given non-secret, opaque
// reasons — never the raw token or its hash.
func WithLogger(l *log.Logger) Option {
	return func(c *config) {
		if l != nil {
			c.logger = l
		}
	}
}

// WithMembershipRoles wires the OPTIONAL membership-role resolver so the PAT
// Principal's role is the PER-MEMBERSHIP role for the TOKEN's tenant (AUTH-20 /
// TEN-03), consistent with the session path. It is intended ONLY for the
// management DualMiddleware; the git-proxy Middleware must NOT set it, keeping the
// data-plane PAT behavior byte-unchanged. A nil resolver is ignored (the default).
//
// CRITICAL: the resolver is read for token.tenant_id ONLY. A PAT NEVER consults a
// session or a session's active tenant — it stays pinned to its token tenant.
func WithMembershipRoles(r MembershipRoleResolver) Option {
	return func(c *config) {
		if r != nil {
			c.membershipRoles = r
		}
	}
}

// Middleware returns net/http middleware that authenticates a PAT on every
// request — route-agnostic, so it guards both clone and push.
//
// Flow: extract a token-shaped credential; if none, 401. Hash it with
// tenancy.HashToken and resolve via resolver.FindByHash; if no token matches,
// 401. If the token is expired against the configured clock, 401. Otherwise
// best-effort stamp last-used (failure does NOT block the request), inject the
// *Principal into the request context, and call next.
//
// On the git plane (this Middleware) every 401 sets WWW-Authenticate: Basic
// realm="lethe" and writes the same generic body regardless of the underlying
// reason. The management plane (DualMiddleware) suppresses that header because a
// browser would otherwise intercept the Basic challenge and show its native auth
// popup, trapping the SPA in a popup loop before its own /sign-in redirect can
// run. The body and 401 status stay identical on both planes — only the header
// presence differs.
func Middleware(resolver TokenResolver, opts ...Option) func(http.Handler) http.Handler {
	cfg := &config{
		now:    time.Now,
		logger: log.New(io.Discard, "", 0),
	}
	for _, opt := range opts {
		opt(cfg)
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := authenticatePAT(r, resolver, cfg)
			if !ok {
				// authenticatePAT already logged the opaque reason; emit the uniform
				// 401 (same body/header for missing/unknown/expired/backend-error).
				cfg.reject(w, "pat rejected")
				return
			}
			next.ServeHTTP(w, r.WithContext(NewContext(r.Context(), p)))
		})
	}
}

// authenticatePAT runs the SINGLE PAT authentication core shared by both
// Middleware and DualMiddleware so the PAT path can never drift between them:
// extract a token-shaped credential, hash it, resolve it, enforce expiry, and
// best-effort stamp last-used. It returns the built *Principal (with a non-nil
// Token and SessionAuth == false) and ok == true on success.
//
// On any failure — no token-shaped credential, a backend resolver error, an
// unknown token, or an expired token — it logs ONLY an opaque, non-secret reason
// (never the raw token or its hash) and returns (nil, false). The caller writes
// the uniform 401; this helper never writes to the ResponseWriter, so its single
// failure shape stays indistinguishable to the client (no oracle).
func authenticatePAT(r *http.Request, resolver TokenResolver, cfg *config) (*Principal, bool) {
	raw, ok := extractToken(r)
	if !ok {
		cfg.logger.Printf("auth: reject: no credential")
		return nil, false
	}

	hash := tenancy.HashToken(raw)
	ctx := r.Context()
	token, user, tenant, err := resolver.FindByHash(ctx, hash)
	if err != nil {
		// A backend error is not an auth oracle: treat as a reject. Log only an
		// opaque reason (never the hash/token).
		cfg.logger.Printf("auth: reject: resolver error")
		return nil, false
	}
	if token == nil {
		cfg.logger.Printf("auth: reject: unknown token")
		return nil, false
	}
	if token.Expired(cfg.now()) {
		cfg.logger.Printf("auth: reject: expired")
		return nil, false
	}

	// Best-effort last-used stamp. Never block the request on failure; log only
	// an opaque note.
	if err := resolver.TouchLastUsed(ctx, token.ID, cfg.now()); err != nil {
		cfg.logger.Printf("auth: touch last-used failed")
	}

	// PER-MEMBERSHIP role for the TOKEN's tenant (AUTH-20 / TEN-03), consistent
	// with the session path — but ONLY when the management plane wired the
	// resolver. The git-proxy Middleware leaves it nil, so the data-plane PAT keeps
	// the legacy User.Role byte-for-byte. The role is read for tenant.ID (the
	// token's tenant) — NEVER a session's active tenant; a PAT carries no session.
	//
	// Fail-closed on the role: a user with no membership in the token tenant keeps
	// the legacy/empty role rather than borrowing another tenant's; a backend error
	// is logged opaquely and likewise leaves the legacy role (never a 500 here, and
	// never an admin grant by accident). Copy the user so the resolver's shared row
	// is never mutated.
	if cfg.membershipRoles != nil && user != nil && tenant != nil {
		if role, member, gerr := cfg.membershipRoles.GetRole(ctx, user.ID, tenant.ID); gerr != nil {
			cfg.logger.Printf("auth: pat membership-role lookup failed (keeping legacy role)")
		} else if member {
			u := *user
			u.Role = role
			user = &u
		}
	}

	return &Principal{Token: token, User: user, Tenant: tenant}, true
}

// reject writes a uniform 401 with a generic body, logging only the opaque
// reason — never the token or its hash. The WWW-Authenticate: Basic re-prompt
// header is set UNLESS suppressChallenge is true (the management plane), so the
// status and body stay byte-identical across planes and only the header presence
// differs.
func (c *config) reject(w http.ResponseWriter, reason string) {
	c.logger.Printf("auth: reject: %s", reason)
	if !c.suppressChallenge {
		w.Header().Set("WWW-Authenticate", realm)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = io.WriteString(w, unauthorizedBody)
}
