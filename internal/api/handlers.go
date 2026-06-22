package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/config"
	"github.com/zkarahacane/lethe/internal/crypto"
	"github.com/zkarahacane/lethe/internal/tenancy"
)

// maxBodyBytes caps request bodies to a sane size for management payloads.
const maxBodyBytes = 1 << 20 // 1 MiB

// principal pulls the authenticated principal from the request, writing a 401
// and returning ok=false when absent. The middleware guarantees presence; this
// is a defensive fail-closed check.
func (s *server) principal(w http.ResponseWriter, r *http.Request) (*auth.Principal, bool) {
	p, ok := auth.FromContext(r.Context())
	if !ok || p == nil || p.User == nil || p.Tenant == nil {
		writeError(w, s.deps.Logger, http.StatusUnauthorized, "unauthenticated")
		return nil, false
	}
	return p, true
}

// requireAdmin enforces the admin role for mutating operations. It returns
// false (after writing 403) when the caller is not an admin. Fail-closed: any
// role other than RoleAdmin is denied.
func (s *server) requireAdmin(w http.ResponseWriter, p *auth.Principal) bool {
	if p.User.Role != RoleAdmin {
		writeError(w, s.deps.Logger, http.StatusForbidden, "admin role required")
		return false
	}
	return true
}

// requireActiveTenant blocks mutations for a suspended org (D-12). It returns
// false (after writing 403) when the caller's tenant is suspended, else true.
// It is called AFTER requireAdmin in every mutating handler; read handlers never
// call it, so an authenticated read stays open while the org is suspended (the
// SPA must still fetch /me + tenant status to render the suspension banner).
// Re-activation restores mutation access with no data change (soft flag).
func (s *server) requireActiveTenant(w http.ResponseWriter, p *auth.Principal) bool {
	if p.Tenant.Status == "suspended" {
		writeError(w, s.deps.Logger, http.StatusForbidden, "organization is suspended")
		return false
	}
	return true
}

// recordAudit writes one mgmt-plane audit event for a completed mutation,
// FAIL-OPEN (D-05/D-06): a nil audit service is a no-op, and a Record error is
// logged ("audit record failed (skipping)") but NEVER aborts the mutation — the
// management-plane audit must not take down the data-plane (the handleStats
// log-and-skip precedent). Actor and resource are scrubbed via sanitizeAuditText
// before persist (D-04) so a hostile email cannot inject a control byte. The raw
// audit detail is intentionally empty here — these events carry no secret.
func (s *server) recordAudit(ctx context.Context, p *auth.Principal, action, resource string, result audit.Result) {
	if s.deps.Audit == nil {
		return
	}
	ev := audit.Event{
		TenantID: p.Tenant.ID,
		Plane:    audit.PlaneMgmt,
		Actor:    sanitizeAuditText(p.User.Email),
		Action:   action,
		Resource: sanitizeAuditText(resource),
		Result:   result,
	}
	if err := s.deps.Audit.Record(ctx, ev); err != nil {
		s.deps.Logger.Printf("api: audit record failed (skipping): %v", err)
	}
}

// requireSelfProvision gates the tenant lifecycle endpoints behind the
// AllowSelfProvision flag. There is no platform-admin tier on this
// tenant-authenticated API, so when the flag is off (the default) tenant
// create/delete is refused with a 403 that steers operators to the out-of-band
// management paths. Fail-closed: it is only callable after requireAdmin, so an
// unauthenticated caller still gets 401 and a non-admin still gets 403-admin.
func (s *server) requireSelfProvision(w http.ResponseWriter) bool {
	if !s.deps.AllowSelfProvision {
		writeError(w, s.deps.Logger, http.StatusForbidden,
			"tenant lifecycle is managed out-of-band; use the lethe-admin CLI or GitOps reconcile")
		return false
	}
	return true
}

// decodeJSON reads and strictly decodes a JSON request body into dst. It
// rejects oversized bodies, unknown fields, and trailing data, writing a 400 on
// failure.
func (s *server) decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, s.deps.Logger, http.StatusBadRequest, "request body is required")
			return false
		}
		writeError(w, s.deps.Logger, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	if dec.More() {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "request body must contain a single JSON object")
		return false
	}
	return true
}

// fail maps a data-access error to a status + safe message, logs internal
// (5xx) errors (never a token secret), and writes the envelope.
func (s *server) fail(w http.ResponseWriter, err error) {
	status, msg := statusForError(err)
	if status >= http.StatusInternalServerError {
		s.deps.Logger.Printf("api: request failed: %v", err)
	}
	writeError(w, s.deps.Logger, status, msg)
}

// notFound writes the 404 envelope. Used for cross-tenant access and for
// genuinely-absent rows; the two are indistinguishable to clients so existence
// is never revealed across tenants.
func (s *server) notFound(w http.ResponseWriter) {
	writeError(w, s.deps.Logger, http.StatusNotFound, "not found")
}

// ---------------------------------------------------------------------------
// Response DTOs
//
// The tenancy domain types carry no JSON tags, so we serialize through explicit
// DTOs. This makes it structurally impossible to leak Token.TokenHash and gives
// the wire format snake_case field names.
// ---------------------------------------------------------------------------

type tenantDTO struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
	// Status is the org-lifecycle soft flag (D-12): "active" or "suspended". The
	// SPA reads it to render the suspension banner; reads stay open while
	// suspended so the banner can render, only mutations are blocked.
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func toTenantDTO(t *tenancy.Tenant) tenantDTO {
	return tenantDTO{ID: t.ID, Slug: t.Slug, Name: t.Name, Status: t.Status, CreatedAt: t.CreatedAt}
}

type userDTO struct {
	ID       string `json:"id"`
	TenantID string `json:"tenant_id"`
	Email    string `json:"email"`
	Role     string `json:"role"`
	// Status is the invite-flow soft flag (D-13): "active" or "pending". A
	// pending user has been invited but has not redeemed their invite token; the
	// users list renders a "Pending" badge for them.
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	// TokenCount and GrantCount are member-activity counts for the users-list
	// screen: how many PATs the user holds and how many repo grants they have.
	// They are populated ONLY on the list/detail user paths (via toUserDTOWithCounts)
	// from tenant-wide aggregate fetches — never per-user N+1 queries. On every
	// other path (create/patch responses) they are the zero value 0. The fields are
	// always present (no omitempty) so the frontend can rely on them existing.
	TokenCount int `json:"token_count"`
	GrantCount int `json:"grant_count"`
}

func toUserDTO(u *tenancy.User) userDTO {
	return userDTO{ID: u.ID, TenantID: u.TenantID, Email: u.Email, Role: u.Role, Status: u.Status, CreatedAt: u.CreatedAt}
}

