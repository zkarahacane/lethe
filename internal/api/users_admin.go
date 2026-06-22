// users_admin.go — the admin-only role-change + remove-from-org endpoints (BL-05).
//
// These back the user-detail screen's "Edit user / change role" controls (the
// design contract's §4 item 3 / §7 item 3). Both mirror the locked RBAC/audit/
// scoping discipline of the other mutating handlers:
// principal → requireAdmin → requireActiveTenant → loadUserScoped (cross-tenant
// 404) → guard → mutate → recordAudit fail-open.
//
//   - handlePatchUser (PATCH /api/v1/users/{id}) changes a user's role
//     (admin↔member). A LAST-ADMIN guard refuses to demote the only remaining
//     admin (409). Records user.role.changed.
//   - handleRemoveUser (DELETE /api/v1/users/{id}) removes a user from the org.
//     It refuses to remove the caller themselves (409) and refuses to remove the
//     last admin (409). The FK cascade drops the user's tokens + grants. Records
//     user.removed.
package api

import (
	"context"
	"net/http"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// RoleMember is the non-privileged role. RoleAdmin is defined in server.go.
const RoleMember = "member"

// updateUserRequest is the body for PATCH /api/v1/users/{id}. Only role is
// editable here; email/status are mutated by other flows (invite/accept). role
// is REQUIRED — a PATCH with no role is a 400, not a silent no-op.
type updateUserRequest struct {
	Role string `json:"role"`
}

// countActiveAdmins returns how many admins the ACTIVE tenant currently has,
// counted by PER-MEMBERSHIP role (TEN-05, T-22-02-ESC): a user who is admin in
// tenant A but member in tenant B counts toward A's admin total only. It is the
// basis of the per-tenant last-admin guard: a demotion or removal that would
// leave the org with zero admins is refused. It uses the membership-based member
// set (tenantMembers — whose each User.Role is the membership role), so the count
// is per-tenant rather than the legacy users.role. A nil membership plane falls
// back to Users.ListByTenant counting the legacy role (single-tenant build).
func (s *server) countActiveAdmins(ctx context.Context, tenantID string) (int, error) {
	users, err := s.tenantMembers(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range users {
		if users[i].Role == RoleAdmin {
			n++
		}
	}
	return n, nil
}

// handlePatchUser changes a user's role (admin↔member). Admin-only,
// suspension-gated, tenant-scoped (cross-tenant id → 404). The last-admin guard
// refuses to demote the only remaining admin with a 409 and a clear message.
func (s *server) handlePatchUser(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	target, ok := s.loadUserScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	var req updateUserRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Role != RoleAdmin && req.Role != RoleMember {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "role must be \"admin\" or \"member\"")
		return
	}

	// No-op promotion/demotion to the same role: succeed idempotently without a
	// store write or a spurious audit event.
	if target.Role == req.Role {
		writeJSON(w, s.deps.Logger, http.StatusOK, toUserDTO(target))
		return
	}

	// Last-admin guard: refuse to demote the only remaining admin. Counting only
	// matters when the target IS currently an admin being demoted to member.
	if target.Role == RoleAdmin && req.Role == RoleMember {
		admins, err := s.countActiveAdmins(r.Context(), p.Tenant.ID)
		if err != nil {
			s.fail(w, err)
			return
		}
		if admins <= 1 {
			writeError(w, s.deps.Logger, http.StatusConflict,
				"cannot demote the last admin; promote another member to admin first")
			return
		}
	}

	// The role lives on the MEMBERSHIP (user_tenants.role), not the legacy
	// users.role column (TEN-07). A role change is a membership UPSERT in the active
	// tenant — Memberships.Add re-roles the (target, active-tenant) pair, leaving the
	// target's other-tenant memberships untouched and the global identity unchanged.
	// NIL-MEMBERSHIPS FALLBACK: the legacy single-column Users.SetRole keeps the
	// single-tenant build working (the same optionality discipline as the rest of the
	// API).
	if s.deps.Memberships != nil {
		if _, err := s.deps.Memberships.Add(r.Context(), tenancy.Membership{
			UserID:   target.ID,
			TenantID: p.Tenant.ID,
			Role:     req.Role,
		}); err != nil {
			s.fail(w, err)
			return
		}
	} else {
		if err := s.deps.Users.SetRole(r.Context(), target.ID, req.Role); err != nil {
			s.fail(w, err)
			return
		}
	}
	target.Role = req.Role

	// Privilege change ⇒ rotate the target's sessions so the new role is enforced
	// immediately (a promotion must not silently widen an existing session, and a
	// demotion must actively KILL any session the operator believes is compromised
	// — the RevokeAllForUser contract, session.go:281). It is a Postgres write
	// (UPDATE revoked_at) that propagates to every stateless replica on its next
	// Validate, so HA is preserved (no in-memory session state). Best-effort and
	// fail-open like the audit hook: a revoke error is logged but does not abort an
	// already-committed role change. The session plane is OPTIONAL (PAT-only build),
	// so skip gracefully when Sessions is nil.
	if s.deps.Sessions != nil {
		if _, rerr := s.deps.Sessions.RevokeAllForUser(r.Context(), target.ID); rerr != nil {
			// Never log the session id (none is in scope here anyway); opaque note only.
			s.deps.Logger.Printf("api: role change: session rotation failed (continuing)")
		}
	}

	writeJSON(w, s.deps.Logger, http.StatusOK, toUserDTO(target))
	s.recordAudit(r.Context(), p, "user.role.changed", target.ID, audit.ResultOK)
}

// handleRemoveUser removes a member from the caller's ACTIVE tenant by DETACHING
// only the (target, active-tenant) membership (Phase 22, TEN-07). After Phase
// 20/21 a user is a GLOBAL identity that can belong to many tenants via
// user_tenants; "remove from org" must detach the membership in THIS tenant and
// leave the identity (and the target's other-tenant memberships) intact.
//
// Admin-only, suspension-gated, tenant-scoped (cross-tenant / non-member id → 404
// via loadUserScoped). Two guards: a caller cannot remove themselves (409), and
// the last admin MEMBERSHIP of the active tenant cannot be removed (409, per-tenant
// via countActiveAdmins). On detach:
//
//  1. The target's TENANT-SCOPED grants are revoked — every grant of the target on
//     a repo in the active tenant is deleted (Grants.ListByUser filtered to repos
//     whose TenantID == p.Tenant.ID via Repos.GetByID). Per-grant best-effort: a
//     single delete error is logged and skipped, never aborting the detach (the
//     stats per-user tolerance precedent). This removes the removed member's
//     data-plane access to this tenant's repos (T-22-07-LINGER).
//  2. Memberships.Remove(target, active-tenant) detaches the membership — the
//     authoritative access removal: loadUserScoped (22-01) then 404s the target in
//     this tenant immediately.
//
// The users row is NOT deleted and the identity's TOKENS are NOT touched: tokens
// are tenant-pinned (AUTH-20) and their git access is GATED BY GRANTS, so revoking
// the tenant-scoped grants already removes data-plane access; the global identity
// and its tokens persist for the user's OTHER memberships.
//
// NIL-MEMBERSHIPS FALLBACK: when the membership plane is not wired (single-tenant
// build), it falls back to the legacy whole-identity Users.Delete (the FK cascade
// drops the user's tokens + grants), documented — the same optionality discipline
// as the rest of the API. Records user.removed fail-open.
func (s *server) handleRemoveUser(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireActiveTenant(w, p) {
		return
	}
	target, ok := s.loadUserScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}

	// Self-removal guard: an admin must not lock themselves out mid-session.
	if target.ID == p.User.ID {
		writeError(w, s.deps.Logger, http.StatusConflict,
			"cannot remove yourself from the organization")
		return
	}

	// Per-tenant last-admin guard: removing the only admin MEMBERSHIP of the active
	// tenant would leave it adminless. countActiveAdmins is membership-based (22-01),
	// so admin-ness in another tenant does NOT exempt the guard (T-22-06-LASTADMIN).
	// Only relevant when the target is an admin OF THIS tenant (target.Role is the
	// active-tenant membership role stamped by loadUserScoped).
	if target.Role == RoleAdmin {
		admins, err := s.countActiveAdmins(r.Context(), p.Tenant.ID)
		if err != nil {
			s.fail(w, err)
			return
		}
		if admins <= 1 {
			writeError(w, s.deps.Logger, http.StatusConflict,
				"cannot remove the last admin; promote another member to admin first")
			return
		}
	}

	// NIL-MEMBERSHIPS FALLBACK (single-tenant build): the legacy whole-identity
	// delete; the DB FK cascade drops the user's tokens + grants.
	if s.deps.Memberships == nil {
		if err := s.deps.Users.Delete(r.Context(), target.ID); err != nil {
			s.fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		s.recordAudit(r.Context(), p, "user.removed", target.ID, audit.ResultOK)
		return
	}

	// Revoke the target's TENANT-SCOPED grants: only grants on repos in the active
	// tenant. Per-grant best-effort — a single delete failure is logged and skipped,
	// never aborting the membership detach (the authoritative access removal).
	grants, err := s.deps.Grants.ListByUser(r.Context(), target.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	for i := range grants {
		repo, found, rerr := s.deps.Repos.GetByID(r.Context(), grants[i].RepoID)
		if rerr != nil || !found {
			// A missing/erroring repo for a held grant is tolerated: skip it rather
			// than abort the detach (a stale grant must not block the removal).
			continue
		}
		if repo.TenantID != p.Tenant.ID {
			continue // a cross-tenant grant belongs to another tenant — leave it.
		}
		if derr := s.deps.Grants.Delete(r.Context(), grants[i].ID); derr != nil {
			s.deps.Logger.Printf("api: remove user: revoke tenant grant failed (continuing)")
		}
	}

	// Detach the (target, active-tenant) membership — the authoritative access
	// removal. The global identity and the target's other-tenant memberships survive.
	if err := s.deps.Memberships.Remove(r.Context(), target.ID, p.Tenant.ID); err != nil {
		s.fail(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
	s.recordAudit(r.Context(), p, "user.removed", target.ID, audit.ResultOK)
}
