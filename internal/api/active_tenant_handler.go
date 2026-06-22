// active_tenant_handler.go — the in-app tenant switch endpoint (Phase 21, Plan
// 02; AUTH-19 / TEN-04).
//
// POST /api/v1/me/active-tenant {tenant_id} switches the CURRENT session's active
// tenant to a tenant the caller is a member of, WITHOUT re-authenticating, then
// returns the refreshed /me whose active_tenant_id is the new tenant. After the
// switch the session row is mutated, so every subsequent management request on
// the same session is scoped to the new tenant by the middleware's per-request
// active-tenant Principal resolution (TEN-04).
//
// Fail-closed contract (the threat register T-21-07..T-21-12):
//
//   - CSRF (T-21-07): the route is registered on the session-authed INNER mux, so
//     DualMiddleware's VerifyCSRF runs on this unsafe POST BEFORE the handler —
//     a missing/wrong X-CSRF-Token is a 403 and the handler never runs. CSRF is
//     NOT re-implemented here; it is inherited from the middleware.
//   - PAT refusal (T-21-09): a PAT carries no session to switch, so a non-session
//     principal is refused with 403 and audited — a PAT can NEVER switch tenants
//     (AUTH-20).
//   - Membership check (T-21-08 / T-21-11): the user must be a member of the
//     target tenant; a non-member tenant_id is refused with 404 (the established
//     cross-tenant no-oracle status, same as loadUserScoped) and the active tenant
//     is NOT mutated.
//   - Audit (T-21-12): both the successful switch and every refusal are recorded
//     server-side (action user.switch_tenant, resource = tenant id).
//
// SECURITY: the session id is read via auth.SessionIDFromRequest and is never
// logged. The tenant id is attacker-controlled input; it is validated against the
// caller's memberships before any mutation.
package api

import (
	"net/http"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
)

// switchActiveTenantRequest is the body for POST /api/v1/me/active-tenant. Only
// the target tenant id is supplied; everything else (the user, the session) comes
// from the authenticated request.
type switchActiveTenantRequest struct {
	TenantID string `json:"tenant_id"`
}

// handleSwitchActiveTenant switches the current session's active tenant (AUTH-19 /
// TEN-04). It is session-authed + CSRF-protected (the inner mux + DualMiddleware),
// membership-checked, PAT-refused, and audited; on success it returns the
// refreshed /me with active_tenant_id == the new tenant.
func (s *server) handleSwitchActiveTenant(w http.ResponseWriter, r *http.Request) {
	// (1) Authenticated principal (fail closed: 401 when absent).
	p, ok := s.principal(w, r)
	if !ok {
		return
	}

	// The membership plane backs the membership check; without it the switch
	// cannot be authorized, so fail cleanly with 503 (the optional-seam contract,
	// like the mapping/audit planes) rather than mutating un-checked.
	if s.deps.Memberships == nil || s.deps.Sessions == nil {
		writeError(w, s.deps.Logger, http.StatusServiceUnavailable, "tenant switching is not enabled")
		return
	}

	// (2) Fail closed for a PAT caller (AUTH-20 / T-21-09): a PAT carries no
	// session to switch, so a machine credential can NEVER move tenants. A
	// session-authed request has SessionAuth == true and Token == nil; a PAT has
	// the inverse. Refuse 403 and audit the attempt.
	if !p.SessionAuth || p.Token != nil {
		s.recordAudit(r.Context(), p, "user.switch_tenant", "", audit.ResultDenied)
		writeError(w, s.deps.Logger, http.StatusForbidden, "a personal access token cannot switch tenants")
		return
	}

	// (3) Decode the target tenant id; empty is a 400 (malformed request).
	var req switchActiveTenantRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.TenantID == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "tenant_id is required")
		return
	}

	ctx := r.Context()

	// (4) Membership check BEFORE any mutation (T-21-08 / T-21-11). A tenant the
	// caller is NOT a member of returns 404 — the established cross-tenant no-oracle
	// status (same as loadUserScoped), so the refusal does not confirm the tenant
	// exists. A backend error is a 5xx via fail (never an oracle). Audit the
	// refusal; the active tenant is NOT changed.
	role, member, err := s.deps.Memberships.GetRole(ctx, p.User.ID, req.TenantID)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !member {
		s.recordAudit(ctx, p, "user.switch_tenant", req.TenantID, audit.ResultDenied)
		s.notFound(w)
		return
	}
	_ = role // the membership role is reflected in the refreshed-identity body via buildMe.

	// (5) Read the session id from the cookie (fail closed: a session principal
	// always has the cookie, but defend against its absence with a 403). The id is
	// secret — never log it.
	sessionID, hasCookie := auth.SessionIDFromRequest(r)
	if !hasCookie {
		s.recordAudit(ctx, p, "user.switch_tenant", req.TenantID, audit.ResultDenied)
		writeError(w, s.deps.Logger, http.StatusForbidden, "no session to switch")
		return
	}

	// (6) Persist the new active tenant. The membership check above is the
	// authorization; SetActiveTenant is a pure persistence primitive.
	if err := s.deps.Sessions.SetActiveTenant(ctx, sessionID, req.TenantID); err != nil {
		s.fail(w, err)
		return
	}
	s.recordAudit(ctx, p, "user.switch_tenant", req.TenantID, audit.ResultOK)

	// (7) Return the refreshed /me. The change is now PERSISTED: this response's
	// active_tenant_id (and the role buildMe stamps for it) reflect the NEW active
	// tenant. The per-request Principal is not re-derived here, but the NEXT
	// request's middleware resolves the new active tenant from the mutated session
	// row, scoping subsequent requests to it (TEN-04; proven by the follow-up /me
	// in the test).
	dto, ok := s.buildMe(w, r, p, req.TenantID)
	if !ok {
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, dto)
}
