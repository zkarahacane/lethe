// Package api implements Lethe's imperative management REST API: authenticated,
// tenant-scoped CRUD over tenants, users, personal access tokens, repos, and
// access grants. It is the imperative half of Lethe's management plane (the
// declarative half being the GitOps reconciler).
//
// # Routing
//
// All routes live under /api/v1 and use Go 1.22+ method+path patterns on a
// stdlib *http.ServeMux — no web framework, per the project's stdlib-first
// rule. NewServer returns a fully-wired http.Handler with authentication
// middleware applied.
//
// # Authentication
//
// Every request must carry a Personal Access Token, accepted on either HTTP
// Basic auth or an Authorization Bearer/token header — the same transport the
// gateway's internal/auth package already understands. The token is resolved
// into an auth.Principal (token, user, tenant) and attached to the request
// context. Requests that cannot be authenticated receive 401.
//
// # Tenant scoping and authorization
//
// The authenticated Principal's tenant scopes every operation. A caller may
// only see or modify resources belonging to their own tenant; cross-tenant
// access returns 404 (existence is never revealed). Listing endpoints return
// only the caller-tenant's resources.
//
// Authorization is role-based, fail-closed:
//   - Read operations (GET) are allowed for any authenticated user within
//     their tenant.
//   - Mutating operations (POST, DELETE) on tenants, users, tokens, repos, and
//     grants require the caller to hold the "admin" role within their tenant.
//   - Tenant lifecycle (POST/DELETE /api/v1/tenants) is a privileged,
//     platform-level action and also requires the "admin" role. An admin may
//     create new tenants and may delete only their own tenant.
//
// Any role other than RoleAdmin denies the mutating operation (fail-closed).
//
// # Secrets
//
// A token's raw secret is returned exactly once, in the body of the create
// response. The domain types carry no JSON tags, so every response is built
// from an explicit DTO that never includes the token hash, and no handler ever
// logs a raw token or a hash.
package api

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"

	"github.com/zkarahacane/lethe/internal/audit"
	"github.com/zkarahacane/lethe/internal/auth"
	"github.com/zkarahacane/lethe/internal/mapcfg"
	"github.com/zkarahacane/lethe/internal/tenancy"
	"github.com/zkarahacane/lethe/internal/types"
	"github.com/zkarahacane/lethe/web/console"
)

// RoleAdmin is the privileged role gate for mutating operations. It mirrors the
// value the tenancy layer defaults non-admin users to ("member" vs "admin").
const RoleAdmin = "admin"

// TenantService is the consumer-defined data-access interface the API needs
// for tenants. *tenancy.TenantRepo satisfies it.
//
// GetBySlug resolves a tenant by its slug with a single indexed lookup. The
// login path (an UNAUTHENTICATED endpoint) uses it instead of a full List scan
// (IN-01), so a pre-auth caller cannot trigger a full-table read per attempt.
type TenantService interface {
	Create(ctx context.Context, t tenancy.Tenant) (*tenancy.Tenant, error)
	GetByID(ctx context.Context, id string) (*tenancy.Tenant, bool, error)
	GetBySlug(ctx context.Context, slug string) (*tenancy.Tenant, bool, error)
	List(ctx context.Context) ([]tenancy.Tenant, error)
	Delete(ctx context.Context, id string) error
}

// UserService is the consumer-defined data-access interface the API needs for
// users. *tenancy.UserRepo satisfies it.
type UserService interface {
	Create(ctx context.Context, u tenancy.User) (*tenancy.User, error)
	GetByID(ctx context.Context, id string) (*tenancy.User, bool, error)
	// GetByEmailGlobal resolves a user by email IGNORING tenant — the global-identity
	// lookup the member-add path (Phase 22, TEN-06) uses to decide attach-to-existing
	// vs create-new. The phase-20 migration 0009 collision guard guarantees an email
	// maps to at most one users row, so the lookup is unambiguous. found=false means
	// no identity with that email exists yet (a new global user must be created).
	// *tenancy.UserRepo already implements it (used by the auth registry adapter).
	GetByEmailGlobal(ctx context.Context, email string) (*tenancy.User, bool, error)
	ListByTenant(ctx context.Context, tenantID string) ([]tenancy.User, error)
	// SetStatus flips a user's lifecycle status (D-13): the invite-accept path
	// sets a pending user to "active". It is a single-column mutator.
	SetStatus(ctx context.Context, id, status string) error
	// SetRole flips a user's role (BL-05): the admin↔member switch from the
	// user-detail screen. It is a single-column mutator, guarded against
	// demoting the last admin at the handler layer.
	SetRole(ctx context.Context, id, role string) error
	// SetPasswordHash persists the argon2id PHC hash for a user (Phase 19 Plan 05):
	// the invite→set-password redemption sets it when an invitee chooses a local
	// password. It is a single-column mutator; the raw password never reaches it.
	SetPasswordHash(ctx context.Context, id, hash string) error
	Delete(ctx context.Context, id string) error
}