// toUserDTOWithCounts is the list/detail variant of toUserDTO: it sets every
// field toUserDTO sets PLUS the member-activity counts (token_count, grant_count).
// The counts come from caller-supplied per-user totals aggregated from a single
// tenant-wide fetch each (no N+1).
func toUserDTOWithCounts(u *tenancy.User, tokenCount, grantCount int) userDTO {
	d := toUserDTO(u)
	d.TokenCount = tokenCount
	d.GrantCount = grantCount
	return d
}

// tokenDTO is the safe representation of a token: it deliberately omits
// TokenHash. Used for list/read responses (never carries the raw secret).
type tokenDTO struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	// OwnerEmail is the email of the token's owning user. It is populated ONLY on
	// the admin org-wide token listing (GET /api/v1/tokens with no user_id, admin
	// caller) so the screen can render who owns each token without an extra fetch.
	// On every other path it is the zero value "" and omitempty drops it from the
	// JSON entirely.
	OwnerEmail string     `json:"owner_email,omitempty"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func toTokenDTO(t *tenancy.Token) tokenDTO {
	return tokenDTO{
		ID: t.ID, UserID: t.UserID, Name: t.Name, Scopes: t.Scopes,
		ExpiresAt: t.ExpiresAt, CreatedAt: t.CreatedAt, LastUsedAt: t.LastUsedAt,
	}
}

// toTokenDTOWithOwner is the org-wide-list variant of toTokenDTO: it sets every
// field toTokenDTO sets PLUS OwnerEmail. The hash is still structurally absent.
func toTokenDTOWithOwner(t *tenancy.Token, ownerEmail string) tokenDTO {
	d := toTokenDTO(t)
	d.OwnerEmail = ownerEmail
	return d
}

// createTokenResponse extends tokenDTO with the raw secret, returned exactly
// once on creation. The hash is still absent.
type createTokenResponse struct {
	tokenDTO
	// Token is the raw PAT secret. Returned once at creation; clients must
	// store it securely. It is never persisted server-side.
	Token string `json:"token"`
}

type repoDTO struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	Path      string    `json:"path"`
	Upstream  string    `json:"upstream"`
	CreatedAt time.Time `json:"created_at"`
}

func toRepoDTO(r *tenancy.Repo) repoDTO {
	return repoDTO{ID: r.ID, TenantID: r.TenantID, Path: r.Path, Upstream: r.Upstream, CreatedAt: r.CreatedAt}
}

type grantDTO struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	RepoID string `json:"repo_id"`
	// RepoPath is the human-readable repo path. It is populated ONLY on the /me
	// response (via toGrantDTOWithPath) so a member-facing screen can render a
	// clone command without an admin-gated fetch (D-03). On every other path —
	// the admin grants matrix (handleListGrants) — it is the zero value "". The
	// field is additive: Go marshals an empty string as "", never null, so
	// existing consumers keep parsing unchanged.
	RepoPath   string    `json:"repo_path"`
	Permission string    `json:"permission"`
	CreatedAt  time.Time `json:"created_at"`
}

func toGrantDTO(g *tenancy.Grant) grantDTO {
	return grantDTO{ID: g.ID, UserID: g.UserID, RepoID: g.RepoID, Permission: string(g.Permission), CreatedAt: g.CreatedAt}
}

// toGrantDTOWithPath is the /me-only variant of toGrantDTO: it sets every field
// toGrantDTO sets PLUS RepoPath (D-03). Only handleMe uses it; handleListGrants
// keeps toGrantDTO so the admin matrix payload stays byte-stable.
func toGrantDTOWithPath(g *tenancy.Grant, path string) grantDTO {
	d := toGrantDTO(g)
	d.RepoPath = path
	return d
}

// membershipDTO is one of the caller's tenant memberships on the /me response
// (AUTH-18): a tenant the user belongs to plus the user's PER-MEMBERSHIP role in
// it (TEN-03). It is the data source the in-app tenant switcher consumes (Phase
// 23). TenantMembership.TenantID maps to the wire field `id`. There is no secret
// here — it is the tenant's public identity (id/slug/name) and the caller's own
// role.
type membershipDTO struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
	Role string `json:"role"`
}

// toMembershipDTO maps a tenancy.TenantMembership (TenantID/Slug/Name/Role) to
// the wire DTO, renaming TenantID -> id.
func toMembershipDTO(m tenancy.TenantMembership) membershipDTO {
	return membershipDTO{ID: m.TenantID, Slug: m.Slug, Name: m.Name, Role: m.Role}
}

// meDTO is the response for GET /api/v1/me: the authenticated caller's own
// identity (with role), their tokens, their grants, their tenant memberships, and
// the session's active tenant. It composes the existing safe DTOs — userDTO,
// tokenDTO (which omits TokenHash by construction), grantDTO, and membershipDTO —
// so it is structurally impossible for this endpoint to leak a token hash. The
// arrays are always non-nil so the JSON carries [] rather than null.
//
// Tenants is the caller's memberships (AUTH-18), each {id,slug,name,role} ordered
// by slug, sourced from MembershipRepo.ListTenantsForUser. ActiveTenantID is the
// session's current active tenant — the Principal's Tenant.ID on a GET, or the
// freshly-switched tenant on the switch endpoint's refreshed-identity response.
type meDTO struct {
	User           userDTO         `json:"user"`
	Tokens         []tokenDTO      `json:"tokens"`
	Grants         []grantDTO      `json:"grants"`
	Tenants        []membershipDTO `json:"tenants"`
	ActiveTenantID string          `json:"active_tenant_id"`
}

// statsDTO is the response for GET /api/v1/stats: per-org counts for the
// dashboard stat cards (D-06, MGMT-02). Every count is scoped to the caller's
// tenant. grantCountsDTO breaks grants down by permission so the dashboard can
// render read vs write at a glance.
type statsDTO struct {
	Repos         int            `json:"repos"`
	Users         int            `json:"users"`
	ActiveTokens  int            `json:"active_tokens"`
	ExpiredTokens int            `json:"expired_tokens"`
	Grants        grantCountsDTO `json:"grants"`
}

type grantCountsDTO struct {
	Read  int `json:"read"`
	Write int `json:"write"`
}

// settingsDTO is the response for GET /api/v1/settings: the gateway's effective,
// non-secret configuration (D-07, MGMT-03). Every value is sourced from the
// boot-captured Deps — the handler never re-reads the environment at request
// time (success criterion #1). No secret (no LETHE_SECRET, PG password, or
// token) is ever placed here.
type settingsDTO struct {
	PublicURL          string         `json:"public_url"`
	GitListener        string         `json:"git_listener"`
	ManagementListener string         `json:"management_listener"`
	TLSMode            string         `json:"tls_mode"`
	TokenPolicy        tokenPolicyDTO `json:"token_policy"`
	// PasswordLoginEnabled reflects the wired IdentityProvider's
	// SupportsPasswordLogin() (Phase 19, Plan 04). true → the console renders the
	// email/password form; false → a non-password provider is active and the
	// console shows a neutral password-sign-in-disabled notice instead (no SSO UI
	// ships; owner decision 2026-06-12). Captured at boot in main.go (the api
	// package is env-free).
	PasswordLoginEnabled bool `json:"password_login_enabled"`
}

type tokenPolicyDTO struct {
	DefaultExpiry    string `json:"default_expiry"`
	RotationReminder string `json:"rotation_reminder"`
}

// ---------------------------------------------------------------------------
// Stats (per-org counts for the dashboard — read-only, any authenticated user)
// ---------------------------------------------------------------------------

// handleStats aggregates per-org counts for the caller's tenant (D-06,
// MGMT-02): repos, users, active/expired tokens, and grants by permission. It
// is readable by any authenticated user (no admin gate, matching handleMe) and
// is structurally tenant-scoped via p.Tenant.ID — every count is composed from
// the tenant-scoped data-access methods, so tenant A can never count tenant B's
// resources. Fail-closed via s.principal (401 when the Principal is absent).
func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	repos, err := s.deps.Repos.ListByTenant(ctx, p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	// Users count + the token walk are over the active-tenant MEMBER set (the
	// user_tenants join via tenantMembers), not the legacy users.tenant_id set, so
	// a multi-tenant member is counted in exactly the tenant they are acting in
	// (TEN-05). Nil membership plane falls back to Users.ListByTenant.
	users, err := s.tenantMembers(ctx, p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	grants, err := s.deps.Grants.ListByTenant(ctx, p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}

	// Count tokens active vs expired by walking the tenant's MEMBERS and listing
	// each one's tokens (the data-access layer keys tokens by user, and the member
	// set is membership-scoped to the active tenant, so this stays within the
	// caller's tenant). A token with no expiry never expires (Token.Expired); one
	// with a past ExpiresAt is expired.
	//
	// Per-user error tolerance (WR-02): a transient failure on a single user's
	// token query is logged and SKIPPED rather than aborting the whole dashboard
	// — one bad row must not blank every stat card for a tenant with many members.
	// The counts then reflect the users that succeeded (a graceful degrade), not a
	// wholesale 5xx.
	now := time.Now()
	var active, expired int
	for i := range users {
		toks, terr := s.deps.Tokens.ListByUser(ctx, users[i].ID)
		if terr != nil {
			s.deps.Logger.Printf("api: stats: list tokens for user failed (skipping): %v", terr)
			continue
		}
		for j := range toks {
			if toks[j].Expired(now) {
				expired++
			} else {
				active++
			}
		}
	}

	var read, write int
	for i := range grants {
		switch grants[i].Permission {
		case tenancy.PermissionRead:
			read++
		case tenancy.PermissionWrite:
			write++
		}
	}

	writeJSON(w, s.deps.Logger, http.StatusOK, statsDTO{
		Repos:         len(repos),
		Users:         len(users),
		ActiveTokens:  active,
		ExpiredTokens: expired,
		Grants:        grantCountsDTO{Read: read, Write: write},
	})
}

// ---------------------------------------------------------------------------
// Settings (effective gateway config — read-only, any authenticated user)
// ---------------------------------------------------------------------------

// handleSettings returns the gateway's effective, non-secret configuration
// (D-07, MGMT-03). It is readable by any authenticated user (no admin gate).
//
// Every field is read from the boot-captured s.deps facts — this handler does
// NOT read the process environment at request time (success criterion #1). The
// api package is env-free by construction (it does not import os); the env reads
// live in main.go, which captures the facts at boot and passes them into Deps.
func (s *server) handleSettings(w http.ResponseWriter, r *http.Request) {
	_, ok := s.principal(w, r)
	if !ok {
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, settingsDTO{
		PublicURL:          s.deps.PublicURL,
		GitListener:        s.deps.GitListener,
		ManagementListener: s.deps.ManagementListener,
		TLSMode:            s.deps.TLSMode,
		TokenPolicy: tokenPolicyDTO{
			DefaultExpiry:    s.deps.TokenDefaultExpiry,
			RotationReminder: s.deps.TokenRotationReminder,
		},
		PasswordLoginEnabled: s.deps.PasswordLoginEnabled,
	})
}

// ---------------------------------------------------------------------------
// Me (the authenticated caller's own identity)
// ---------------------------------------------------------------------------

// handleMe returns the authenticated caller's identity, role, tokens, and grants
// (D-05, MGMT-01). It is readable by any authenticated user — there is no admin
// gate — and is structurally tenant-scoped: the identity comes solely from the
// auth Principal (auth.FromContext), with no path parameter, so a caller can
// only ever read their own data and no cross-tenant access is constructible
// (MGMT-07). It is fail-closed via s.principal, which writes 401 when the
// Principal is absent (the auth middleware already rejects un-authenticated
// requests upstream; this is the defensive second check).
func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	// The active tenant is the Principal's tenant on a plain /me read — the
	// middleware already resolved it from the session (AUTH-17). The switch
	// endpoint (Task 2) reuses buildMe with the NEW tenant after a successful
	// switch so its refreshed-identity body reflects the new active tenant.
	dto, ok := s.buildMe(w, r, p, p.Tenant.ID)
	if !ok {
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, dto)
}

// buildMe assembles the meDTO for a caller: their identity, tokens, grants,
// tenant memberships (AUTH-18), and the supplied active tenant id. It is the
// shared builder behind GET /me and the switch endpoint's refreshed-identity
// response, so the two bodies are byte-identical apart from active_tenant_id (and
// the role, which buildMe always sets to the membership role for activeTenantID
// when the membership plane is wired — see below).
//
// On a backend error fetching tokens or grants it writes the failure and returns
// ok=false (the caller must not also write). The memberships list degrades
// gracefully: a ListTenantsForUser error is logged opaquely and the tenants list
// is left empty rather than failing the whole endpoint (the repo_path
// graceful-degrade precedent). The tenants slice is ALWAYS non-nil ([] not null).
//
// activeTenantID is the active tenant to report. When the membership plane is
// wired, buildMe stamps User.Role to the membership role for activeTenantID so
// the response role tracks the (possibly just-switched) active tenant rather than
// the Principal's now-stale role; a membership lookup miss/error leaves the
// Principal's role unchanged (best-effort, never fails the endpoint).
func (s *server) buildMe(w http.ResponseWriter, r *http.Request, p *auth.Principal, activeTenantID string) (meDTO, bool) {
	ctx := r.Context()

	toks, err := s.deps.Tokens.ListByUser(ctx, p.User.ID)
	if err != nil {
		s.fail(w, err)
		return meDTO{}, false
	}
	grants, err := s.deps.Grants.ListByUser(ctx, p.User.ID)
	if err != nil {
		s.fail(w, err)
		return meDTO{}, false
	}

	tokenDTOs := make([]tokenDTO, 0, len(toks))
	for i := range toks {
		tokenDTOs = append(tokenDTOs, toTokenDTO(&toks[i]))
	}
	grantDTOs := make([]grantDTO, 0, len(grants))
	for i := range grants {
		// Tenant-scoped per-grant join (D-03): a member only ever holds grants to
		// repos in their own tenant (CreateGrant enforces this), so the path is
		// theirs to see. Only repo.Path is copied — Upstream / UpstreamAuthType /
		// UpstreamCredential are NEVER read here (T-18-01-IE). A missing or deleted
		// repo for a held grant is tolerated as an empty path: the lookup error is
		// not propagated to the response, so the screen degrades gracefully and
		// never 500s on a stale grant.
		var repoPath string
		if repo, found, rerr := s.deps.Repos.GetByID(ctx, grants[i].RepoID); rerr == nil && found {
			repoPath = repo.Path
		}
		grantDTOs = append(grantDTOs, toGrantDTOWithPath(&grants[i], repoPath))
	}

	// The user object on the response. Copy it so stamping the active-tenant role
	// below never mutates the shared Principal user.
	user := *p.User

	// Tenant memberships (AUTH-18). Always allocate a non-nil slice so the JSON
	// carries [] rather than null. When the membership plane is not wired, the
	// list stays empty and only active_tenant_id is reported. A list error
	// degrades gracefully (logged opaquely, empty list) — it must not 500 the
	// whole /me, matching the repo_path graceful-degrade precedent.
	tenantDTOs := make([]membershipDTO, 0)
	if s.deps.Memberships != nil {
		memberships, merr := s.deps.Memberships.ListTenantsForUser(ctx, p.User.ID)
		if merr != nil {
			s.deps.Logger.Printf("api: me: list memberships failed (degrading to empty): %v", merr)
		} else {
			for i := range memberships {
				tenantDTOs = append(tenantDTOs, toMembershipDTO(memberships[i]))
				// Stamp the response role to the membership role for the active tenant
				// so the body tracks the (possibly just-switched) active tenant. A miss
				// leaves the Principal role unchanged (best-effort).
				if memberships[i].TenantID == activeTenantID && memberships[i].Role != "" {
					user.Role = memberships[i].Role
				}
			}
		}
	}

	return meDTO{
		User:           toUserDTO(&user),
		Tokens:         tokenDTOs,
		Grants:         grantDTOs,
		Tenants:        tenantDTOs,
		ActiveTenantID: activeTenantID,
	}, true
}

// ---------------------------------------------------------------------------
// Tenants
// ---------------------------------------------------------------------------

type createTenantRequest struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// handleCreateTenant creates a new tenant. Admin-only and additionally gated by
// AllowSelfProvision (default off): without it, this platform-level action is
// refused (403) and lifecycle is managed out-of-band.
func (s *server) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireSelfProvision(w) {
		return
	}
	var req createTenantRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Slug == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "slug is required")
		return
	}
	// Share the slug grammar with the GitOps path so the imperative and
	// declarative tenant-creation surfaces enforce one rule (no slashes, no
	// mixed case, no leading/trailing/double hyphens — the slug is the first
	// path segment in /<tenant>/<repo> routing).
	if err := config.ValidateSlug(req.Slug); err != nil {
		writeError(w, s.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	created, err := s.deps.Tenants.Create(r.Context(), tenancy.Tenant{Slug: req.Slug, Name: req.Name})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusCreated, toTenantDTO(created))
}

// handleListTenants lists tenants visible to the caller. A caller only ever
// sees their own tenant, so this returns a single-element list scoped to the
// caller's tenant (it never exposes the platform tenant inventory).
func (s *server) handleListTenants(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	t, found, err := s.deps.Tenants.GetByID(r.Context(), p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !found {
		writeJSON(w, s.deps.Logger, http.StatusOK, []tenantDTO{})
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, []tenantDTO{toTenantDTO(t)})
}

// handleGetTenant returns a single tenant. Only the caller's own tenant is
// visible; any other ID returns 404 (existence not revealed).
func (s *server) handleGetTenant(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if r.PathValue("id") != p.Tenant.ID {
		s.notFound(w)
		return
	}
	t, found, err := s.deps.Tenants.GetByID(r.Context(), p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !found {
		s.notFound(w)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, toTenantDTO(t))
}

// handleDeleteTenant deletes a tenant. Admin-only and additionally gated by
// AllowSelfProvision (default off); an admin may delete only their own tenant.
// Any other ID returns 404.
func (s *server) handleDeleteTenant(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, p) {
		return
	}
	if !s.requireSelfProvision(w) {
		return
	}
	if r.PathValue("id") != p.Tenant.ID {
		s.notFound(w)
		return
	}
	if err := s.deps.Tenants.Delete(r.Context(), p.Tenant.ID); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

// createUserRequest is the body for POST /api/v1/users. Any tenant_id is
// ignored; the user is always created in the caller's tenant.
type createUserRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

// handleCreateUser adds a member to the caller's active tenant by ATTACHING a
// membership to a GLOBAL identity (Phase 22, TEN-06). After Phase 20/21 a user is
// a global identity (`users`, unique email) and access to a tenant is a
// `user_tenants` row — so "add a member" is "attach a membership", NOT "create a
// fresh users row in this tenant".
//
//   - KNOWN email (a global identity exists, via Users.GetByEmailGlobal): no
//     second users row is created; a membership is attached in the active tenant
//     with the requested role. If the identity is ALREADY a member of the active
//     tenant it is a 409 (re-adding is not how you re-role — that is
//     handlePatchUser). The response is the existing identity at the just-attached
//     membership role (T-22-09-DUPID: one email → one identity, never two).
//   - UNKNOWN email: a new global user is created with TenantID = p.Tenant.ID (the
//     legacy NOT NULL column) AND DefaultTenantID = p.Tenant.ID, then a membership
//     is attached in the active tenant with the requested role.
//
// The role is the SOURCE OF TRUTH on the membership (user_tenants.role): the
// response role and the subsequent member-list role both reflect the active-tenant
// membership role. Admin-only + suspension-gated, so only an admin OF THE ACTIVE
// TENANT can attach a membership in it, and the membership is always created in
// p.Tenant.ID (never a caller-supplied tenant) — there is no cross-tenant or
// self-attach vector (T-22-05-SELFATTACH).
//
// NIL-MEMBERSHIPS FALLBACK: when the membership plane is not wired (single-tenant
// build), it falls back to the legacy single-row Users.Create in p.Tenant.ID, the
// same Audit/MappingConfig optionality discipline the rest of the API uses.
func (s *server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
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
	var req createUserRequest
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

	// NIL-MEMBERSHIPS FALLBACK (single-tenant build): the legacy single-row create.
	if s.deps.Memberships == nil {
		created, err := s.deps.Users.Create(ctx, tenancy.User{
			TenantID: p.Tenant.ID, // always scoped to caller tenant
			Email:    req.Email,
			Role:     req.Role,
		})
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, s.deps.Logger, http.StatusCreated, toUserDTO(created))
		s.recordAudit(ctx, p, "user.created", created.ID, audit.ResultOK)
		return
	}

	// Resolve-or-create the global identity, then attach the membership.
	existing, found, err := s.deps.Users.GetByEmailGlobal(ctx, req.Email)
	if err != nil {
		s.fail(w, err)
		return
	}

	var identity *tenancy.User
	if found {
		// Known email: a duplicate active membership is a clean 409 — re-adding is
		// not how you change a role (that is handlePatchUser).
		if _, member, gerr := s.deps.Memberships.GetRole(ctx, existing.ID, p.Tenant.ID); gerr != nil {
			s.fail(w, gerr)
			return
		} else if member {
			writeError(w, s.deps.Logger, http.StatusConflict,
				"user is already a member of this organization")
			return
		}
		identity = existing
	} else {
		// Unknown email: create a new global user. The legacy tenant_id satisfies the
		// live NOT NULL constraint and default_tenant_id pins the identity's home to
		// the active tenant.
		created, cerr := s.deps.Users.Create(ctx, tenancy.User{
			TenantID:        p.Tenant.ID,
			Email:           req.Email,
			Role:            req.Role,
			DefaultTenantID: p.Tenant.ID,
		})
		if cerr != nil {
			s.fail(w, cerr)
			return
		}
		identity = created
	}

	// Attach the membership in the active tenant with the requested role (Add
	// defaults an empty role to "member"). The membership is the source of truth for
	// the role.
	m, err := s.deps.Memberships.Add(ctx, tenancy.Membership{
		UserID:   identity.ID,
		TenantID: p.Tenant.ID,
		Role:     req.Role,
	})
	if err != nil {
		s.fail(w, err)
		return
	}

	// Respond with the identity stamped at the attached membership role (on a COPY
	// so the shared store is never mutated).
	out := *identity
	out.Role = m.Role
	writeJSON(w, s.deps.Logger, http.StatusCreated, toUserDTO(&out))
	s.recordAudit(ctx, p, "user.created", identity.ID, audit.ResultOK)
}

// tenantMemberCounts returns two per-user-id maps — token counts and grant
// counts — for the whole tenant, each built from a SINGLE tenant-wide fetch
// (Tokens.ListByTenant + Grants.ListByTenant). This is the AGGREGATE path that
// backs the users-list member counts: regardless of how many users the tenant
// has, it issues exactly two queries (not one ListByUser per user — no N+1).
// Both fetches are tenant-scoped at the data-access layer (the token list joins
// through users WHERE u.tenant_id, the grant list joins through repos WHERE
// rp.tenant_id), so a count can never include another tenant's rows.
func (s *server) tenantMemberCounts(ctx context.Context, tenantID string) (tokenCounts, grantCounts map[string]int, err error) {
	toks, err := s.deps.Tokens.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	grants, err := s.deps.Grants.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	tokenCounts = make(map[string]int, len(toks))
	for i := range toks {
		tokenCounts[toks[i].UserID]++
	}
	grantCounts = make(map[string]int, len(grants))
	for i := range grants {
		grantCounts[grants[i].UserID]++
	}
	return tokenCounts, grantCounts, nil
}

// tenantMembers returns the active tenant's member set (TEN-05). When the
// membership plane is wired it is the user_tenants ⋈ users join
// (Memberships.ListUsersForTenant), whose each User.Role is already the
// PER-MEMBERSHIP role — so the member list, the dashboard Users count, the
// org-wide token owner map, and the admin-count all share ONE membership-based
// source. When Memberships is nil (single-tenant build) it falls back to the
// legacy Users.ListByTenant (users.tenant_id) set, the same nil-tolerance
// discipline as loadUserScoped (T-22-04-FAILOPEN). The returned slice is the
// per-tenant member set; callers key counts/owner maps by member id.
func (s *server) tenantMembers(ctx context.Context, tenantID string) ([]tenancy.User, error) {
	if s.deps.Memberships != nil {
		return s.deps.Memberships.ListUsersForTenant(ctx, tenantID)
	}
	return s.deps.Users.ListByTenant(ctx, tenantID)
}

// handleListUsers lists the active tenant's MEMBERS (via the user_tenants join),
// each enriched with token_count and grant_count (member-activity counts for the
// users-list screen) and carrying the PER-MEMBERSHIP role. The counts come from
// two tenant-wide aggregate fetches (see tenantMemberCounts) keyed by the member
// ids — never per-user N+1 queries. A nil membership plane falls back to
// Users.ListByTenant (legacy single-tenant build).
func (s *server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	users, err := s.tenantMembers(r.Context(), p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	tokenCounts, grantCounts, err := s.tenantMemberCounts(r.Context(), p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]userDTO, 0, len(users))
	for i := range users {
		out = append(out, toUserDTOWithCounts(&users[i], tokenCounts[users[i].ID], grantCounts[users[i].ID]))
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, out)
}

// loadUserScoped fetches a user by id and authorizes it as a MEMBER of the
// caller's active tenant (TEN-05, T-22-01-XT). After Phase 20/21 a user is a
// GLOBAL identity that can belong to many tenants via user_tenants; the legacy
// users.tenant_id column is just one of those memberships. So the per-target
// authorization unit is MEMBERSHIP in the active tenant, not the legacy column.
//
// Guard order (unchanged shape): fetch the user by id (5xx on backend error);
// then check membership in p.Tenant.ID via Memberships.GetRole. A user that is
// absent OR exists globally but is NOT a member of the active tenant returns the
// SAME 404 envelope — existence is never revealed across tenants (no oracle). On
// a member hit, the returned user's Role is stamped (on a COPY) with the
// PER-MEMBERSHIP role for the active tenant, so downstream role-aware logic reads
// the active-tenant role rather than the legacy users.role.
//
// NIL-MEMBERSHIPS FALLBACK (T-22-04-FAILOPEN): when the membership plane is not
// wired (single-tenant build), it falls back to the legacy u.TenantID ==
// p.Tenant.ID check so a build without the membership plane still serves — the
// same Audit/MappingConfig optionality discipline the rest of the API uses. The
// multi-tenant gateway ALWAYS wires Memberships, so the fallback is unreachable
// in the multi-tenant deployment.
func (s *server) loadUserScoped(w http.ResponseWriter, r *http.Request, p *auth.Principal, id string) (*tenancy.User, bool) {
	u, found, err := s.deps.Users.GetByID(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	if !found {
		s.notFound(w)
		return nil, false
	}

	// Nil-Memberships fallback: legacy single-tenant tenant-id check.
	if s.deps.Memberships == nil {
		if u.TenantID != p.Tenant.ID {
			s.notFound(w)
			return nil, false
		}
		return u, true
	}

	// Membership gate: a non-member is indistinguishable from an absent user (no
	// oracle), matching the existing guard order.
	role, member, gerr := s.deps.Memberships.GetRole(r.Context(), u.ID, p.Tenant.ID)
	if gerr != nil {
		s.fail(w, gerr)
		return nil, false
	}
	if !member {
		s.notFound(w)
		return nil, false
	}
	// Stamp the active-tenant membership role onto a COPY so the shared user store
	// (and the Principal) is never mutated.
	out := *u
	out.Role = role
	return &out, true
}

// handleGetUser returns a single user, scoped to the caller's tenant, enriched
// with token_count and grant_count to match the list response shape. For a
// single user these come from two cheap per-user fetches (ListByUser) — there is
// no N+1 concern with one user, and it keeps the DTO consistent with the list.
func (s *server) handleGetUser(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	u, ok := s.loadUserScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	toks, err := s.deps.Tokens.ListByUser(r.Context(), u.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	grants, err := s.deps.Grants.ListByUser(r.Context(), u.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, toUserDTOWithCounts(u, len(toks), len(grants)))
}

// handleRemoveUser (role change + remove-from-org) lives in users_admin.go (BL-05).

// ---------------------------------------------------------------------------
// Tokens
// ---------------------------------------------------------------------------

// createTokenRequest is the body for POST /api/v1/tokens. The target user must
// belong to the caller's tenant.
type createTokenRequest struct {
	UserID    string     `json:"user_id"`
	Name      string     `json:"name"`
	Scopes    []string   `json:"scopes,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// handleCreateToken mints a PAT for a user in the caller's tenant. Admin-only.
