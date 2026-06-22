// auth_handlers.go — the console human-session endpoints (Phase 19, Plan 04).
//
// These three handlers wire the provider-agnostic session core (internal/auth
// Plans 02/03) into HTTP, ADDITIVE over the existing PAT auth:
//
//   - POST /api/v1/auth/login  — UNAUTHENTICATED (it is how you GET a session;
//     registered on the OUTER mux, outside the auth middleware). Body
//     {email,password,tenant}: resolve the tenant by slug, call
//     IdentityProvider.Authenticate, and on success SessionService.Issue → set the
//     session + csrf cookies → 200 {user, csrf_token}. On any credential failure:
//     a single uniform 401, NO Set-Cookie, no enumeration oracle (wrong-email and
//     wrong-password are indistinguishable — the provider collapses them). Login
//     is CSRF-exempt (no session yet). Audited user.login (ResultOK / Unauthorized).
//
//   - POST /api/v1/auth/logout — SESSION-authenticated (behind the dual
//     middleware): read the session id from the cookie, Revoke it server-side,
//     clear both cookies, 204. Idempotent. Audited user.logout.
//
//   - GET /api/v1/auth/csrf — SESSION-authenticated: returns {csrf_token} for the
//     current session so the SPA can (re)prime its X-CSRF-Token header. For a
//     PAT-authenticated caller (Token != nil) it returns 200 with an EMPTY token
//     (a PAT carries no CSRF requirement).
//
// SECURITY: the password is read ONLY to pass to Authenticate — it is NEVER
// logged and NEVER echoed. The session id and csrf token are never logged; the
// audit actor is the sanitized submitted email only.
package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
)

// loginRequest is the body for POST /api/v1/auth/login. Authentication is now a
// GLOBAL identity by email (AUTH-16): there is NO tenant field — the session's
// active tenant is resolved server-side at issuance from the user's default
// tenant / sole membership. decodeJSON uses DisallowUnknownFields, so a client
// that still sends a `tenant` field gets a 400 (the old contract is rejected
// loudly rather than silently ignored). password is request-only — it is never
// serialized back, never logged.
type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// loginUserDTO is the minimal user object returned on a successful login. It is
// deliberately a tiny subset of userDTO (no created_at / tenant_id / status) —
// just enough for the console to render the signed-in identity.
type loginUserDTO struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

// loginResponse is the 200 body. The csrf_token is ALSO returned here (besides
// the JS-readable csrf cookie) so the SPA can prime its X-CSRF-Token header on
// the very first authenticated request without reading the cookie.
type loginResponse struct {
	User      loginUserDTO `json:"user"`
	CSRFToken string       `json:"csrf_token"`
}

// csrfResponse is the GET /api/v1/auth/csrf body.
type csrfResponse struct {
	CSRFToken string `json:"csrf_token"`
}

// sessionPlaneReady reports whether the human-session plane is wired. When it is
// not, the auth endpoints fail closed with 503 (never a panic), matching the
// Audit/MappingConfig optionality discipline.
func (s *server) sessionPlaneReady() bool {
	return s.deps.Sessions != nil && s.deps.Identity != nil
}