// PasswordHasher is the consumer-defined seam the invite→set-password path uses
// to turn an invitee's chosen plaintext into an argon2id PHC hash WITHOUT the api
// package importing the concrete provider. *auth.LocalPasswordProvider satisfies
// it structurally (it has Hash(string) (string, error)); main.go wires the same
// provider it selects for Identity. It is OPTIONAL on Deps: when nil, the
// set-password branch of invite-accept is unavailable and a supplied password is
// rejected cleanly. The plaintext is hashed and NEVER logged or echoed.
//
// PASSWORD RESET POLICY (T-19-05-RESET): there is deliberately NO self-serve
// password-reset endpoint. Reset is ADMIN-ONLY — an admin re-runs
// `lethe-admin user create --password` or re-invites the user. A self-serve reset
// is DEFERRED until email/SMTP exists; until then the only set-password paths are
// the operator CLI and this one-time invite redemption (no POST .../reset-password
// route is registered — see routes() in server.go).
type PasswordHasher interface {
	Hash(password string) (string, error)
}

// InviteRedeemer is the consumer-defined seam for the ATOMIC invite redemption
// (WR-01). *tenancy.InviteRepo satisfies it. RedeemInvite performs the three
// invite-accept writes — set password hash (when non-nil), flip the user active,
// burn the single-use token — in ONE transaction, so a partial failure can never
// leave the one-time token consumed without the rest of the redeem (or vice
// versa). passwordHash is a *string so the PAT-only no-password accept passes nil
// and the hash column is left untouched.
//
// It is OPTIONAL on Deps: when nil, handleAcceptInvite falls back to the legacy
// non-transactional sequence (set hash → set status → burn) so a build that does
// not wire it still functions, but the wired gateway always sets it. Like the
// session plane, it is NOT part of the five-service nil-panic guard.
type InviteRedeemer interface {
	RedeemInvite(ctx context.Context, userID string, passwordHash *string, tokenID string) error
}

// TokenService is the consumer-defined data-access interface the API needs for
// personal access tokens. *tenancy.TokenRepo satisfies it.
//
// FindByHash resolves a raw token's SHA-256 hash to (token, user, tenant) in one
// lookup. The invite-accept path uses it to redeem an invite token by hash
// without the raw value ever being persisted or logged (D-14); the tenant it
// returns is then matched against the caller's tenant (cross-tenant → 404).
type TokenService interface {
	Create(ctx context.Context, t tenancy.Token) (*tenancy.Token, error)
	GetByID(ctx context.Context, id string) (*tenancy.Token, bool, error)
	ListByUser(ctx context.Context, userID string) ([]tenancy.Token, error)
	// ListByTenant returns every token whose owning user belongs to tenantID, in
	// one query joining through users (tokens carry no tenant column — the same
	// cross-tenant-safe shape GrantRepo.ListByTenant uses). It powers BOTH the
	// admin org-wide token listing AND the per-user token-count aggregation on the
	// users list, so neither needs an N+1 ListByUser-per-user loop.
	ListByTenant(ctx context.Context, tenantID string) ([]tenancy.Token, error)
	FindByHash(ctx context.Context, hash string) (*tenancy.Token, *tenancy.User, *tenancy.Tenant, error)
	Delete(ctx context.Context, id string) error
}

// RepoService is the consumer-defined data-access interface the API needs for
// repositories. *tenancy.RepoRepo satisfies it.
//
// Update mutates a repo's editable fields (upstream URL, upstream auth type,
// encrypted credential) by id; the path is immutable on edit (D-14), so it is
// neither passed nor changed by Update.
type RepoService interface {
	Create(ctx context.Context, repo tenancy.Repo) (*tenancy.Repo, error)
	GetByID(ctx context.Context, id string) (*tenancy.Repo, bool, error)
	ListByTenant(ctx context.Context, tenantID string) ([]tenancy.Repo, error)
	Update(ctx context.Context, repo tenancy.Repo) (*tenancy.Repo, error)
	Delete(ctx context.Context, id string) error
}

// GrantService is the consumer-defined data-access interface the API needs for
// access grants. *tenancy.GrantRepo satisfies it.
//
// ListByTenant powers the user×repo grants matrix from a single fetch (D-08): a
// grant carries no tenant column, so the data-access layer joins through repos
// (WHERE rp.tenant_id = $1), which makes it cross-tenant-safe. ListByRepo backs
// the repo-detail grants tab.
type GrantService interface {
	Create(ctx context.Context, g tenancy.Grant) (*tenancy.Grant, error)
	ListByUser(ctx context.Context, userID string) ([]tenancy.Grant, error)
	ListByTenant(ctx context.Context, tenantID string) ([]tenancy.Grant, error)
	ListByRepo(ctx context.Context, repoID string) ([]tenancy.Grant, error)
	Delete(ctx context.Context, id string) error
}