// The raw secret is returned exactly once in the response body and never stored
// or logged.
func (s *server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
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
	var req createTokenRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "user_id is required")
		return
	}
	if _, ok := s.loadUserScoped(w, r, p, req.UserID); !ok {
		return
	}

	raw, err := tenancy.GenerateToken()
	if err != nil {
		s.deps.Logger.Printf("api: generate token failed") // never log the secret
		writeError(w, s.deps.Logger, http.StatusInternalServerError, "internal error")
		return
	}
	created, err := s.deps.Tokens.Create(r.Context(), tenancy.Token{
		UserID:    req.UserID,
		TokenHash: tenancy.HashToken(raw),
		Name:      req.Name,
		Scopes:    req.Scopes,
		ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	resp := createTokenResponse{tokenDTO: toTokenDTO(created), Token: raw}
	writeJSON(w, s.deps.Logger, http.StatusCreated, resp)
	s.recordAudit(r.Context(), p, "token.created", created.ID, audit.ResultOK)
}

// handleListTokens lists tokens, dispatching on the ?user_id query parameter
// and the caller's role. Token hashes are NEVER returned (the DTO omits them by
// construction):
//
//   - ?user_id=X present → that user's tokens, scoped to the caller's tenant
//     (cross-tenant id → 404). An admin may query any user in their tenant; a
//     member may only query themselves (a member asking for another user → 403).
//     This is the original per-user behaviour, preserved.
//   - no ?user_id + admin → the ENTIRE tenant's tokens in one aggregate fetch,
//     each enriched with owner_email so the org-wide screen can render the owner
//     without an extra lookup.
//   - no ?user_id + member → the member's OWN tokens (owner_email omitted).
func (s *server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}

	// Explicit ?user_id: the original per-user path. An admin may query anyone in
	// the tenant (loadUserScoped enforces the tenant boundary, 404 cross-tenant);
	// a member may only query themselves (403 otherwise — no enumerating peers).
	if userID := r.URL.Query().Get("user_id"); userID != "" {
		if p.User.Role != RoleAdmin && userID != p.User.ID {
			writeError(w, s.deps.Logger, http.StatusForbidden, "members may only list their own tokens")
			return
		}
		if _, ok := s.loadUserScoped(w, r, p, userID); !ok {
			return
		}
		toks, err := s.deps.Tokens.ListByUser(r.Context(), userID)
		if err != nil {
			s.fail(w, err)
			return
		}
		out := make([]tokenDTO, 0, len(toks))
		for i := range toks {
			out = append(out, toTokenDTO(&toks[i]))
		}
		writeJSON(w, s.deps.Logger, http.StatusOK, out)
		return
	}

	// No ?user_id, member caller: scope to the caller's own tokens (owner_email
	// stays absent — a member listing only themselves needs no owner column).
	if p.User.Role != RoleAdmin {
		toks, err := s.deps.Tokens.ListByUser(r.Context(), p.User.ID)
		if err != nil {
			s.fail(w, err)
			return
		}
		out := make([]tokenDTO, 0, len(toks))
		for i := range toks {
			out = append(out, toTokenDTO(&toks[i]))
		}
		writeJSON(w, s.deps.Logger, http.StatusOK, out)
		return
	}

	// No ?user_id, admin caller: the org-wide listing. One tenant-wide token fetch
	// plus one tenant-wide user fetch (for the id→email map) — no N+1. Both are
	// tenant-scoped at the DAL, so another tenant's tokens can never appear.
	toks, err := s.deps.Tokens.ListByTenant(r.Context(), p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	// The owner-email map is built from the active-tenant MEMBER set (the
	// user_tenants join via tenantMembers), so a token owner who is a member of the
	// active tenant resolves to their email; the listing itself is already
	// tenant-scoped via Tokens.ListByTenant. Nil membership plane falls back to
	// Users.ListByTenant.
	users, err := s.tenantMembers(r.Context(), p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	emailByID := make(map[string]string, len(users))
	for i := range users {
		emailByID[users[i].ID] = users[i].Email
	}
	out := make([]tokenDTO, 0, len(toks))
	for i := range toks {
		out = append(out, toTokenDTOWithOwner(&toks[i], emailByID[toks[i].UserID]))
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, out)
}

// handleDeleteToken revokes a token belonging to a user in the caller's tenant.
// Admin-only. A token whose owner is in another tenant returns 404.
func (s *server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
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
	tok, found, err := s.deps.Tokens.GetByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if !found {
		s.notFound(w)
		return
	}
	// Confirm the token's owner is in the caller's tenant.
	if _, ok := s.loadUserScoped(w, r, p, tok.UserID); !ok {
		return
	}
	if err := s.deps.Tokens.Delete(r.Context(), tok.ID); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	s.recordAudit(r.Context(), p, "token.revoked", tok.ID, audit.ResultOK)
}

// ---------------------------------------------------------------------------
// Repos
// ---------------------------------------------------------------------------

// createRepoRequest is the body for POST /api/v1/repos. Any tenant_id is
// ignored; the repo is always created in the caller's tenant.
//
// UpstreamAuthType selects how the gateway authenticates to the real upstream:
// "public" (default, anonymous HTTPS) or "token" (an HTTPS PAT). The reserved
// "ssh_key" value is rejected at the API (D-01: no SSH transport this phase).
// UpstreamCredential is the RAW token from the form — it is REQUEST-ONLY, is
// encrypted via internal/crypto before persistence, and is NEVER echoed back
// in any response (D-04). It must never be added to repoDTO.
type createRepoRequest struct {
	Path               string `json:"path"`
	Upstream           string `json:"upstream"`
	UpstreamAuthType   string `json:"upstream_auth_type,omitempty"`
	UpstreamCredential string `json:"upstream_credential,omitempty"`
}

// editRepoRequest is the body for PATCH /api/v1/repos/{id}. The path is
// READ-ONLY on edit (D-14): supplying a different path is rejected with 400.
// Upstream, auth type, and (optionally) a new credential are editable. As with
// create, UpstreamCredential is request-only and never serialized back.
type editRepoRequest struct {
	// Path, if set, must equal the repo's existing path (path is read-only on
	// edit). It is accepted so a client can round-trip the full object but a
	// changed value is refused.
	Path               string `json:"path,omitempty"`
	Upstream           string `json:"upstream"`
	UpstreamAuthType   string `json:"upstream_auth_type,omitempty"`
	UpstreamCredential string `json:"upstream_credential,omitempty"`
}

// resolveUpstreamCredential validates an upstream auth type + raw credential and
// returns the bytes to persist in Repo.UpstreamCredential. For "token" it
// requires a non-empty credential and returns its AES-256-GCM ciphertext
// (encrypted with the derived Deps.CredentialKey — the api package never sees
// the raw master, T-15-28). For "public" (and the empty default) it returns
// nil. "ssh_key" is rejected (D-01). On any client error it writes the 4xx and
// returns ok=false; on an internal encryption failure it writes a generic 500
// WITHOUT logging the raw credential (T-15-08).
//
// authType is returned normalized (empty -> "public").
func (s *server) resolveUpstreamCredential(w http.ResponseWriter, rawAuthType, rawCredential string) (authType string, credential []byte, ok bool) {
	authType = rawAuthType
	if authType == "" {
		authType = string(tenancy.UpstreamAuthPublic)
	}
	switch authType {
	case string(tenancy.UpstreamAuthPublic):
		// Public repos carry no credential; ignore any supplied one.
		return authType, nil, true
	case string(tenancy.UpstreamAuthToken):
		if rawCredential == "" {
			writeError(w, s.deps.Logger, http.StatusBadRequest,
				"upstream_credential is required when upstream_auth_type is \"token\"")
			return "", nil, false
		}
		if len(s.deps.CredentialKey) == 0 {
			// Misconfiguration: no key was threaded in. Fail closed; never store a
			// plaintext credential. Do not echo the credential in the error.
			s.deps.Logger.Printf("api: cannot encrypt upstream credential: no credential key configured")
			writeError(w, s.deps.Logger, http.StatusInternalServerError, "internal error")
			return "", nil, false
		}
		ct, err := crypto.Encrypt(s.deps.CredentialKey, []byte(rawCredential))
		if err != nil {
			// crypto.Encrypt never includes the plaintext in its error, but be
			// conservative: log only a fixed string, return a generic 500.
			s.deps.Logger.Printf("api: encrypt upstream credential failed")
			writeError(w, s.deps.Logger, http.StatusInternalServerError, "internal error")
			return "", nil, false
		}
		return authType, ct, true
	default:
		// "ssh_key" (reserved, D-01) and any other value are rejected at the API.
		writeError(w, s.deps.Logger, http.StatusBadRequest,
			"upstream_auth_type must be \"public\" or \"token\"")
		return "", nil, false
	}
}

// resolveUpstreamCredentialForEdit is the edit-path variant of
// resolveUpstreamCredential. It differs in ONE case: a "token" auth type with an
// EMPTY raw credential means "keep the existing ciphertext" (the RepoForm UI
// states "Leave blank to keep the current credential", D-04 — the credential is
// never read back into a DTO, so the operator cannot re-type it). In that case it
// returns the repo's currently-stored ciphertext unchanged instead of 400ing.
//
// All other cases delegate to resolveUpstreamCredential, preserving the create
// contract: "public" clears the credential; "token" WITH a new credential
// re-encrypts it (rotation); a reserved/unknown type is rejected. The only edit
// concession is that a blank token credential is no longer an error — it is a
// no-op on the stored ciphertext.
//
// existing is the ciphertext already persisted for this repo (repo.UpstreamCredential).
func (s *server) resolveUpstreamCredentialForEdit(w http.ResponseWriter, rawAuthType, rawCredential string, existing []byte) (authType string, credential []byte, ok bool) {
	normalized := rawAuthType
	if normalized == "" {
		normalized = string(tenancy.UpstreamAuthPublic)
	}
	// Keep-sentinel: token auth + blank credential preserves the stored ciphertext.
	if normalized == string(tenancy.UpstreamAuthToken) && rawCredential == "" {
		if len(existing) == 0 {
			// No stored credential to keep — a token repo must carry one, so this is
			// a genuine 400 (matches the create contract). This guards the edge where
			// a repo is switched public -> token without supplying a credential.
			writeError(w, s.deps.Logger, http.StatusBadRequest,
				"upstream_credential is required when upstream_auth_type is \"token\"")
			return "", nil, false
		}
		return normalized, existing, true
	}
	return s.resolveUpstreamCredential(w, rawAuthType, rawCredential)
}

// handleCreateRepo creates a repo in the caller's tenant. Admin-only. A "token"
// auth type encrypts the submitted credential before persistence; the response
// repoDTO never carries the credential (D-04).
func (s *server) handleCreateRepo(w http.ResponseWriter, r *http.Request) {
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
	var req createRepoRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Path == "" || req.Upstream == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "path and upstream are required")
		return
	}
	authType, credential, ok := s.resolveUpstreamCredential(w, req.UpstreamAuthType, req.UpstreamCredential)
	if !ok {
		return
	}
	created, err := s.deps.Repos.Create(r.Context(), tenancy.Repo{
		TenantID:           p.Tenant.ID, // always scoped to caller tenant
		Path:               req.Path,
		Upstream:           req.Upstream,
		UpstreamAuthType:   authType,
		UpstreamCredential: credential,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusCreated, toRepoDTO(created))
	s.recordAudit(r.Context(), p, "repo.created", created.ID, audit.ResultOK)
}

// handleEditRepo edits a repo in the caller's tenant. Admin-only. The path is
// read-only (D-14): a changed path is rejected with 400. Upstream URL, auth
// type, and the credential are editable. Credential handling on edit (CR-03):
// switching to "public" clears the stored credential; "token" WITH a new
// credential re-encrypts it (rotation); "token" with a BLANK credential
// PRESERVES the existing ciphertext (the UI's "leave blank to keep" contract).
// The response never serializes the credential (D-04).
func (s *server) handleEditRepo(w http.ResponseWriter, r *http.Request) {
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
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	var req editRepoRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.Upstream == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "upstream is required")
		return
	}
	// Path is immutable on edit. Accept an unchanged path (clients may round-trip
	// the full object) but reject a different one.
	if req.Path != "" && req.Path != repo.Path {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "path is read-only on edit")
		return
	}
	// On edit, a blank token credential PRESERVES the stored ciphertext (the UI
	// says "Leave blank to keep the current credential"); a new credential rotates
	// it; "public" clears it. Pass the repo's existing ciphertext as the keep
	// sentinel (CR-03).
	authType, credential, ok := s.resolveUpstreamCredentialForEdit(w, req.UpstreamAuthType, req.UpstreamCredential, repo.UpstreamCredential)
	if !ok {
		return
	}
	updated, err := s.deps.Repos.Update(r.Context(), tenancy.Repo{
		ID:                 repo.ID,
		TenantID:           repo.TenantID,
		Path:               repo.Path, // unchanged (read-only)
		Upstream:           req.Upstream,
		UpstreamAuthType:   authType,
		UpstreamCredential: credential,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, toRepoDTO(updated))
	s.recordAudit(r.Context(), p, "repo.updated", updated.ID, audit.ResultOK)
}

