// dual_middleware.go — the management-API dual-auth middleware (Phase 19, Plan
// 04). It accepts EITHER a console session cookie OR a PAT bearer/basic on the
// SAME /api/v1/* surface, strictly ADDITIVE over the existing PAT Middleware:
// the PAT path is delegated to the SHARED authenticatePAT core (middleware.go),
// so machine/CLI PAT auth stays byte-identical and cannot regress.
//
// This middleware is wired ONLY into the management API handler. The git
// smart-HTTP proxy keeps the PAT-only auth.Middleware, so a session cookie is
// STRUCTURALLY never honored on a git endpoint (T-19-04-GIT).
//
// Credential precedence (fail-closed, unambiguous — T-19-04-BYP):
//
//  1. If a PAT-SHAPED credential is present (extractToken ok — a lethe_-prefixed
//     Basic/Bearer value), authenticate via the PAT path. A PAT is the explicit
//     credential, so it ALWAYS wins over a stray cookie; the two are NEVER merged.
//  2. Else if the lethe_session cookie is present, validate it via
//     SessionService.Validate, resolve the (user, tenant) for the validated user
//     id, and build the SAME *Principal shape (Token == nil, SessionAuth == true).
//  3. Else (no credential) → the uniform 401 the PAT middleware emits.
//
// CSRF (T-19-04-CSRF): for a SESSION-authenticated request whose method is unsafe
// (POST/PUT/PATCH/DELETE), VerifyCSRF MUST pass against the session's stored csrf
// token, else 403 and the handler does NOT run. PAT-authenticated requests are
// CSRF-exempt (a bearer/basic credential is not auto-attached by a browser).
// Safe methods (GET/HEAD/OPTIONS) skip CSRF.
//
// Authorization is role-based on Principal.User.Role and tenant-scoped on
// Principal.Tenant for BOTH origins; the SessionAuth marker never widens it.
//
// SECURITY: like the PAT middleware, every reject is the same opaque 401 (no
// enumeration oracle distinguishing missing/invalid PAT from missing/invalid
// session), and no session id / csrf token / raw PAT is ever logged.
package auth

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// PrincipalResolver is the consumer-defined dependency the SESSION branch needs
// to build a Principal from a validated session's user id + ACTIVE tenant WITHOUT
// this package importing tenancy concretely for the lookup (AUTH-17). It resolves
// (userID, activeTenantID) to (user, active tenant, per-membership role): the
// returned tenant is the session's active tenant and the returned role is the
// user's role IN that tenant (from the membership), NOT the legacy User.Role. A
// tiny adapter in main.go (over *tenancy.UserRepo + *tenancy.TenantRepo +
// *tenancy.MembershipRepo) satisfies it structurally, keeping the auth unit tests
// pgx-free.
//
// Fail-closed contract (T-21-04-ORPHAN): the resolver verifies the membership for
// the active tenant still exists; if it was revoked mid-session it falls back to
// the user's default tenant when that is still a live membership, else returns
// found == false. found == false (user/tenant unresolvable, or no live
// membership) is a fail-closed reject (uniform 401), never a 500 oracle. A
// non-nil error is likewise treated as the SAME uniform 401, so a transient
// backend hiccup cannot leak whether a user exists.
type PrincipalResolver interface {
	ResolveActiveTenant(ctx context.Context, userID, activeTenantID string) (*tenancy.User, *tenancy.Tenant, string, bool, error)
}