// MembershipService is the consumer-defined seam between the API and the
// user_tenants membership DAL (migration 0009, Phase 20). *tenancy.MembershipRepo
// satisfies it structurally. It feeds two AUTH-18/AUTH-19 surfaces:
//
//   - ListTenantsForUser backs the /me memberships list and the in-app tenant
//     switcher's data source: every tenant the caller belongs to, each carrying
//     the PER-MEMBERSHIP role (TEN-03), ordered by slug.
//   - GetRole is the membership check the switch endpoint (handleSwitchActiveTenant)
//     runs BEFORE mutating the session's active tenant: a non-member tenant_id is
//     refused with no oracle (404), so a user can only ever switch into a tenant
//     they actually belong to.
//
// Audit-style OPTIONALITY: Memberships is nil-tolerant on Deps. A nil service
// means /me omits the tenants list (returning active_tenant_id only) and the
// switch endpoint fails CLEANLY (503), never a panic — so a build that does not
// wire the membership plane (e.g. the single-tenant gateway) still serves the
// rest of the API. Like Audit/MappingConfig, it is NOT part of the five-service
// nil-panic guard.
type MembershipService interface {
	// ListTenantsForUser returns the tenants the user belongs to, each enriched
	// with the per-membership role, ordered by slug. An empty slice (not an error)
	// for a user with no memberships.
	ListTenantsForUser(ctx context.Context, userID string) ([]tenancy.TenantMembership, error)
	// GetRole returns the per-membership role for a (user, tenant) pair. The bool
	// reports whether the membership EXISTS: no membership -> ("", false, nil); a
	// membership -> (role, true, nil). This is the membership check the switch
	// endpoint runs before mutating the active tenant AND the per-target
	// authorization check loadUserScoped runs for every user-targeting handler
	// (Phase 22, TEN-05): a non-member target is indistinguishable from an absent
	// one (no existence oracle).
	GetRole(ctx context.Context, userID, tenantID string) (string, bool, error)
	// ListUsersForTenant is the membership-based member list (Phase 22, TEN-05):
	// the user_tenants ⋈ users join scoped to tenantID. Per the 20-02 return-shape
	// contract, each returned User has its Role OVERWRITTEN with the PER-MEMBERSHIP
	// role (user_tenants.role), NOT the legacy users.role column — so the member
	// list/counts and the admin-count surface the role in THIS tenant. It is the
	// source for handleListUsers, the handleStats member set, the handleListTokens
	// org-wide owner map, and countActiveAdmins. An empty slice (not an error) when
	// the tenant has no members.
	ListUsersForTenant(ctx context.Context, tenantID string) ([]tenancy.User, error)
	// Add attaches a user to a tenant with a role (the member-add primitive,
	// consumed by 22-02). It is an UPSERT: re-adding an existing membership updates
	// its role rather than erroring. An empty role defaults to "member", mirroring
	// the real *tenancy.MembershipRepo.Add. Defined here interface-first so 22-02
	// (member add) builds against a ready contract.
	Add(ctx context.Context, m tenancy.Membership) (*tenancy.Membership, error)
	// Remove detaches exactly ONE membership — the (user, tenant) pair — leaving
	// the global identity and the user's other-tenant memberships untouched (the
	// member-remove primitive, consumed by 22-02). A missing pair is a no-op (no
	// error), so a double-remove is idempotent. It does NOT delete the user row.
	Remove(ctx context.Context, userID, tenantID string) error
}

// AuditService is the consumer-defined seam between the API and the queryable
// audit store. *audit.AuditRepo satisfies it. Record persists one mgmt-plane
// event (called fail-open at every mutation site — D-05/D-06); List returns a
// tenant-scoped, newest-first, cursor-paged page for the audit screen and the
// CSV/JSON export (D-15/D-18).
//
// Audit is OPTIONAL on Deps: a nil Audit means the audit hooks are no-ops and
// the list/export endpoints return an empty page (fail-open, D-06), so a
// single-tenant build can omit it without panicking at construction.
type AuditService interface {
	Record(ctx context.Context, e audit.Event) error
	List(ctx context.Context, tenantID string, f audit.Filter) ([]audit.Event, error)
}

// MappingService is the consumer-defined seam between the API and the per-repo
// mapping-config + bijection surface (Phase 17, D-02/D-07/D-08/D-09). It is the
// OPTIONAL mapping plane: a concrete adapter is assembled in main.go (Plan 02)
// over the mapcfg.MapcfgRepo (config/stats persistence) and the engine.Registry's
// per-tenant store view (the list/reveal entry accessors). Defining it HERE keeps
// internal/api buildable standalone — the api package never imports the gateway
// wiring, only this consumer interface plus the mapcfg/types value types.
//
// The interface is split across two concerns, both keyed on (tenant_id, repo_id):
//
//   - Config/Stats persistence (GetConfig/UpsertConfig/GetStats), satisfied
//     directly by *mapcfg.MapcfgRepo. repoID is a *string so a nil value selects
//     the ORG-DEFAULT row (repo_id IS NULL); a non-nil value selects the per-repo
//     override row. GetConfig returns found=false when no row exists — the
//     row-presence "using org defaults" indicator (D-02/SC#1).
//   - The per-repo mapping-entry accessors (ListEntries/RevealEntry), which wrap
//     the per-tenant engine.Store view's List/GetReverse. ListEntries returns the
//     bijection entries the MASKED list renders (the handler copies only
//     fake+category, NEVER original); RevealEntry resolves ONE fake back to its
//     original for the admin-only, audit-logged reveal endpoint (D-08).
//
// Audit-style OPTIONALITY: MappingConfig is nil-tolerant on Deps. A nil service
// means the mapping endpoints fail CLEANLY with 503 (service unavailable), never
// a panic — so a build that does not wire the mapping plane (e.g. the
// single-tenant gateway) still serves the rest of the API.
type MappingService interface {
	// GetConfig returns the persisted config row for (tenantID, repoID). repoID
	// nil selects the org-default row. found=false means no row exists (the
	// inheritance indicator).
	GetConfig(ctx context.Context, tenantID string, repoID *string) (*mapcfg.Config, bool, error)
	// UpsertConfig writes (inserts or updates) the config row for (tenantID,
	// repoID). repoID nil targets the org-default row.
	UpsertConfig(ctx context.Context, tenantID string, repoID *string, cfg mapcfg.Config) error
	// GetStats returns the per-repo substitution stats. found=false means none
	// have accumulated yet.
	GetStats(ctx context.Context, tenantID, repoID string) (*mapcfg.Stats, bool, error)
	// ListEntries returns the per-tenant bijection entries (Original/Fake/Category)
	// the masked list renders. The handler NEVER serializes Original — it maps each
	// entry to a masked DTO. The bijection has no repo dimension (the per-tenant
	// store view is shared), so repoID is accepted for scoping symmetry/audit but
	// the entries are tenant-wide.
	ListEntries(ctx context.Context, tenantID, repoID string) ([]types.Entry, error)
	// RevealEntry resolves ONE fake back to its original (the admin-only reveal,
	// D-08). found=false when the fake is unknown. This is the ONLY method that
	// surfaces a real original, and its single caller records mapping.reveal to the
	// audit store.
	RevealEntry(ctx context.Context, tenantID, repoID, fake string) (original string, found bool, err error)
}