// handleListRepos lists repos in the caller's tenant.
func (s *server) handleListRepos(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	repos, err := s.deps.Repos.ListByTenant(r.Context(), p.Tenant.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]repoDTO, 0, len(repos))
	for i := range repos {
		out = append(out, toRepoDTO(&repos[i]))
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, out)
}

// loadRepoScoped fetches a repo by id and confirms it belongs to the caller's
// tenant, writing 404 for absent/cross-tenant.
func (s *server) loadRepoScoped(w http.ResponseWriter, r *http.Request, p *auth.Principal, id string) (*tenancy.Repo, bool) {
	repo, found, err := s.deps.Repos.GetByID(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	if !found || repo.TenantID != p.Tenant.ID {
		s.notFound(w)
		return nil, false
	}
	return repo, true
}

// handleGetRepo returns a single repo, scoped to the caller's tenant.
func (s *server) handleGetRepo(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, toRepoDTO(repo))
}

// handleDeleteRepo deletes a repo in the caller's tenant. Admin-only.
func (s *server) handleDeleteRepo(w http.ResponseWriter, r *http.Request) {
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
	repo, ok := s.loadRepoScoped(w, r, p, r.PathValue("id"))
	if !ok {
		return
	}
	if err := s.deps.Repos.Delete(r.Context(), repo.ID); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	s.recordAudit(r.Context(), p, "repo.deleted", repo.ID, audit.ResultOK)
}

