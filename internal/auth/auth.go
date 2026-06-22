// Package auth provides PAT-based authentication for the Lethe gateway.
//
// It validates a Personal Access Token (PAT) presented on EITHER HTTP Basic
// auth (the form git clients use) or an Authorization Bearer/token header,
// resolves it to the owning user and tenant via a consumer-defined
// TokenResolver, enforces expiry against an injectable clock, and propagates
// the authenticated Principal downstream through the request context.
//
// Security invariants (load-bearing):
//   - The raw token and its SHA-256 hash are NEVER written to any log, error,
//     or HTTP response. Rejections carry only an opaque, non-secret reason.
//   - 401 responses are indistinguishable between "missing", "unknown", and
//     "expired" credentials (no oracle): same status, same generic body. The
//     distinction exists only in the optional internal log reason.
//   - Token verification relies on tenancy.HashToken (fast SHA-256) plus an
//     indexed equality lookup; tenancy.VerifyToken is not needed here because
//     FindByHash already matches on the stored hash.
//
// This package is route-agnostic: the same Middleware guards both clone and
// push. Wiring it into the gateway is a separate integration step.
package auth

import (
	"context"
	"time"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// TokenResolver is the consumer-defined dependency the middleware needs to
// authenticate a PAT. It is intentionally minimal: resolve a hash to its
// (token, user, tenant), and best-effort stamp last-used. *tenancy.TokenRepo
// satisfies this interface structurally, so auth does not depend on pgx for its
// unit tests — a fake in-memory resolver is enough.
type TokenResolver interface {
	// FindByHash resolves a token hash to (token, user, tenant). It returns
	// (nil, nil, nil, nil) when no token matches the hash (treat as
	// unauthenticated). Expiry is NOT enforced here — the caller applies its own
	// clock via (*tenancy.Token).Expired.
	FindByHash(ctx context.Context, hash string) (*tenancy.Token, *tenancy.User, *tenancy.Tenant, error)
	// TouchLastUsed best-effort stamps last_used_at for a token id. A failure
	// must never block an otherwise-authenticated request.
	TouchLastUsed(ctx context.Context, id string, now time.Time) error
}

// Principal is the authenticated identity attached to a request after the
// middleware accepts a credential. It bundles the (optional) matched token with
// the owning user and tenant so downstream handlers can scope work to the tenant
// without a second lookup.
//
// Origin: a PAT-authenticated request carries a non-nil Token and SessionAuth ==
// false; a session-cookie-authenticated request (DualMiddleware, Plan 04) carries
// Token == nil and SessionAuth == true. Authorization is role-based on User.Role
// and tenant-scoped on Tenant for BOTH origins — the origin marker exists so a
// handler/audit can distinguish a human session from a machine PAT, NOT to grant
// either origin powers the other lacks. A session principal is NOT handed PAT
// scopes (it has no Token), and a PAT principal is NOT given session-only powers.
type Principal struct {
	Token  *tenancy.Token
	User   *tenancy.User
	Tenant *tenancy.Tenant
	// SessionAuth is true when this principal was authenticated by a console
	// session cookie (DualMiddleware) rather than a PAT. It is purely an origin
	// marker; it never widens authorization, which stays role+tenant based.
	SessionAuth bool
}

// principalKey is an unexported context key type, preventing collisions with
// any other package's context values.
type principalKey struct{}

// NewContext returns a copy of ctx carrying p. Used by the middleware after a
// successful authentication; exported so tests (and downstream code) can
// construct an authenticated context directly.
func NewContext(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// FromContext returns the Principal previously stored by NewContext, and whether
// one was present. ok is false (and the Principal nil) on an unauthenticated
// context.
func FromContext(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(*Principal)
	return p, ok
}