// Deps carries everything NewServer needs: the five tenant-scoped services
// (satisfied by the tenancy repos) plus authentication wiring.
//
// Authentication is supplied in one of two ways:
//   - Resolver set, Middleware nil: the gateway's shared auth.Middleware is
//     used, driven by the given auth.TokenResolver. This is the common case for
//     the orchestrator, which passes its *tenancy.TokenRepo (it satisfies
//     auth.TokenResolver).
//   - Middleware set: the given middleware is applied verbatim. It must populate
//     the request context with an *auth.Principal retrievable via
//     auth.FromContext. When Middleware is set, Resolver is ignored.
//
// Logger is optional; when nil, output is discarded so handlers never panic on
// a nil logger and nothing is emitted by default. The logger is only ever given
// non-secret text — never a raw token or a hash.
type Deps struct {
	Tenants TenantService
	Users   UserService
	Tokens  TokenService
	Repos   RepoService
	Grants  GrantService

	// Audit is the OPTIONAL audit store seam (D-07). When nil, every audit hook
	// is a no-op and GET /api/v1/audit{,/export} return an empty page — fail-open
	// (D-06), so a build without a Postgres audit store still serves the API. It
	// is deliberately NOT part of the five-service nil-panic guard in newServer.
	Audit AuditService

	// Memberships is the OPTIONAL user_tenants membership seam (Phase 20/21,
	// AUTH-18/AUTH-19). When set, GET /me returns the caller's memberships
	// (tenants[]{id,slug,name,role}) and POST /api/v1/me/active-tenant can
	// membership-check + switch the session's active tenant. When nil, /me omits
	// the tenants list (active_tenant_id only) and the switch endpoint fails
	// CLEANLY with 503 (never a panic), so a build that does not wire the
	// membership plane still serves the rest of the API. *tenancy.MembershipRepo
	// satisfies it structurally. Like Audit/MappingConfig, it is NOT part of the
	// five-service nil-panic guard.
	Memberships MembershipService

	// MappingConfig is the OPTIONAL per-repo mapping-config + bijection seam
	// (Phase 17, D-02/D-07/D-08/D-09). When nil, the seven mapping endpoints fail
	// CLEANLY with 503 (never a panic), so a build that does not wire the mapping
	// plane still serves the rest of the API. The concrete adapter is assembled in
	// main.go (Plan 02) over mapcfg.MapcfgRepo + the engine.Registry per-tenant
	// store view. Like Audit, it is NOT part of the five-service nil-panic guard.
	MappingConfig MappingService

	// Suggest is the OPTIONAL intelligent mapping-suggestion seam: it bridges the
	// internal/inspect advisory pipeline into the management API so the admin
	// console can request a server-side mapping proposal for a repo
	// (POST .../mapping/suggest) and freeze approved suggestions into the live
	// per-tenant store (POST .../mapping/freeze). When nil, the two suggest
	// endpoints fail CLEANLY with 503 (never a panic), so a build that does not
	// wire the suggest plane still serves the rest of the API. The concrete adapter
	// is assembled in the gateway's main.go over the bare-mirror cache (for
	// repo materialization) + the engine.Registry (for the per-tenant engine +
	// store). Like Audit/MappingConfig, it is NOT part of the five-service
	// nil-panic guard.
	Suggest SuggestService

	// MappingInvalidator is the OPTIONAL cache-invalidation seam the freeze handler
	// uses to make a newly-frozen mapping LIVE for the next clone (Phase 26 Plan 02,
	// Task 2). After a successful inspect.Freeze, handleFreezeMapping calls
	// InvalidateRepo (nil-guarded) so the repo's per-(tenant,repo) cache is cleared
	// and the next clone rebuilds from the new table — closing FRONT 1 end-to-end on
	// the REST API (API-01). When nil, the freeze still SUCCEEDS (200) with no eager
	// wipe: the store-content-tag fingerprint rotation (Task 1) still forces a
	// rebuild on the next slow-path Get, so a build without the cache wired degrades
	// cleanly. The concrete adapter is assembled in main.go over the *cache.Cache.
	// Like Audit/MappingConfig/Suggest, it is NOT part of the five-service nil-panic
	// guard.
	MappingInvalidator MappingInvalidator

	// Ignore is the OPTIONAL per-repo "letheignore" seam: the persisted set of
	// glob patterns the suggest pipeline skips during analysis (vendored deps,
	// lockfiles, Dockerfiles, generated code). It powers GET/PUT
	// /api/v1/repos/{id}/letheignore AND is loaded by handleSuggestMapping to feed
	// inspect.Options.IgnoreGlobs. When nil, the two letheignore endpoints fail
	// CLEANLY with 503 (never a panic) and the suggest run defaults to no globs —
	// so a build that does not wire the management plane still serves the rest of
	// the API and suggest still works. The concrete *letheignore.Store is assembled
	// in main.go over the SAME shared pool. Like Audit/MappingConfig/Suggest, it is
	// NOT part of the five-service nil-panic guard.
	Ignore IgnoreService

	// PushVerification is the OPTIONAL held-push review seam (Phase 29:
	// PUSH-01/02/03 + API-01): it exposes the maturity-gated push-side
	// verification loop — read the derived LOW/HIGH level, list the held
	// pushes with the revealed fake→real diff, approve (out-of-band gateway
	// replay with fresh credentials) and reject — plus the freeze-side
	// maturity-signal stamps the freeze handler calls. When nil, the four
	// push-verification endpoints fail CLEANLY with 503 (never a panic) and
	// the freeze handler records no signals, so a build that does not wire
	// the push-verification plane (api-standalone / single-tenant) still
	// serves the rest of the API. The concrete adapter is assembled in the
	// gateway's main.go over the pushverify store + the gateway forward/
	// reject seam + the repoRepo/credKey fresh upstream-auth resolution. Like
	// Audit/MappingConfig/Suggest, it is NOT part of the five-service
	// nil-panic guard.
	PushVerification PushVerificationService

	// Resolver authenticates PATs for the built-in auth.Middleware. Used only
	// when Middleware is nil. *tenancy.TokenRepo satisfies auth.TokenResolver.
	Resolver auth.TokenResolver
	// Middleware, when non-nil, overrides the built-in authentication
	// middleware. It must attach an *auth.Principal via auth.FromContext.
	Middleware func(http.Handler) http.Handler

	// --- Console session auth (Phase 19, Plan 04) ---
	//
	// Sessions + Identity + PrincipalResolver are the OPTIONAL human-session
	// plane. When ALL THREE are set, newServer builds auth.DualMiddleware (session
	// cookie OR PAT bearer) for /api/v1/* and registers the login/logout/csrf
	// endpoints; when ANY is nil, newServer falls back to the PAT-only
	// auth.Middleware and the three auth endpoints return 503 (never a panic), so a
	// single-tenant / session-disabled build still serves the rest of the API.
	// Like Audit/MappingConfig, they are NOT part of the five-service nil-panic
	// guard.
	//
	// Sessions issues/validates/revokes server-side sessions; Identity verifies a
	// (tenant,email,password) into an auth.Identity; PrincipalResolver resolves a
	// validated session's user id into the (user, tenant) the DualMiddleware
	// session branch needs to build a Principal. The CookieCfg carries the (tiny)
	// cookie policy — its zero value is the SECURE production default; main.go
	// flips InsecureCookies only behind an explicit dev opt-in.
	Sessions          *auth.SessionService
	Identity          auth.IdentityProvider
	PrincipalResolver auth.PrincipalResolver
	CookieCfg         auth.CookieConfig

	// PasswordLoginEnabled mirrors Identity.SupportsPasswordLogin() captured at
	// boot in main.go (the api package stays env-free). It is surfaced on the
	// /settings DTO as `password_login_enabled` so the console can choose between
	// the password form and the neutral password-sign-in-disabled notice (no SSO
	// UI ships; owner decision 2026-06-12). Meaningful only when Identity is set.
	PasswordLoginEnabled bool

	// PasswordHasher is the OPTIONAL seam the invite→set-password redemption uses to
	// hash an invitee's chosen password into an argon2id PHC string (Phase 19 Plan
	// 05). main.go wires the SAME local-password provider it selects for Identity
	// (*auth.LocalPasswordProvider satisfies it structurally). When nil, a password
	// supplied to invite-accept is rejected cleanly (the redeem still works for the
	// PAT-only no-password path). Like the session plane, it is NOT part of the
	// five-service nil-panic guard.
	PasswordHasher PasswordHasher

	// TrustProxyHeaders gates whether the login path honors X-Forwarded-For when
	// recording a session's client_ip (WR-05). It defaults to FALSE: a client can
	// forge XFF directly, so by default the immediate peer (RemoteAddr) is used and
	// the recorded provenance is non-spoofable. Set true ONLY when the gateway sits
	// behind a trusted ingress/proxy that rewrites XFF (the env read happens in
	// main.go via LETHE_TRUST_PROXY_HEADERS and is passed in, keeping this package
	// env-free). client_ip is forensic metadata only — never an authz input.
	TrustProxyHeaders bool

	// InviteRedeem is the OPTIONAL atomic invite-redeem seam (WR-01): it runs the
	// set-hash + activate + burn-token writes in ONE transaction so a partial
	// failure cannot break the invite token's single-use property. main.go wires
	// *tenancy.InviteRepo over the SAME shared pool. When nil, handleAcceptInvite
	// falls back to the legacy non-transactional sequence. Like the session plane,
	// it is NOT part of the five-service nil-panic guard.
	InviteRedeem InviteRedeemer

	// AllowSelfProvision gates the tenant lifecycle endpoints (POST/DELETE
	// /api/v1/tenants). It defaults to false: there is no platform-admin tier on
	// this tenant-authenticated API, so leaving it off prevents any tenant-admin
	// from self-provisioning or deleting tenants; lifecycle is managed
	// out-of-band via the lethe-admin CLI or the GitOps reconciler, both of which
	// require DB/host authority. Set true only for setups that deliberately want
	// API-driven self-service (the original admin-gated behavior). The env read
	// happens in main.go and is passed in, keeping this package env-free.
	AllowSelfProvision bool

	// --- Settings facts (D-07, MGMT-03) ---
	//
	// GET /api/v1/settings reports the gateway's effective configuration. Every
	// value below is CAPTURED AT BOOT in main.go and passed in here; the handler
	// reads only these fields and NEVER re-reads os.Getenv at request time
	// (success criterion #1). This is the same "env read in main.go, passed in"
	// discipline as AllowSelfProvision — the api package stays env-free.
	//
	// PublicURL is the operator-facing base URL of the gateway (from its boot
	// env). GitListener / ManagementListener are the resolved listen addresses
	// for the git smart-HTTP proxy and the management API. TLSMode is a non-secret
	// description string (the locked "TLS terminated at ingress" copy when a cert
	// + key are configured, else a plain-HTTP description). TokenDefaultExpiry and
	// TokenRotationReminder are honest, static token-policy descriptions (no
	// backend policy field exists yet — D-07 Claude's-discretion). None of these
	// is secret.
	PublicURL             string
	GitListener           string
	ManagementListener    string
	TLSMode               string
	TokenDefaultExpiry    string
	TokenRotationReminder string

	// MappingPreviewSecret is the OPTIONAL master secret (LETHE_SECRET bytes)
	// threaded from main.go so the dry-run preview's THROWAWAY engine derives the
	// SAME per-tenant secret the gateway uses (engine.DeriveTenantSecret) — making
	// the preview's illustrative fake values agree with what a real clone would
	// produce. It is used ONLY to seed the throwaway, non-persisting preview engine;
	// it is NEVER logged and NEVER touches the production bijection store. When
	// absent (nil/empty), the preview falls back to a fixed throwaway secret: the
	// preview stays deterministic and persists nothing, only the specific fake
	// values become illustrative rather than gateway-identical (D-09 is about no
	// persistence + the 413 gate, not about matching the live fakes byte-for-byte).
	MappingPreviewSecret []byte

	// CredentialKey is the DERIVED upstream-credential key (crypto.DeriveCredentialKey
	// of LETHE_SECRET), threaded in from main.go so repo create/edit can encrypt a
	// token credential with the SAME key the gateway resolver decrypts with. The
	// raw LETHE_SECRET master NEVER enters this package — only the derived key
	// (T-15-28). It is required only for the token-credential write path; when
	// absent, a token-credential create fails closed with a 500.
	CredentialKey []byte

	// Logger is optional; nil discards all log output.
	Logger *log.Logger
}