// ---------------------------------------------------------------------------
// Grants
// ---------------------------------------------------------------------------

// createGrantRequest is the body for POST /api/v1/grants. Both the user and the
// repo must belong to the caller's tenant.
type createGrantRequest struct {
	UserID     string `json:"user_id"`
	RepoID     string `json:"repo_id"`
	Permission string `json:"permission"`
}

// handleCreateGrant binds a user to a repo within the caller's tenant.
// Admin-only. Both referenced resources must be in the caller's tenant.
func (s *server) handleCreateGrant(w http.ResponseWriter, r *http.Request) {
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
	var req createGrantRequest
	if !s.decodeJSON(w, r, &req) {
		return
	}
	if req.UserID == "" || req.RepoID == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "user_id and repo_id are required")
		return
	}
	perm, err := tenancy.ParsePermission(req.Permission)
	if err != nil {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "permission must be \"read\" or \"write\"")
		return
	}
	// Both endpoints of the grant must live in the caller's tenant.
	if _, ok := s.loadUserScoped(w, r, p, req.UserID); !ok {
		return
	}
	if _, ok := s.loadRepoScoped(w, r, p, req.RepoID); !ok {
		return
	}
	created, err := s.deps.Grants.Create(r.Context(), tenancy.Grant{
		UserID:     req.UserID,
		RepoID:     req.RepoID,
		Permission: perm,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, s.deps.Logger, http.StatusCreated, toGrantDTO(created))
	s.recordAudit(r.Context(), p, "grant.created", created.ID, audit.ResultOK)
}