// handleLogin authenticates a GLOBAL (email,password) and, on success, issues a
// fresh session whose ACTIVE tenant the session service resolves itself (AUTH-16
// / AUTH-17), then sets the session + csrf cookies. It is UNAUTHENTICATED by
// route placement (outer mux). It fails closed with 503 when the session plane
// is not wired.
func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.sessionPlaneReady() {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "session login is not enabled")
		return
	}

	var req loginRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Email == "" || req.Password == "" {
		// A missing field is a 400 (malformed request), distinct from a 401
		// (well-formed but wrong credentials). This does not leak whether the
		// account exists — it only says the request shape is incomplete.
		writeError(w, s.deps.Logger, http.StatusBadRequest, "email and password are required")
		return
	}

	ctx := r.Context()

	// Verify the credentials GLOBALLY by email (AUTH-16 — no tenant slug). The
	// provider collapses unknown-user / NULL-hash / wrong-password into
	// ErrInvalidCredentials with a constant-time dummy verify (no enumeration
	// oracle, no timing short-circuit — Plan 02).
	identity, err := s.deps.Identity.Authenticate(ctx, req.Email, req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			s.recordLoginAudit(ctx, "", req.Email, audit.ResultUnauthorized)
			s.failLogin(w)
			return
		}
		// A backend failure is operationally distinct (500), never an auth oracle.
		// Never log the password.
		s.deps.Logger.Printf("api: login: authenticate backend error")
		writeError(w, s.deps.Logger, http.StatusInternalServerError, "internal error")
		return
	}

	// Status gate (WR-02). The credentials are correct, but a session is minted
	// ONLY for an ACTIVE user: a non-active user (e.g. pending/invited-not-accepted)
	// must not bypass the invite-acceptance gate by logging straight in. This
	// collapses into the SAME uniform 401 as a bad password (no "pending" vs "bad
	// password" oracle), with the real reason recorded server-side. The argon2
	// verify already ran above, so this gate adds no distinguishing timing.
	//
	// SUSPENDED-ORG enforcement (WR-02, D-12): the per-LOGIN suspended-tenant
	// pre-check is gone with the tenant slug — login no longer names a tenant, and
	// the active tenant is resolved INSIDE Sessions.Issue (which does not surface
	// the resolved tenant's status cheaply). The guarantee is NOT dropped: it moves
	// to the authenticated requests that follow, where DualMiddleware's
	// PrincipalResolver + the suspended-tenant handler guards (Phase 16) refuse a
	// suspended org on every subsequent call. A fresh cookie alone grants no access
	// to a suspended org. (Re-instating a per-login refusal would require Issue to
	// return the resolved tenant; tracked for a follow-up if product wants the
	// cookie itself withheld.)
	if u, found, uerr := s.deps.Users.GetByID(ctx, identity.UserID); uerr == nil && found && u.Status != "active" {
		s.deps.Logger.Printf("api: login: rejected non-active user status=%q", u.Status)
		s.recordLoginAudit(ctx, "", req.Email, audit.ResultUnauthorized)
		s.failLogin(w)
		return
	}

	// Session fixation defense: Issue mints a BRAND-NEW session id only AFTER
	// Authenticate succeeds; no pre-login or client-supplied value seeds it. The
	// tenant arg is "" — Issue resolves the active tenant from the user's default
	// tenant / sole membership (AUTH-17).
	issued, err := s.deps.Sessions.Issue(ctx, *identity, "", auth.SessionMeta{
		UserAgent: r.UserAgent(),
		ClientIP:  s.clientIP(r),
	})
	if err != nil {
		// A user with ZERO tenant memberships cannot sign in: ErrNoMembership maps
		// to the SAME uniform 401 as a bad credential (no "no tenant" vs "bad
		// password" oracle — T-21-02-NOMEM), audited as Unauthorized for detection.
		if errors.Is(err, auth.ErrNoMembership) {
			s.deps.Logger.Printf("api: login: rejected user with no tenant membership")
			s.recordLoginAudit(ctx, "", req.Email, audit.ResultUnauthorized)
			s.failLogin(w)
			return
		}
		// Never embed/echo the session id; it is secret.
		s.deps.Logger.Printf("api: login: issue session failed")
		writeError(w, s.deps.Logger, http.StatusInternalServerError, "internal error")
		return
	}

	auth.SetSessionCookie(w, *issued, s.deps.CookieCfg)
	auth.SetCSRFCookie(w, *issued, s.deps.CookieCfg)

	// Resolve the role for the minimal response body (best-effort: a lookup miss
	// degrades to an empty role rather than failing an otherwise-successful login).
	role := ""
	if u, found, uerr := s.deps.Users.GetByID(ctx, identity.UserID); uerr == nil && found {
		role = u.Role
	}

	writeJSON(w, s.deps.Logger, http.StatusOK, loginResponse{
		User:      loginUserDTO{ID: identity.UserID, Email: identity.Email, Role: role},
		CSRFToken: issued.CSRFToken,
	})
	// Audit with an empty tenant: login is a GLOBAL-identity action now (no slug),
	// and the session's active tenant is internal to issuance. The actor is the
	// authenticated email. (Per-tenant attribution lives on the subsequent
	// tenant-scoped requests, which carry the active-tenant Principal.)
	s.recordLoginAudit(ctx, "", req.Email, audit.ResultOK)
}

