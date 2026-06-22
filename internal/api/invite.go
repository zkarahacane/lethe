// invite.go — the invite + accept endpoints (D-13/D-14).
//
// There is no SMTP (single-binary, no runtime deps): an invite is a pending
// users row plus a server-minted invite token the admin copies out-of-band — the
// exact "shown-once copy-to-continue" pattern the PAT create flow uses. The raw
// token is returned ONCE in the create body and is NEVER persisted raw, never
// re-serialized into any list/detail DTO, and never logged (T-16-09 / MGMT-05).
//
//   - handleInvite (admin, suspension-gated): creates User{Status:"pending"} in
//     the caller's tenant, mints a one-time invite token (only its hash is
//     stored, bound to the new user), returns {userDTO, invite_token} once, and
//     records user.invited fail-open.
//   - handleAcceptInvite (authenticated): redeems the raw invite token by hash,
//     confirms it belongs to the caller's tenant (cross-tenant -> 404), flips the
//     user pending -> active (idempotent), BURNS the token (single-use), and
//     records EXACTLY user.invite.accepted (SC#5) fail-open.
package api

import (
	"net/http"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// inviteRequest is the body for POST /api/v1/users/invite. tenant_id is implied
// (always the caller's tenant). role defaults to member; only admin/member are
// accepted (mirrors createUserRequest validation).
type inviteRequest struct {
	Email string `json:"email"`
	Role  string `json:"role,omitempty"`
}

// createInviteResponse extends userDTO with the one-time invite token. The raw
// token is returned exactly once at creation (mirror createTokenResponse); the
// embedded userDTO carries status:"pending" and NO secret. invite_token is the
// ONLY place a raw token ever appears on the wire for this flow.
type createInviteResponse struct {
	userDTO
	InviteToken string `json:"invite_token"`
}

// acceptInviteRequest is the body for POST /api/v1/invites/accept: the raw invite
// token the recipient received out-of-band, plus an OPTIONAL password.
//
// When Password is non-empty (and the provider supports password login), the
// SAME single redeem sets the invitee's argon2id hash before flipping the user
// active and burning the one-time token — so an invitee can set their own console
// password by redeeming the shown-once invite token, with NO SMTP (Phase 19 Plan
// 05). When Password is empty, the accept behaves EXACTLY as Phase 16 (PAT-only
// acceptance). Password is request-only: it is never serialized back and never
// logged.
type acceptInviteRequest struct {
	Token    string `json:"token"`
	Password string `json:"password,omitempty"`
}

// handleInvite creates a pending user + one-time invite token. Admin-only and
// suspension-gated (a suspended org cannot invite). The hash is stored bound to
// the new user; the raw token is returned once.
func (s *server) handleInvite(w http.ResponseWriter, r *http.Request) {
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
	var req inviteRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Email == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "email is required")
		return
	}
	if req.Role != "" && req.Role != RoleAdmin && req.Role != "member" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "role must be \"admin\" or \"member\"")
		return
	}
	ctx := r.Context()

	// Resolve-or-create the global identity, then attach a pending-intent membership
	// (Phase 22, TEN-06). Like handleCreateUser: a KNOWN email attaches to the
	// existing identity (no second users row), an UNKNOWN email creates a new global
	// user (legacy tenant_id + default_tenant_id = active tenant, status pending). A
	// known email that is ALREADY a member of the inviting tenant is a 409.
	//
	// NIL-MEMBERSHIPS FALLBACK (single-tenant build): the legacy single-row pending
	// create, unchanged.
	var created *tenancy.User
	if s.deps.Memberships == nil {
		var cerr error
		created, cerr = s.deps.Users.Create(ctx, tenancy.User{
			TenantID: p.Tenant.ID, // always scoped to caller tenant
			Email:    req.Email,
			Role:     req.Role,
			Status:   "pending", // invited, not yet active (D-13)
		})
		if cerr != nil {
			s.fail(w, cerr) // 409 on duplicate email
			return
		}
	} else {
		existing, found, gerr := s.deps.Users.GetByEmailGlobal(ctx, req.Email)
		if gerr != nil {
			s.fail(w, gerr)
			return
		}
		if found {
			if _, member, rerr := s.deps.Memberships.GetRole(ctx, existing.ID, p.Tenant.ID); rerr != nil {
				s.fail(w, rerr)
				return
			} else if member {
				writeError(w, s.deps.Logger, http.StatusConflict,
					"user is already a member of this organization")
				return
			}
			created = existing
		} else {
			newUser, cerr := s.deps.Users.Create(ctx, tenancy.User{
				TenantID:        p.Tenant.ID,
				Email:           req.Email,
				Role:            req.Role,
				Status:          "pending", // invited, not yet active (D-13)
				DefaultTenantID: p.Tenant.ID,
			})
			if cerr != nil {
				s.fail(w, cerr)
				return
			}
			created = newUser
		}
		// Attach the membership in the inviting tenant with the requested role
		// (the role lives on the membership).
		if _, aerr := s.deps.Memberships.Add(ctx, tenancy.Membership{
			UserID:   created.ID,
			TenantID: p.Tenant.ID,
			Role:     req.Role,
		}); aerr != nil {
			s.fail(w, aerr)
			return
		}
	}

	// Mint the one-time invite token; store only its hash, bound to the new user.
	raw, err := tenancy.GenerateToken()
	if err != nil {
		s.deps.Logger.Printf("api: generate invite token failed") // never log the secret
		writeError(w, s.deps.Logger, http.StatusInternalServerError, "internal error")
		return
	}
	if _, err := s.deps.Tokens.Create(ctx, tenancy.Token{
		UserID:    created.ID,
		TokenHash: tenancy.HashToken(raw),
		Name:      "invite",
	}); err != nil {
		s.fail(w, err)
		return
	}

	// The response reflects the invited identity at the requested membership role
	// (on a COPY so the shared store is never mutated). Status is pending until the
	// recipient redeems.
	resp := *created
	if req.Role != "" {
		resp.Role = req.Role
	}
	resp.Status = "pending"
	writeJSON(w, s.deps.Logger, http.StatusCreated, createInviteResponse{
		userDTO:     toUserDTO(&resp),
		InviteToken: raw,
	})
	s.recordAudit(ctx, p, "user.invited", created.ID, audit.ResultOK)
}

