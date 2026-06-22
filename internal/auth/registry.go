package auth

import (
	"context"
	"fmt"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// CredentialVerifier is the consumer-defined dependency the local-password
// provider needs to verify a password: resolve a GLOBAL email to a user
// (AUTH-16 — no tenant disambiguation), then fetch that user's stored password
// hash. It is intentionally minimal so the provider does not depend on pgx for
// its unit tests — a fake in-memory verifier is enough.
//
// GetByEmail is by EMAIL ALONE: authentication is now a global-identity lookup,
// safe because the phase-20 0009 collision guard makes email→one users row
// unambiguous. *tenancy.UserRepo does NOT satisfy this seam directly (its
// GetByEmail is tenant-scoped), so ProviderFromConfig wraps it in the thin
// globalCredentialVerifier adapter below, whose GetByEmail delegates to
// UserRepo.GetByEmailGlobal.
//
// GetPasswordHash's boolean reports USER-ROW existence, not hash presence:
//   - missing user      -> ("", false, nil)
//   - user, NULL hash   -> ("", true, nil)   (PAT-only / invited / future SSO)
//   - user, has a hash  -> (hash, true, nil)
//
// The provider treats every absent-user / NULL-hash / wrong-password case as
// ErrInvalidCredentials, so the boolean is used only to drive the dummy-verify
// timing-equalization path — never to distinguish the failure to the caller.
type CredentialVerifier interface {
	GetByEmail(ctx context.Context, email string) (*tenancy.User, bool, error)
	GetPasswordHash(ctx context.Context, id string) (string, bool, error)
}

// userGlobalLookup is the tenancy-side surface the globalCredentialVerifier
// adapter needs: the global email lookup plus the password-hash read. It is
// satisfied STRUCTURALLY by *tenancy.UserRepo, so internal/auth never imports
// tenancy concretely beyond the User type — and main.go can hand the adapter a
// bare *tenancy.UserRepo with no extra wiring.
type userGlobalLookup interface {
	GetByEmailGlobal(ctx context.Context, email string) (*tenancy.User, bool, error)
	GetPasswordHash(ctx context.Context, id string) (string, bool, error)
}

// globalCredentialVerifier adapts a tenancy user store (a *tenancy.UserRepo) to
// the CredentialVerifier seam: GetByEmail delegates to the GLOBAL, email-only
// lookup (GetByEmailGlobal) so the local-password provider authenticates a global
// identity, while GetPasswordHash passes through unchanged. This keeps
// *tenancy.UserRepo satisfying the seam via one tiny wrapper rather than changing
// the repo's tenant-scoped GetByEmail (still used by PAT/legacy/member paths).
type globalCredentialVerifier struct{ users userGlobalLookup }

// NewGlobalCredentialVerifier wraps a tenancy user store as a CredentialVerifier
// whose email lookup is global (AUTH-16). main.go uses it to feed the
// local-password provider.
func NewGlobalCredentialVerifier(users userGlobalLookup) CredentialVerifier {
	return globalCredentialVerifier{users: users}
}

func (g globalCredentialVerifier) GetByEmail(ctx context.Context, email string) (*tenancy.User, bool, error) {
	return g.users.GetByEmailGlobal(ctx, email)
}

func (g globalCredentialVerifier) GetPasswordHash(ctx context.Context, id string) (string, bool, error) {
	return g.users.GetPasswordHash(ctx, id)
}

// Compile-time assurance *tenancy.UserRepo satisfies the adapter's tenancy-side
// surface (the global lookup + the hash read), so the wiring in main.go is
// type-checked here rather than failing only at the call site.
var _ userGlobalLookup = (*tenancy.UserRepo)(nil)

// Provider name constants. These are the values LETHE_AUTH_PROVIDER may carry.
const (
	// ProviderLocalPassword is the ONLY provider shipped in this OSS edition.
	ProviderLocalPassword = "local-password"
	// ProviderOIDC / ProviderLDAP are RECOGNIZED (so the console SSO hook and the
	// operator config validation know the names are valid) but NOT implemented —
	// they are enterprise providers. ProviderFromConfig returns a precise
	// "not built in this edition" error for them; ZERO OIDC/LDAP code is shipped.
	ProviderOIDC = "oidc"
	ProviderLDAP = "ldap"
)

// ProviderFromConfig selects the IdentityProvider named by the config string
// (LETHE_AUTH_PROVIDER), defaulting to the local-password provider.
//
// Dispatch:
//   - "" or "local-password" -> the LocalPasswordProvider (the default).
//   - "oidc" / "ldap"        -> a CLEAR error naming it an enterprise provider
//     not built in this edition. The name is RECOGNIZED (the registry knows it
//     is valid) but no stub claims to implement it.
//   - anything else          -> an "unknown auth provider" error.
//
// The registry NEVER constructs an OIDC/LDAP provider — those names exist only
// to produce the precise not-built error, so an operator who sets
// LETHE_AUTH_PROVIDER=oidc gets an actionable message rather than a silent
// fallback to local-password (which would be a security surprise) or an opaque
// "unknown provider".
func ProviderFromConfig(name string, v CredentialVerifier, params Argon2Params) (IdentityProvider, error) {
	switch name {
	case "", ProviderLocalPassword:
		return NewLocalPasswordProvider(v, params), nil
	case ProviderOIDC, ProviderLDAP:
		return nil, fmt.Errorf("auth: provider %q is an enterprise provider not built in this edition", name)
	default:
		return nil, fmt.Errorf("auth: unknown auth provider %q", name)
	}
}