// handleLogout revokes the current session and clears the cookies. It is
// session-authenticated (behind the dual middleware) and idempotent: a missing
// or already-revoked session still returns 204. It fails closed with 503 when
// the session plane is not wired.
func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !s.sessionPlaneReady() {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "session login is not enabled")
		return
	}

	p, ok := s.principal(w, r)
	if !ok {
		return
	}

	ctx := r.Context()
	// Revoke the server-side session named by the cookie (the authoritative kill).
	// A missing cookie is tolerated (idempotent logout); never log the id.
	if sessionID, hasCookie := auth.SessionIDFromRequest(r); hasCookie {
		if rerr := s.deps.Sessions.Revoke(ctx, sessionID); rerr != nil {
			// A revoke failure must not block the client-side logout; log opaquely
			// (never the id) and still clear the cookies + return 204.
			s.deps.Logger.Printf("api: logout: revoke failed (continuing)")
		}
	}

	auth.ClearSessionCookie(w, s.deps.CookieCfg)
	auth.ClearCSRFCookie(w, s.deps.CookieCfg)
	w.WriteHeader(http.StatusNoContent)
	s.recordAudit(ctx, p, "user.logout", p.User.ID, audit.ResultOK)
}

// handleCSRF returns the current session's csrf token so the SPA can prime its
// X-CSRF-Token header. For a PAT-authenticated caller (no session, Token != nil)
// it returns 200 with an EMPTY token — a PAT carries no CSRF requirement. It
// fails closed with 503 when the session plane is not wired.
func (s *server) handleCSRF(w http.ResponseWriter, r *http.Request) {
	if !s.sessionPlaneReady() {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "session login is not enabled")
		return
	}

	if _, ok := s.principal(w, r); !ok {
		return
	}

	// Re-read the session by cookie to return its current csrf token. A PAT caller
	// has no session cookie → empty token (PAT is CSRF-exempt). A session caller
	// whose cookie has gone invalid mid-request also degrades to empty rather than
	// 500.
	//
	// Use Peek, NOT Validate (WR-06): fetching the csrf token must NOT slide the
	// idle window. A SPA polling GET /auth/csrf would otherwise keep an idle session
	// alive indefinitely against the inactivity timeout — a token fetch is not real
	// authenticated activity. Peek runs the identical fail-closed validity check
	// without the Touch side effect. (The request already passed DualMiddleware,
	// which validated+touched on genuine activity.)
	token := ""
	if sessionID, hasCookie := auth.SessionIDFromRequest(r); hasCookie {
		if validated, verr := s.deps.Sessions.Peek(r.Context(), sessionID); verr == nil {
			token = validated.CSRFToken
		}
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, csrfResponse{CSRFToken: token})
}

// failLogin writes the single uniform 401 for EVERY login credential failure
// (unknown tenant, unknown user, wrong password). No Set-Cookie, identical body
// regardless of cause — no enumeration oracle.
func (s *server) failLogin(w http.ResponseWriter) {
	writeError(w, s.deps.Logger, http.StatusUnauthorized, "invalid credentials")
}

// prepareInvitePassword validates the set-password preconditions and returns the
// argon2id hash for an invitee's chosen password, WITHOUT persisting it — the
// persistence happens atomically with the status flip + token burn inside the
// invite redeem transaction (WR-01). It is called by handleAcceptInvite when the
// accept body carries a non-empty password.
//
// It is REJECTED cleanly when the configured IdentityProvider does not support
// password login (a future SSO build): a password is meaningless for an account
// that authenticates via SSO, so storing one would be a silent footgun
// (T-19-05-SSO). It is also rejected when no PasswordHasher is wired.
//
// PASSWORD RESET stays ADMIN-ONLY: there is no self-serve reset endpoint (see the
// PasswordHasher doc + routes()). This redemption and the operator CLI are the
// only set-password paths until email/SMTP exists.
//
// On any failure it writes the response and returns ok=false. The raw password is
// NEVER logged and NEVER placed in an error or the response body.
func (s *server) prepareInvitePassword(w http.ResponseWriter, password string) (hash string, ok bool) {
	// Reject a password under a non-password provider (SSO build): a password
	// cannot be silently stored for an account that authenticates elsewhere.
	if s.deps.Identity != nil && !s.deps.Identity.SupportsPasswordLogin() {
		writeError(w, s.deps.Logger, http.StatusConflict, "this server does not use password login; a password cannot be set")
		return "", false
	}
	// No hasher wired ⇒ the set-password capability is not available on this build.
	if s.deps.PasswordHasher == nil {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "setting a password is not enabled")
		return "", false
	}

	h, err := s.deps.PasswordHasher.Hash(password)
	if err != nil {
		// The hasher carries no plaintext in its error (provider discipline); log
		// opaquely (never the password) and fail closed.
		s.deps.Logger.Printf("api: invite accept: hash password failed")
		writeError(w, s.deps.Logger, http.StatusInternalServerError, "internal error")
		return "", false
	}
	return h, true
}

