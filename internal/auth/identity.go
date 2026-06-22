package auth

import (
	"context"
	"errors"
)

// ErrInvalidCredentials is the SINGLE sentinel an IdentityProvider returns for
// EVERY authentication failure that is attributable to the supplied credentials
// — "no such user", "user has no local password", and "wrong password" all map
// to it. Callers MUST compare with errors.Is and MUST NOT distinguish the
// underlying cause: doing so would build a user-enumeration oracle (an attacker
// who can tell "unknown email" from "wrong password" can probe which accounts
// exist). A backend failure (DB unavailable, etc.) is a DIFFERENT, wrapped error
// — it is operationally distinct and never collapsed into this sentinel.
var ErrInvalidCredentials = errors.New("auth: invalid credentials")

// Identity is the minimal, non-secret result of a successful authentication: the
// resolved user id and email. It carries NO password, NO hash, and NO session —
// minting a session from an Identity is the session service's job (Plan 03), not
// the provider's. Keeping the provider's output to a bare identity is what makes
// the seam reusable: a future OIDC/LDAP provider returns the same Identity and
// the session-issuance path is unchanged.
type Identity struct {
	// UserID is the management-plane user primary key (tenancy.User.ID).
	UserID string
	// Email is the authenticated email (tenant-scoped unique).
	Email string
}

// IdentityProvider is the consumer-defined seam that verifies a human's
// credentials and returns their Identity. internal/auth IS the consumer here —
// the session/login layer (Plan 03/04) calls Authenticate, then mints a session
// from the returned Identity. The local-password provider is the ONLY OSS
// implementation; OIDC/LDAP are enterprise providers that drop in behind this
// SAME interface WITHOUT touching session issuance.
//
// Contract:
//   - Authenticate is by GLOBAL email (AUTH-16): there is NO tenant parameter —
//     a human is one global identity resolved by email alone. This is safe because
//     the phase-20 0009 collision guard makes email→one users row unambiguous. The
//     session's ACTIVE tenant is resolved later, at issuance (SessionService.Issue),
//     NOT here. A future OIDC/LDAP provider likewise returns a global Identity.
//   - Authenticate MUST return an error satisfying errors.Is(err,
//     ErrInvalidCredentials) for BOTH "no such user" and "wrong password" so a
//     caller cannot build a user-enumeration oracle. Implementations MUST run a
//     constant-time-ish verification path regardless of whether the user/hash is
//     present (the local provider runs a dummy argon2id verify when the user or
//     hash is absent — see provider_local.go) so absence does not short-circuit
//     timing.
//   - A backend failure (store unavailable) is returned as a wrapped error that
//     does NOT satisfy errors.Is(err, ErrInvalidCredentials).
//   - On success Authenticate returns a non-nil *Identity and a nil error.
//   - The password is NEVER logged and NEVER embedded in an error.
type IdentityProvider interface {
	// Name returns the provider's config name (e.g. "local-password"). It is the
	// same string LETHE_AUTH_PROVIDER selects and ProviderFromConfig dispatches on.
	Name() string

	// SupportsPasswordLogin reports whether the console should render the
	// username/password form. true for local-password; a future non-password
	// provider returns false, flipping the console sign-in page to a neutral
	// password-sign-in-disabled notice (no SSO UI ships; owner decision 2026-06-12).
	SupportsPasswordLogin() bool

	// Authenticate verifies (email, password) GLOBALLY (no tenant — AUTH-16) and
	// returns the resolved Identity on success. On any credential failure it
	// returns ErrInvalidCredentials (via errors.Is); on a backend failure it
	// returns a wrapped error. It MUST NOT mint a session — that is the session
	// service's responsibility (Plan 03) — and it does NOT resolve the active
	// tenant; that happens at issuance.
	Authenticate(ctx context.Context, email, password string) (*Identity, error)
}
