package auth

import (
	"net/http"
	"strings"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// extractToken pulls a candidate PAT from an inbound request, returning the raw
// token and ok=true when one is present. It is NON-authenticating: it only
// locates a token-SHAPED value (via tenancy.LooksLikeToken); the caller must
// hash and look it up to authenticate.
//
// Two transports are supported, in priority order:
//
//  1. HTTP Basic auth — what git uses. A PAT may arrive in the password field
//     (any/empty username, the common `git clone https://x:<token>@host` and
//     credential-helper form) OR in the username field (`https://<token>@host`,
//     empty password). We prefer the password if it looks like a token, then
//     fall back to the username.
//
//  2. Authorization: Bearer <token> / token <token> — for programmatic API
//     clients. The scheme is matched case-insensitively.
//
// Returns ("", false) when no token-shaped credential is present.
func extractToken(r *http.Request) (raw string, ok bool) {
	if user, pass, hasBasic := r.BasicAuth(); hasBasic {
		if tenancy.LooksLikeToken(pass) {
			return pass, true
		}
		if tenancy.LooksLikeToken(user) {
			return user, true
		}
		// Basic credentials present but neither field is token-shaped: fall
		// through to the Authorization header check below (a non-Basic scheme
		// could not have been parsed as Basic anyway, but be defensive).
	}

	const authHeader = "Authorization"
	h := strings.TrimSpace(r.Header.Get(authHeader))
	if h == "" {
		return "", false
	}
	scheme, value, found := strings.Cut(h, " ")
	if !found {
		return "", false
	}
	switch strings.ToLower(scheme) {
	case "bearer", "token":
		candidate := strings.TrimSpace(value)
		if tenancy.LooksLikeToken(candidate) {
			return candidate, true
		}
	}
	return "", false
}