// recordLoginAudit records a user.login attempt FAIL-OPEN. A login has no
// authenticated principal yet, so it cannot use recordAudit — it builds the
// event directly with the sanitized SUBMITTED email as the actor. A nil audit
// service is a no-op; a Record error is logged opaquely and never aborts the
// login response. tenantID may be empty when the tenant did not resolve — the
// event is still recorded (with an empty tenant) for out-of-band detection. The
// password is NEVER part of the event.
func (s *server) recordLoginAudit(ctx context.Context, tenantID, email string, result audit.Result) {
	if s.deps.Audit == nil {
		return
	}
	// Clamp the audited email to the RFC 5321 maximum (IN-02). login is
	// unauthenticated, so an attacker could otherwise spray arbitrary long-email
	// attempts to grow the audit store one oversized row per try; sanitizeAuditText
	// strips control bytes but does not bound length. The clamp runs BEFORE
	// sanitize so the byte cap is on the raw submission.
	actor := sanitizeAuditText(clampEmailForAudit(email))
	ev := audit.Event{
		TenantID: tenantID,
		Plane:    audit.PlaneMgmt,
		Actor:    actor,
		Action:   "user.login",
		Resource: actor,
		Result:   result,
	}
	if err := s.deps.Audit.Record(ctx, ev); err != nil {
		s.deps.Logger.Printf("api: audit record failed (skipping): %v", err)
	}
}

// maxAuditEmailBytes is the RFC 5321 maximum length of an email address (local
// part 64 + "@" + domain 255). A submitted login email longer than this is not a
// real address; truncating it before auditing bounds the per-attempt audit-row
// size on the unauthenticated login path (IN-02).
const maxAuditEmailBytes = 320

// clampEmailForAudit truncates an over-long submitted email to maxAuditEmailBytes
// before it is recorded as an audit actor/resource. It clamps on a byte boundary
// (the audit store column is byte-bounded; a truncated multi-byte rune is
// harmless here because the value is forensic text, not a key).
func clampEmailForAudit(email string) string {
	if len(email) > maxAuditEmailBytes {
		return email[:maxAuditEmailBytes]
	}
	return email
}

// clientIP extracts a best-effort client IP for the session meta (forensics
// only — never used in a validity check). By DEFAULT it uses the immediate peer
// (RemoteAddr host) and IGNORES X-Forwarded-For, because any client can send a
// forged XFF directly to the gateway and poison the recorded client_ip — a
// spoofed value is actively misleading during the incident investigation where
// this field is the one time it matters (WR-05).
//
// X-Forwarded-For is honored ONLY when the operator has explicitly opted in via
// TrustProxyHeaders (set true in main.go from LETHE_TRUST_PROXY_HEADERS, mirroring
// the LETHE_REMOTE_USER_HEADER opt-in shape). That flag is the operator's
// assertion that the gateway sits behind a trusted ingress/proxy that rewrites
// XFF, so the left-most entry is the real client. The default is OFF, making the
// recorded provenance non-spoofable out of the box. It is informational and never
// part of an authorization decision regardless.
func (s *server) clientIP(r *http.Request) string {
	if s.deps.TrustProxyHeaders {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			// Left-most entry is the original client (the proxy appends to the right).
			if comma := strings.IndexByte(xff, ','); comma >= 0 {
				return strings.TrimSpace(xff[:comma])
			}
			return strings.TrimSpace(xff)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