// server holds the resolved dependencies and serves the routed mux.
type server struct {
	deps    Deps
	handler http.Handler
}

// NewServer wires the management REST API plus the embedded admin-console SPA
// and returns an http.Handler. The /api/v1 routes are authenticated; the SPA
// shell and its static assets are served un-authenticated (D-04). It panics if
// any of the five services is nil, if neither Resolver nor Middleware is
// provided, or if the embedded console FS cannot be rooted at dist/ — all
// programmer/build errors that must surface at startup.
func NewServer(deps Deps) http.Handler {
	// Root the embedded console FS at its dist/ directory so the SPA file server
	// serves paths relative to the build output. A failure here is a build error
	// (the embed directive guarantees dist/ exists), so it is fatal at startup.
	distFS, err := fs.Sub(console.ConsoleFS, "dist")
	if err != nil {
		panic(fmt.Errorf("api: spa embed: %w", err))
	}
	return newServer(deps, distFS)
}

// newServer is the internal constructor that composes the outer (un-wrapped) SPA
// mux with the inner auth-wrapped API mux over a caller-supplied SPA file system
// (already rooted at dist/). NewServer supplies the embedded console FS; tests
// inject a synthetic dist FS so the SPA behaviour is exercised without a real
// Vite build.
func newServer(deps Deps, distFS fs.FS) http.Handler {
	if deps.Tenants == nil || deps.Users == nil || deps.Tokens == nil || deps.Repos == nil || deps.Grants == nil {
		panic("api: NewServer requires all five services (tenants, users, tokens, repos, grants)")
	}
	if deps.Middleware == nil && deps.Resolver == nil {
		panic("api: NewServer requires either Deps.Middleware or Deps.Resolver")
	}
	if deps.Logger == nil {
		deps.Logger = log.New(io.Discard, "", 0)
	}

	s := &server{deps: deps}

	// sessionsEnabled reports whether the full human-session plane is wired. ALL
	// THREE deps must be present; a partial wiring falls back to PAT-only so a
	// half-configured build never half-authenticates.
	sessionsEnabled := deps.Sessions != nil && deps.Identity != nil && deps.PrincipalResolver != nil

	// Inner mux: the API routes, wrapped in the authentication middleware so every
	// /api/v1 handler still runs behind authentication (D-03). When the session
	// plane is wired, the wrapper is auth.DualMiddleware (session cookie OR PAT
	// bearer); otherwise it is the PAT-only auth.Middleware exactly as before.
	inner := http.NewServeMux()
	s.routes(inner)
	// logout + csrf are session-authenticated: they run BEHIND the auth wrapper.
	// (login is registered on the OUTER mux below — it is how you get a session.)
	inner.HandleFunc("POST /api/v1/auth/logout", s.handleLogout)
	inner.HandleFunc("GET /api/v1/auth/csrf", s.handleCSRF)

	mw := deps.Middleware
	if mw == nil {
		if sessionsEnabled {
			// AUTH-20 / TEN-03: stamp the PAT Principal's role from the membership for
			// the TOKEN's tenant (consistent with the session path) by wiring the
			// membership resolver into the MANAGEMENT DualMiddleware ONLY. The git-proxy
			// auth.Middleware (cmd/lethe-gateway/main.go) does NOT get this resolver, so
			// the data-plane PAT behavior is byte-unchanged and a PAT stays pinned to its
			// token tenant. deps.Memberships.GetRole structurally satisfies
			// auth.MembershipRoleResolver; a nil resolver is ignored (legacy role kept).
			dualOpts := []auth.Option{auth.WithLogger(deps.Logger)}
			if deps.Memberships != nil {
				dualOpts = append(dualOpts, auth.WithMembershipRoles(deps.Memberships))
			}
			mw = auth.DualMiddleware(deps.Resolver, deps.Sessions, deps.PrincipalResolver, dualOpts...)
		} else {
			mw = auth.Middleware(deps.Resolver, auth.WithLogger(deps.Logger))
		}
	}
	wrapped := mw(inner)

	// SPA shell handler, served WITHOUT auth (D-04). A construction failure means
	// the embedded dist/ has no index.html — a build error, surfaced as a panic
	// to preserve NewServer's panic-on-programmer-error contract.
	spa, err := newSPAHandler(distFS, deps.Logger)
	if err != nil {
		panic(fmt.Errorf("api: spa embed: %w", err))
	}

	// Outer mux: NOT auth-wrapped. The /api/ prefix is delegated to the
	// auth-wrapped inner handler; Go 1.22 longest-prefix precedence guarantees
	// /api/v1/... is never shadowed by the GET / SPA catch-all. Everything else
	// is served by the un-authenticated SPA shell — mirroring the gateway's
	// /healthz+/readyz auth-exemption pattern (cmd/lethe-gateway/main.go).
	outer := http.NewServeMux()
	// POST /api/v1/auth/login is UNAUTHENTICATED — it is how a human OBTAINS a
	// session, so it MUST run BEFORE the auth wrapper. Registering the exact path
	// on the outer mux carves it out: Go 1.22 longest-pattern precedence routes
	// this specific path here while every other /api/v1/... path still falls to
	// the auth-wrapped inner handler below. The handler itself fails closed (503)
	// when the session plane is not wired, so the carve-out never bypasses auth on
	// a real endpoint (login is the only un-authed API route). Login is
	// CSRF-exempt (there is no session yet) by virtue of running outside the
	// session middleware.
	outer.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	outer.Handle("/api/", wrapped)
	outer.Handle("/", spa)

	s.handler = outer
	return s
}

