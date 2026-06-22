// authz.go implements Phase 12 RBAC: per-repo grant enforcement on the
// multi-tenant routing path. It is active ONLY when a GrantChecker is wired via
// WithGrantChecker; otherwise routeTenant skips authorization entirely and the
// gateway behaves exactly as the pre-RBAC build (both the single-tenant repoMap
// path and the resolver-without-checker path are unchanged).
//
// Enforcement runs AFTER the repo is resolved (so tenantID + repoID are known)
// and the operation kind (clone vs push) is determined, but BEFORE dispatching
// to the read/push seams. The policy is fail-closed at every branch — the
// absence of a grant, a missing principal, a cross-tenant principal, and an
// infrastructure failure all DENY; nothing falls open.
package gateway

import (
	"context"
	"net/http"

	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// GrantChecker reports the permission a user holds on a repository. It is the
// consumer-defined seam between the gateway authorization layer and the
// tenancy data store; *tenancy.GrantRepo satisfies it structurally.
//
// The boolean is false when no grant exists for the (user, repo) pair — the
// fail-closed contract: the absence of a grant means "no access", never
// "default allow". A non-nil error indicates an infrastructure failure (e.g.
// the database is unreachable) and is treated conservatively as a denial.
type GrantChecker interface {
	Check(ctx context.Context, userID, repoID string) (tenancy.Permission, bool, error)
}

const (
	// forbiddenBody is the fixed 403 response body. It deliberately reveals
	// nothing about whether the repository exists or which permission is
	// missing, beyond what the cross-tenant rule already enforces.
	forbiddenBody = "forbidden"
	// unauthorizedBody is the fixed 401 response body.
	unauthorizedBody = "unauthorized"
)

// authzResult is the outcome of an authorization decision. When ok is false the
// caller must write the carried HTTP status and stop processing the request.
type authzResult struct {
	ok     bool
	status int
}

// authorize evaluates whether the authenticated principal may perform the
// requested git operation on the resolved repository. isPush selects the
// required permission: a push requires write, a clone requires read-or-write.
// It is invoked only when a GrantChecker is configured.
//
// Policy (fail-closed at every branch):
//   - No principal in context           -> 401 (defense-in-depth; the auth
//     middleware normally enforces this upstream in Phase 13).
//   - principal.Tenant.ID != tenantID   -> 404 (cross-tenant: do not reveal
//     another tenant's repository existence).
//   - GrantChecker infra error          -> 502 (conservative deny; never
//     fall open).
//   - No grant (found == false)         -> 403.
//   - push with read-only grant         -> 403 (write required).
//   - clone with read or write grant    -> allowed (write implies read).
//   - push with write grant             -> allowed.
func (h *ReadHandler) authorize(ctx context.Context, isPush bool, tenantID, repoID string) authzResult {
	principal, ok := auth.FromContext(ctx)
	if !ok || principal == nil || principal.User == nil || principal.Tenant == nil {
		return authzResult{ok: false, status: http.StatusUnauthorized}
	}

	// Cross-tenant guard: the authenticated tenant must own the repository.
	// Respond 404 so another tenant's repo existence is not revealed.
	if principal.Tenant.ID != tenantID {
		h.logAuthz("cross-tenant-denied", principal.User.ID, repoID)
		return authzResult{ok: false, status: http.StatusNotFound}
	}

	perm, found, err := h.grants.Check(ctx, principal.User.ID, repoID)
	if err != nil {
		// Fail closed on infrastructure errors: deny rather than fall open.
		h.logAuthz("grant-check-error", principal.User.ID, repoID)
		return authzResult{ok: false, status: http.StatusBadGateway}
	}
	if !found {
		h.logAuthz("no-grant", principal.User.ID, repoID)
		return authzResult{ok: false, status: http.StatusForbidden}
	}

	if !permits(perm, isPush) {
		h.logAuthz("insufficient-permission", principal.User.ID, repoID)
		return authzResult{ok: false, status: http.StatusForbidden}
	}

	return authzResult{ok: true}
}

// permits encodes the permission policy: write implies read, so a write grant
// authorizes both clone and push, while a read grant authorizes only clone
// (read). This policy lives in the gateway, not in the DB.
func permits(perm tenancy.Permission, isPush bool) bool {
	if isPush {
		return perm == tenancy.PermissionWrite
	}
	return perm == tenancy.PermissionRead || perm == tenancy.PermissionWrite
}

// writeAuthzDenial writes the HTTP response for a denied authorization result.
// The 403/401 bodies are fixed short strings; other statuses use standard text.
func writeAuthzDenial(w http.ResponseWriter, res authzResult) {
	switch res.status {
	case http.StatusForbidden:
		http.Error(w, forbiddenBody, http.StatusForbidden)
	case http.StatusUnauthorized:
		http.Error(w, unauthorizedBody, http.StatusUnauthorized)
	default:
		http.Error(w, http.StatusText(res.status), res.status)
	}
}

// logAuthz emits an opaque authorization-decision log line. It never logs the
// token secret; only an opaque reason plus the user and repository IDs.
func (h *ReadHandler) logAuthz(reason, userID, repoID string) {
	if h.logger == nil {
		return
	}
	h.logger.Printf("gateway: authz %s user=%s repo=%s", reason, userID, repoID)
}