// DualMiddleware returns net/http middleware for the management API that accepts
// a console session cookie OR a PAT bearer/basic, applying the precedence and
// CSRF rules documented at the top of this file. It reuses the existing Option
// set (WithClock / WithLogger) and the existing reject() discipline (uniform
// 401, never a logged secret).
//
// The PAT branch delegates to authenticatePAT — the SAME extract→hash→resolve→
// expiry→Principal core the standalone Middleware uses — so PAT behavior is
// byte-identical and cannot drift.
func DualMiddleware(resolver TokenResolver, sessions *SessionService, principals PrincipalResolver, opts ...Option) func(http.Handler) http.Handler {
	cfg := &config{
		now:    time.Now,
		logger: log.New(io.Discard, "", 0),
	}
	for _, opt := range opts {
		opt(cfg)
	}
	// The management plane is browser-facing: it must NOT advertise the Basic
	// challenge, or the browser would intercept it with its native auth popup and
	// trap the SPA before its own status-code-401 /sign-in redirect can run. Set
	// it directly on this per-middleware config instance (same package, no global).
	cfg.suppressChallenge = true

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()

			// (1) Explicit PAT credential wins. extractToken is non-authenticating;
			// it only detects a token-SHAPED Basic/Bearer value. When present, the
			// PAT path is authoritative (no cookie is even consulted), so a stray
			// cookie can never alter a PAT request, and the two are never merged.
			if _, hasPAT := extractToken(r); hasPAT {
				p, ok := authenticatePAT(r, resolver, cfg)
				if !ok {
					cfg.reject(w, "pat rejected")
					return
				}
				next.ServeHTTP(w, r.WithContext(NewContext(ctx, p)))
				return
			}

			// (2) No PAT-shaped credential — try a session cookie.
			if sessions != nil {
				if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
					validated, verr := sessions.Validate(ctx, cookie.Value)
					if verr != nil {
						// Indistinguishable: an invalid session (absent/revoked/expired)
						// AND a backend load failure both collapse into the SAME uniform
						// 401 the PAT path emits — no oracle. Never log the session id.
						if errors.Is(verr, ErrSessionInvalid) {
							cfg.logger.Printf("auth: reject: session invalid")
						} else {
							cfg.logger.Printf("auth: reject: session load error")
						}
						cfg.reject(w, "session rejected")
						return
					}

					// Resolve the (user, ACTIVE tenant, per-membership role) for the
					// validated user id + the session's active tenant (AUTH-17). A miss
					// (no live membership, after the orphaned-active-tenant fallback) or a
					// backend error is fail-closed (uniform 401), never a 500/oracle.
					user, tenant, membershipRole, found, lerr := principals.ResolveActiveTenant(ctx, validated.UserID, validated.ActiveTenantID)
					if lerr != nil {
						cfg.logger.Printf("auth: reject: principal lookup error")
						cfg.reject(w, "session rejected")
						return
					}
					if !found || user == nil || tenant == nil {
						cfg.logger.Printf("auth: reject: principal not found")
						cfg.reject(w, "session rejected")
						return
					}

					// CSRF on unsafe methods only: a session-authenticated mutation MUST
					// carry the matching X-CSRF-Token (double-submit). 403 before the
					// handler runs. Safe methods (GET/HEAD/OPTIONS) skip the check.
					if isUnsafeMethod(r.Method) && !VerifyCSRF(r, validated.CSRFToken) {
						cfg.logger.Printf("auth: reject: csrf failed")
						w.Header().Set("Content-Type", "text/plain; charset=utf-8")
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte("403 Forbidden\n"))
						return
					}

					// Stamp the PER-MEMBERSHIP role for the ACTIVE tenant onto the user
					// BEFORE building the Principal (SC#4). This is what keeps requireAdmin
					// and the ~30 p.Tenant.ID handlers UNCHANGED: they read p.User.Role and
					// p.Tenant.ID, which now reflect the active tenant and the role in it —
					// admin-in-T1 does not grant admin-in-T2 (T-21-03-ESC). Copy the user so
					// we never mutate the resolver's shared row.
					u := *user
					u.Role = membershipRole

					// Build the SAME Principal shape as the PAT path, but with Token ==
					// nil (a session carries no PAT) and SessionAuth == true. Authz stays
					// role+tenant based downstream.
					p := &Principal{Token: nil, User: &u, Tenant: tenant, SessionAuth: true}
					next.ServeHTTP(w, r.WithContext(NewContext(ctx, p)))
					return
				}
			}

			// (3) Neither a PAT-shaped credential nor a session cookie: uniform 401.
			cfg.reject(w, "no credential")
		})
	}
}

// isUnsafeMethod reports whether an HTTP method is state-changing and therefore
// subject to the CSRF double-submit check for session-authenticated requests.
// The safe methods (GET, HEAD, OPTIONS, TRACE) are exempt; everything else
// (POST/PUT/PATCH/DELETE and any non-standard verb) is treated as unsafe,
// fail-closed.
func isUnsafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	default:
		return true
	}
}