// handleListGrants lists grants in the caller's tenant. It serves three scopes
// (D-08), all readable by any authenticated user (no admin gate):
//
//   - ?user_id=Y  — that user's grants (the original behavior, unchanged). The
//     user must belong to the caller's tenant (loadUserScoped → 404 otherwise).
//   - ?repo_id=X  — that repo's grants (the repo-detail grants tab). The repo
//     must belong to the caller's tenant (loadRepoScoped → 404 otherwise).
//   - (neither)   — the tenant-wide grant list (the user×repo matrix source):
//     Grants.ListByTenant joins through repos and filters on the caller's
//     tenant, so it is cross-tenant-safe by construction.
//
// user_id takes precedence over repo_id when both are present, preserving the
// pre-existing single-param contract.
func (s *server) handleListGrants(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}

	q := r.URL.Query()
	userID := q.Get("user_id")
	repoID := q.Get("repo_id")

	var (
		grants []tenancy.Grant
		err    error
	)
	switch {
	case userID != "":
		if _, ok := s.loadUserScoped(w, r, p, userID); !ok {
			return
		}
		grants, err = s.deps.Grants.ListByUser(r.Context(), userID)
	case repoID != "":
		if _, ok := s.loadRepoScoped(w, r, p, repoID); !ok {
			return
		}
		grants, err = s.deps.Grants.ListByRepo(r.Context(), repoID)
	default:
		// Tenant-wide matrix source — one fetch the client assembles into the
		// user×repo grid (D-08). ListByTenant is cross-tenant-safe (joins repos).
		grants, err = s.deps.Grants.ListByTenant(r.Context(), p.Tenant.ID)
	}
	if err != nil {
		s.fail(w, err)
		return
	}

	out := make([]grantDTO, 0, len(grants))
	for i := range grants {
		out = append(out, toGrantDTO(&grants[i]))
	}
	writeJSON(w, s.deps.Logger, http.StatusOK, out)
}

// handleDeleteGrant deletes a grant whose user belongs to the caller's tenant.
// Admin-only. Grants carry no tenant column and the data-access layer offers no
// get-by-id, so cross-tenant safety is enforced via a required user_id query
// parameter: we confirm the named user is in the caller's tenant and that the
// grant id actually belongs to that user before deleting.
func (s *server) handleDeleteGrant(w http.ResponseWriter, r *http.Request) {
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
	id := r.PathValue("id")
	userID := r.URL.Query().Get("user_id")
	if userID == "" {
		writeError(w, s.deps.Logger, http.StatusBadRequest, "user_id query parameter is required")
		return
	}
	if _, ok := s.loadUserScoped(w, r, p, userID); !ok {
		return
	}
	grants, err := s.deps.Grants.ListByUser(r.Context(), userID)
	if err != nil {
		s.fail(w, err)
		return
	}
	found := false
	for _, g := range grants {
		if g.ID == id {
			found = true
			break
		}
	}
	if !found {
		s.notFound(w)
		return
	}
	if err := s.deps.Grants.Delete(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
	s.recordAudit(r.Context(), p, "grant.revoked", id, audit.ResultOK)
}