// handleAcceptInvite redeems an invite token. It is authenticated (the recipient
// signs in with a bootstrap PAT and the locked auth wrapper applies), then
// resolves the raw INVITE token by hash, confirms it belongs to the caller's
// tenant (cross-tenant -> 404), flips the invited user pending -> active
// (idempotent), burns the invite token (single-use), and records EXACTLY
// user.invite.accepted (SC#5). The raw token is never logged or re-serialized.
func (s *server) handleAcceptInvite(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var req acceptInviteRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Token == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "token is required")
		return
	}

	// Resolve the invite token by hash (the raw value never touches the store).
	tok, user, tenant, err := s.deps.Tokens.FindByHash(r.Context(), tenancy.HashToken(req.Token))
	if err != nil {
		s.fail(w, err)
		return
	}
	// Unknown token, or its user/tenant could not be resolved -> 404 (a burned or
	// bogus token is indistinguishable; existence is never revealed).
	if tok == nil || user == nil || tenant == nil {
		s.notFound(w)
		return
	}
	// Cross-tenant redeem is a 404 (the same not-found discipline as every other
	// scoped lookup — a token from another org must not be acceptable here).
	if tenant.ID != p.Tenant.ID {
		s.notFound(w)
		return
	}

	// Optional set-password (Phase 19 Plan 05): when the accept body carries a
	// password, HASH it first (validating the SSO/hasher preconditions), so a
	// hash/SSO failure aborts the redeem WITHOUT consuming the one-time token (the
	// invitee can retry). The hash is only PERSISTED inside the atomic redeem below
	// — "hash before burn" is preserved inside the transaction. When empty, no hash
	// is set (PAT-only acceptance, unchanged from Phase 16). The raw password is
	// never logged.
	var passwordHash *string
	setPassword := req.Password != ""
	if setPassword {
		h, ok := s.prepareInvitePassword(w, req.Password)
		if !ok {
			return
		}
		passwordHash = &h
	}

	// Atomic redeem (WR-01): set hash (when non-nil) + flip pending->active + burn
	// the single-use token, all in ONE transaction so a partial failure can never
	// leave the token consumed without the rest of the redeem (or the user active
	// with a half-applied state). A nil InviteRedeem falls back to the legacy
	// non-transactional sequence so a build that does not wire it still works.
	if s.deps.InviteRedeem != nil {
		if err := s.deps.InviteRedeem.RedeemInvite(r.Context(), user.ID, passwordHash, tok.ID); err != nil {
			s.fail(w, err)
			return
		}
	} else {
		// Legacy fallback (no atomic redeemer wired): keep hash-before-burn ordering.
		if passwordHash != nil {
			if err := s.deps.Users.SetPasswordHash(r.Context(), user.ID, *passwordHash); err != nil {
				s.fail(w, err)
				return
			}
		}
		// Flip pending -> active. Idempotent: re-accepting an already-active user is a
		// harmless no-op flip (it never escalates a role or grants anything).
		if err := s.deps.Users.SetStatus(r.Context(), user.ID, "active"); err != nil {
			s.fail(w, err)
			return
		}
		// Burn the invite token so it is single-use (a second accept then 404s).
		if err := s.deps.Tokens.Delete(r.Context(), tok.ID); err != nil {
			s.fail(w, err)
			return
		}
	}

	// Ensure the membership exists in the inviting tenant (Phase 22, TEN-06): accept
	// CREATES-OR-ATTACHES the membership so a redeemed invite always lands a member.
	// Memberships.Add is idempotent (UPSERT), so a retried accept converges
	// (T-22-08-ORPHAN). The role is read from the pending membership when present
	// (the invite already attached it with the requested role), else "member". This
	// attach runs BEFORE returning success and an attach error FAILS the accept (the
	// token+status are already committed, but the idempotent retry will re-attach) so
	// we never silently return a user active-without-membership. Skip when the
	// membership plane is not wired (single-tenant build).
	if s.deps.Memberships != nil {
		role := RoleMember
		if existingRole, member, gerr := s.deps.Memberships.GetRole(r.Context(), user.ID, tenant.ID); gerr == nil && member && existingRole != "" {
			role = existingRole
		}
		if _, aerr := s.deps.Memberships.Add(r.Context(), tenancy.Membership{
			UserID:   user.ID,
			TenantID: tenant.ID,
			Role:     role,
		}); aerr != nil {
			s.fail(w, aerr)
			return
		}
	}

	// CR-02: a password set during redemption is a CREDENTIAL ROTATION — revoke
	// every pre-existing session of the user so a reset that locks out an attacker
	// actually kills their phished session. It runs AFTER the redeem commits, is
	// best-effort/fail-open (a revoke error never undoes the committed redeem), and
	// is a Postgres write that propagates to every stateless replica (HA-safe). Skip
	// when no session plane is wired.
	if setPassword && s.deps.Sessions != nil {
		if _, rerr := s.deps.Sessions.RevokeAllForUser(r.Context(), user.ID); rerr != nil {
			s.deps.Logger.Printf("api: invite accept: session rotation failed (continuing)")
		}
	}

	// Reflect the post-flip state in the response (the resolved copy predates the
	// status flip above).
	user.Status = "active"
	writeJSON(w, s.deps.Logger, http.StatusOK, toUserDTO(user))
	s.recordAudit(r.Context(), p, "user.invite.accepted", user.ID, audit.ResultOK)
}
