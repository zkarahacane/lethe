// cookie.go — session cookie + CSRF double-submit helpers (Phase 19, Plan 03).
//
// These primitives move the SessionService's secrets (the opaque session id and
// the csrf token) across the browser ↔ console boundary. Plan 04 wires them into
// the login/logout handlers and the session middleware; no HTTP handler lives
// here.
//
// Cookie-flag rationale (load-bearing — do not relax without re-reading the
// threat model in 19-03-PLAN.md):
//
//   - SESSION cookie ("lethe_session") = the opaque session id, the bearer
//     credential. It is HttpOnly=true so a cross-site-scripting payload cannot
//     read it out of document.cookie and exfiltrate the session; Secure=true so
//     it never traverses plain HTTP; SameSite=Strict so the browser never
//     attaches it to a request originating from another site.
//
//   - SameSite=Strict is the safest choice for the console: it is served
//     same-origin on the management listener with no legitimate cross-site GET or
//     POST navigation into an authenticated view (no inbound deep-links from
//     third-party sites that must carry the session). Strict therefore costs
//     nothing in UX and removes the cookie from EVERY cross-site request, which
//     is itself a strong CSRF control. The double-submit token below is the
//     belt-and-suspenders second layer.
//
//   - CSRF cookie ("lethe_csrf") = the session's csrf token, DELIBERATELY
//     HttpOnly=FALSE so the SPA's JavaScript can read it and echo it back in the
//     X-CSRF-Token header — that read-and-echo IS the double-submit contract. It
//     is still Secure + SameSite=Strict. Exposing this token is safe: it is
//     useless to an attacker without the HttpOnly session cookie (which XSS
//     cannot read and which a cross-site request cannot carry), and an attacker
//     cannot forge the matching header on a cross-origin request.
//
//   - Secure=true is the SHIPPED DEFAULT because production terminates TLS at
//     ingress or at the gateway's own TLS listener (LETHE_TLS_CERT/KEY). A local
//     plain-HTTP dev environment uses the documented dev-only escape hatch
//     (CookieConfig.InsecureCookies) to flip Secure off; the default keeps it on.
//     This package NEVER reads the environment — main.go decides and passes the
//     config in (mirroring the api.Deps env-free discipline).
//
// SECURITY: the session id value is never written to a log or an error in any of
// these helpers. The cookie value carries it, but no diagnostic does.
package auth

import (
	"crypto/subtle"
	"net/http"
	"time"
)

// Cookie / header names. The session id rides in lethe_session; the double-
// submit csrf token rides in lethe_csrf (cookie) and X-CSRF-Token (request
// header).
const (
	sessionCookieName = "lethe_session"
	csrfCookieName    = "lethe_csrf"
	csrfHeaderName    = "X-CSRF-Token"
)

// CookieConfig holds the (intentionally tiny) cookie policy Plan 04's main.go
// passes in. The zero value is the SECURE production default: Secure stays on.
type CookieConfig struct {
	// InsecureCookies is a DEV-ONLY escape hatch: when true it drops the Secure
	// flag so cookies work over plain HTTP on localhost. It defaults to false, so
	// the shipped behaviour is always Secure. main.go is the only place that may
	// set it (e.g. behind an explicit LETHE_DEV_INSECURE_COOKIES opt-in); the auth
	// package never reads the environment itself. Setting this in production
	// re-opens the cookie to network interception — never do it behind TLS.
	InsecureCookies bool
}

// secure reports the effective Secure flag for this config: true unless the
// dev-only insecure override is explicitly enabled.
func (c CookieConfig) secure() bool { return !c.InsecureCookies }

// SetSessionCookie writes the opaque session-id cookie. It is HttpOnly + Secure
// (per config) + SameSite=Strict + Path=/, with MaxAge derived from the absolute
// expiry so the browser drops the cookie no later than the server-side hard
// ceiling. The value is the session id; it is set only as the cookie value and
// is never logged.
func SetSessionCookie(w http.ResponseWriter, issued IssuedSession, cfg CookieConfig) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    issued.ID,
		Path:     "/",
		MaxAge:   maxAgeUntil(issued.AbsoluteExpiresAt),
		HttpOnly: true,
		Secure:   cfg.secure(),
		SameSite: http.SameSiteStrictMode,
	})
}

// ClearSessionCookie emits the same-named, same-flagged session cookie with an
// empty value and MaxAge=-1 so the browser deletes it immediately (logout). The
// server-side Revoke is the authoritative kill; this just tidies the client.
func ClearSessionCookie(w http.ResponseWriter, cfg CookieConfig) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cfg.secure(),
		SameSite: http.SameSiteStrictMode,
	})
}

// SetCSRFCookie writes the double-submit csrf-token cookie. It is intentionally
// HttpOnly=FALSE (JS must read it to echo it in the X-CSRF-Token header) but
// still Secure (per config) + SameSite=Strict + Path=/, with the same MaxAge as
// the session cookie so the two expire together.
func SetCSRFCookie(w http.ResponseWriter, issued IssuedSession, cfg CookieConfig) {
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    issued.CSRFToken,
		Path:     "/",
		MaxAge:   maxAgeUntil(issued.AbsoluteExpiresAt),
		HttpOnly: false, // double-submit contract: the SPA reads and echoes this
		Secure:   cfg.secure(),
		SameSite: http.SameSiteStrictMode,
	})
}

// ClearCSRFCookie emits the same-named, same-flagged csrf cookie with an empty
// value and MaxAge=-1 (logout). It keeps HttpOnly=false to match the set shape.
func ClearCSRFCookie(w http.ResponseWriter, cfg CookieConfig) {
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: false,
		Secure:   cfg.secure(),
		SameSite: http.SameSiteStrictMode,
	})
}

// SessionIDFromRequest returns the opaque session id carried in the lethe_session
// cookie, and ok=false when the cookie is absent or empty. It is the read-side
// counterpart the login/logout/csrf handlers use to locate the current session
// without the api package needing the (unexported) cookie name. The returned id
// is secret material — callers must never log it.
func SessionIDFromRequest(r *http.Request) (id string, ok bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

// VerifyCSRF reports whether the request's X-CSRF-Token header matches the
// expected token from the validated session (the double-submit check). It uses
// crypto/subtle.ConstantTimeCompare so verification latency does not leak how
// many leading bytes matched. It returns false on a missing header, a mismatch,
// or an empty expected token (a missing server-side token must never be
// satisfiable). Plan 04's middleware calls this for unsafe (POST/PUT/PATCH/
// DELETE) session-authenticated requests only.
func VerifyCSRF(r *http.Request, expected string) bool {
	if expected == "" {
		return false
	}
	got := r.Header.Get(csrfHeaderName)
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// maxAgeUntil converts an absolute expiry instant into a positive cookie MaxAge
// (seconds from now). An already-past or zero expiry yields 0 (session cookie:
// drop on browser close) rather than a negative value, since a negative MaxAge
// means "delete now" — set helpers must never accidentally clear the cookie.
func maxAgeUntil(t time.Time) int {
	d := time.Until(t)
	if d <= 0 {
		return 0
	}
	return int(d.Seconds())
}