// ServeHTTP delegates to the wired, middleware-wrapped mux.
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// routes registers every API route on the (inner) mux using Go 1.22 method+path
// patterns. The auth middleware wraps this whole mux, so every handler can
// assume an authenticated Principal in context. The SPA shell is served by a
// separate, un-wrapped outer mux composed in newServer (D-04).
func (s *server) routes(mux *http.ServeMux) {
	// Me — the authenticated caller's own identity (read-only, any role).
	mux.HandleFunc("GET /api/v1/me", s.handleMe)

	// Switch the session's active tenant (AUTH-19 / TEN-04). This route lives on
	// the INNER, DualMiddleware-wrapped mux, so the unsafe POST inherits the CSRF
	// gate (VerifyCSRF) automatically — a missing/wrong X-CSRF-Token is a 403
	// BEFORE the handler runs. The handler additionally refuses a PAT caller and
	// membership-checks the target tenant. Do NOT register it on the outer
	// (unauthenticated) mux.
	mux.HandleFunc("POST /api/v1/me/active-tenant", s.handleSwitchActiveTenant)

	// Stats + settings — read-only org dashboards (any authenticated user; D-06/D-07).
	mux.HandleFunc("GET /api/v1/stats", s.handleStats)
	mux.HandleFunc("GET /api/v1/settings", s.handleSettings)

	// Tenants.
	mux.HandleFunc("POST /api/v1/tenants", s.handleCreateTenant)
	mux.HandleFunc("GET /api/v1/tenants", s.handleListTenants)
	mux.HandleFunc("GET /api/v1/tenants/{id}", s.handleGetTenant)
	mux.HandleFunc("DELETE /api/v1/tenants/{id}", s.handleDeleteTenant)

	// Users.
	mux.HandleFunc("POST /api/v1/users", s.handleCreateUser)
	mux.HandleFunc("GET /api/v1/users", s.handleListUsers)
	mux.HandleFunc("GET /api/v1/users/{id}", s.handleGetUser)
	mux.HandleFunc("PATCH /api/v1/users/{id}", s.handlePatchUser)
	mux.HandleFunc("DELETE /api/v1/users/{id}", s.handleRemoveUser)

	// Tokens.
	mux.HandleFunc("POST /api/v1/tokens", s.handleCreateToken)
	mux.HandleFunc("GET /api/v1/tokens", s.handleListTokens)
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", s.handleDeleteToken)

	// Repos.
	mux.HandleFunc("POST /api/v1/repos", s.handleCreateRepo)
	mux.HandleFunc("GET /api/v1/repos", s.handleListRepos)
	mux.HandleFunc("GET /api/v1/repos/{id}", s.handleGetRepo)
	mux.HandleFunc("PATCH /api/v1/repos/{id}", s.handleEditRepo)
	mux.HandleFunc("DELETE /api/v1/repos/{id}", s.handleDeleteRepo)

	// Grants.
	mux.HandleFunc("POST /api/v1/grants", s.handleCreateGrant)
	mux.HandleFunc("GET /api/v1/grants", s.handleListGrants)
	mux.HandleFunc("DELETE /api/v1/grants/{id}", s.handleDeleteGrant)

	// Mapping — per-repo mapping config, dry-run preview, the MASKED bijection
	// list, and the admin-only per-row reveal (Phase 17, D-02/D-07/D-08/D-09).
	// Every handler is admin-gated (requireAdmin immediately after principal);
	// the masked list NEVER carries an original (mappingEntryDTO omits it by
	// type, UI-15); only the reveal endpoint returns ONE original and records
	// mapping.reveal to the audit store; the preview gates >50 lines at 413
	// BEFORE any anonymization and persists nothing to the production bijection.
	mux.HandleFunc("GET /api/v1/repos/{id}/mappings", s.handleListMappings)
	mux.HandleFunc("POST /api/v1/repos/{id}/mappings/{entryId}/reveal", s.handleRevealMapping)
	mux.HandleFunc("POST /api/v1/repos/{id}/mapping/preview", s.handleMappingPreview)
	mux.HandleFunc("GET /api/v1/repos/{id}/mapping/config", s.handleGetRepoMappingConfig)
	mux.HandleFunc("PUT /api/v1/repos/{id}/mapping/config", s.handleSetRepoMappingConfig)
	mux.HandleFunc("GET /api/v1/mapping/defaults", s.handleGetOrgDefaults)
	mux.HandleFunc("PUT /api/v1/mapping/defaults", s.handleSetOrgDefaults)

	// Mapping suggestion — server-side `inspect` advisory pipeline (intelligent
	// mapping proposal) + freeze-into-store. Both admin-gated and tenant-scoped;
	// suggest materializes an ephemeral HEAD work tree from the repo's cached bare
	// mirror and runs inspect.Inspect with the tenant's REAL engine; freeze applies
	// the admin-approved proposal to the live per-tenant store. Audited as
	// mapping.suggest / mapping.suggest.approved.
	mux.HandleFunc("POST /api/v1/repos/{id}/mapping/suggest", s.handleSuggestMapping)
	mux.HandleFunc("POST /api/v1/repos/{id}/mapping/freeze", s.handleFreezeMapping)
	// Whole-repo preview (PREV-01 / SC4): materialize the REAL upstream work tree,
	// apply the frozen table over a THROWAWAY store (production store read-only), and
	// return the bounded, MASKED changed-file/line ranges the next clone produces.
	// Admin-only, active-tenant, tenant-scoped — same guard order as freeze. Audited
	// as mapping.preview.repo. NOT the ≤50-line snippet endpoint (that is /preview).
	mux.HandleFunc("POST /api/v1/repos/{id}/mapping/preview/repo", s.handleRepoMappingPreview)

	// Push verification — the held-push review loop (Phase 29: PUSH-01/02/03 +
	// API-01). All four are admin-gated and tenant-scoped over the OPTIONAL
	// PushVerificationService seam (nil ⇒ 503): read the derived LOW/HIGH
	// level, list held pushes oldest-first with the revealed fake→real diff
	// (the deliberate admin-gated inversion of the masked clone preview), and
	// approve/reject with the HUMAN decision audited api-side as
	// git.push.approved / git.push.rejected (maturity in Detail). The two
	// mutations additionally require an active (non-suspended) tenant.
	mux.HandleFunc("GET /api/v1/repos/{id}/push/maturity", s.handleGetPushMaturity)
	mux.HandleFunc("GET /api/v1/repos/{id}/push/pending", s.handleListPendingPushes)
	mux.HandleFunc("POST /api/v1/repos/{id}/push/pending/{pushId}/approve", s.handleApprovePush)
	mux.HandleFunc("POST /api/v1/repos/{id}/push/pending/{pushId}/reject", s.handleRejectPush)

	// Letheignore — the per-repo analysis-time skip list (glob patterns the
	// suggest pipeline ignores). Both admin-gated and tenant-scoped, mirroring the
	// mapping-config RBAC: GET reads the sorted pattern set, PUT replaces it
	// (PUT-replace semantics) and is additionally blocked for a suspended org. The
	// patterns are fed into inspect.Options.IgnoreGlobs by the suggest handler.
	mux.HandleFunc("GET /api/v1/repos/{id}/letheignore", s.handleGetLetheignore)
	mux.HandleFunc("PUT /api/v1/repos/{id}/letheignore", s.handleSetLetheignore)

	// Audit — admin-only, tenant-scoped, cursor-paged (D-15/D-17/D-18). The
	// export streams CSV (formula-injection-sanitized) or valid JSON (D-16).
	mux.HandleFunc("GET /api/v1/audit", s.handleListAudit)
	mux.HandleFunc("GET /api/v1/audit/export", s.handleExportAudit)

	// Invites — admin mints a pending user + one-time invite token (D-13/D-14);
	// the recipient redeems it to flip pending -> active (logs user.invite.accepted).
	mux.HandleFunc("POST /api/v1/users/invite", s.handleInvite)
	mux.HandleFunc("POST /api/v1/invites/accept", s.handleAcceptInvite)
}
