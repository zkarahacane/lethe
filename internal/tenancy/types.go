// Package tenancy defines the multi-tenant management-plane domain model and
// its Postgres-backed data-access layer (Phase 8 — Tenancy Foundation).
//
// A Tenant is a Team/Org. Users belong to a tenant; Tokens (built-in PATs)
// authenticate a user; Repos are owned by a tenant; Grants bind a user to a
// repo with a read/write Permission. These entities live in Postgres only —
// the bbolt mapping backend stays a mapping-only single-tenant escape hatch.
//
// This package is STRICTLY ADDITIVE in Phase 8: it defines the contract that
// Phase 9 (tenant-scoped store/engine), Phase 10 (repo registry), Phase 11
// (PAT auth), and Phase 12 (RBAC grants) consume. Nothing here is wired into
// the running engine, gateway, or cmd/* yet.
//
// Errors are wrapped "tenancy: %w" per the CLAUDE.md convention.
package tenancy

import (
	"fmt"
	"time"
)

// Permission is the access level a Grant confers on a (user, repo) pair.
type Permission string

const (
	// PermissionRead allows clone (anonymized read). Required to clone (Phase 12).
	PermissionRead Permission = "read"
	// PermissionWrite allows push (deanonymized write). Required to push (Phase 12).
	PermissionWrite Permission = "write"
)

// Valid reports whether p is one of the recognized permissions. The DB CHECK
// constraint enforces the same set; this is the application-side gate.
func (p Permission) Valid() bool {
	return p == PermissionRead || p == PermissionWrite
}

// ParsePermission validates and returns a Permission from its string form.
// Returns a wrapped error for any value outside {read, write}.
func ParsePermission(s string) (Permission, error) {
	p := Permission(s)
	if !p.Valid() {
		return "", fmt.Errorf("tenancy: invalid permission %q (want \"read\" or \"write\")", s)
	}
	return p, nil
}

// Tenant is a Team/Org — the top-level isolation boundary. The slug is the
// stable, URL-safe identifier used in routing (/<tenant>/<repo>, Phase 10);
// id is the internal opaque primary key referenced by FKs.
//
// Status is the org-lifecycle soft flag (Phase 16, D-10): one of
// {"active", "suspended"}. Suspension is a soft flag, never a delete — the
// gateway resolver returns 403 for a suspended tenant and re-activation restores
// access with no data loss. Enforced by the tenants.status CHECK constraint.
type Tenant struct {
	ID        string
	Slug      string
	Name      string
	Status    string
	CreatedAt time.Time
}

// User belongs to exactly one Tenant. Email is unique within the tenant. Role
// is a coarse label ("admin"/"member"); fine-grained access is governed by
// Grants, not Role, in v2 core.
//
// Status is the invite-flow soft flag (Phase 16, D-13): one of
// {"active", "pending"}. An invited user is created "pending" and flips to
// "active" when they redeem the invite token (D-14). Enforced by the
// users.status CHECK constraint.
//
// DefaultTenantID is the global identity's default tenant (TEN-02), the
// users.default_tenant_id nullable FK added by migration 0009. "" represents a
// SQL NULL — the FK is ON DELETE SET NULL, so a user whose default tenant is
// deleted keeps the global identity and simply has no default until one is
// re-chosen. 0009 backfilled it from each user's tenant_id. This is the
// EXPAND-contract relationship: TenantID/Role below are the legacy single-tenant
// columns the running gateway still reads — they are NOT removed here; the
// per-membership role lives in user_tenants (see Membership) and the
// destructive CONTRACT step (dropping TenantID/Role) is a later phase.
type User struct {
	ID       string
	TenantID string
	Email    string
	Role     string
	Status   string
	// DefaultTenantID is users.default_tenant_id (nullable FK ON DELETE SET
	// NULL). "" == SQL NULL. Backfilled from TenantID in 0009; TenantID stays
	// live until the CONTRACT migration.
	DefaultTenantID string
	CreatedAt       time.Time
}

// Token is a built-in Personal Access Token authenticating a User. Only the
// SHA-256 hash of the raw value is persisted (TokenHash); the raw value is
// returned exactly once at creation and never stored. Scopes is an optional
// capability list (semantics defined in Phase 11). ExpiresAt and LastUsedAt
// are nil when unset.
type Token struct {
	ID         string
	UserID     string
	TokenHash  string
	Name       string
	Scopes     []string
	ExpiresAt  *time.Time
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// Expired reports whether the token has a non-nil ExpiresAt in the past
// relative to now. Tokens with no expiry never expire.
func (t *Token) Expired(now time.Time) bool {
	return t.ExpiresAt != nil && !t.ExpiresAt.After(now)
}

// UpstreamAuthType is how the gateway authenticates to a repo's real upstream
// (Phase 15 — Upstream Auth). It mirrors the Permission enum shape and is
// enforced by the repos.upstream_auth_type CHECK constraint.
type UpstreamAuthType string

const (
	// UpstreamAuthPublic is the default: no credential, the upstream is fetched
	// anonymously over HTTPS (unchanged pre-Phase-15 behavior).
	UpstreamAuthPublic UpstreamAuthType = "public"
	// UpstreamAuthToken authenticates with an HTTPS PAT held (encrypted) in
	// Repo.UpstreamCredential and injected by the gateway at clone/push time.
	UpstreamAuthToken UpstreamAuthType = "token"
	// UpstreamAuthSSHKey is RESERVED for forward-compat (D-02). No UI exposes it
	// and no SSH transport is built this phase; the value exists only so a later
	// migration need not relax the CHECK constraint.
	UpstreamAuthSSHKey UpstreamAuthType = "ssh_key"
)

// Valid reports whether t is one of the recognized upstream-auth types. The DB
// CHECK constraint enforces the same set; this is the application-side gate.
func (t UpstreamAuthType) Valid() bool {
	return t == UpstreamAuthPublic || t == UpstreamAuthToken || t == UpstreamAuthSSHKey
}

// Repo is a repository owned by a Tenant. Path is the inbound gateway path
// (unique within the tenant); Upstream is the real Git URL. Mirrors the shape
// of config.RepoEntry, which Phase 10 migrates from repos.yaml into this table.
//
// UpstreamAuthType / UpstreamCredential (Phase 15) carry per-repo upstream auth:
// UpstreamAuthType is one of public/token/ssh_key; UpstreamCredential is the
// opaque AES-256-GCM ciphertext of the upstream token (nil when public), never
// serialized into any DTO (D-04).
type Repo struct {
	ID                 string
	TenantID           string
	Path               string
	Upstream           string
	UpstreamAuthType   string
	UpstreamCredential []byte
	CreatedAt          time.Time
}

// Grant binds a User to a Repo with a Permission. UNIQUE(user_id, repo_id):
// one grant per pair, so a user's access to a repo is a single read/write
// level rather than an additive set.
type Grant struct {
	ID         string
	UserID     string
	RepoID     string
	Permission Permission
	CreatedAt  time.Time
}

// Membership is a (User, Tenant) membership row in user_tenants (migration
// 0009) — the home of the global identity's multi-tenant membership (TEN-01).
// It carries a PER-MEMBERSHIP Role (TEN-03): the SAME global identity can be an
// "admin" in one tenant and a "member" in another, expressed entirely through
// this row's Role and NOT through the legacy User.Role column. Going forward the
// membership role is the source of truth for a user's role within a tenant.
//
// There is NO surrogate id: user_tenants has a composite PRIMARY KEY
// (user_id, tenant_id), so a membership is keyed by the (UserID, TenantID) pair
// and mints nothing via newID(). Both FKs are ON DELETE CASCADE, so deleting a
// user or a tenant structurally purges the membership — a cross-tenant or
// orphaned membership is impossible. Role is one of {"admin", "member"} (the
// user_tenants.role CHECK enforces the same set).
type Membership struct {
	UserID    string
	TenantID  string
	Role      string
	CreatedAt time.Time
}

// TenantMembership is the join-result view of one of a user's memberships,
// enriched with the tenant's identity (Slug, Name) — the shape
// MembershipRepo.ListTenantsForUser returns. It is the data the future in-app
// tenant switcher and the `/me` memberships list (Phases 21-23) consume: each
// row is "a tenant this user belongs to, and the user's role in it". This is a
// pure data contract — there is NO HTTP/DTO concern here; Phases 21-23 map it to
// the wire shape. Role is the PER-MEMBERSHIP role (TEN-03), sourced from
// user_tenants.role, not User.Role.
type TenantMembership struct {
	TenantID string
	Slug     string
	Name     string
	Role     string
}

// Session is one live console browser session, persisted server-side and scoped
// to exactly one (User, Tenant) — the console session-cookie auth (Phase 19,
// Plan 03). Deleting either the user or the tenant purges the session via the
// sessions FKs, so a cross-tenant or orphaned session is structurally
// impossible.
//
// ID and CSRFToken are SECRET material and MUST NEVER be logged or serialized
// into any DTO. ID is the opaque, high-entropy CSPRNG session secret SUPPLIED BY
// THE SESSION SERVICE (Plan 03) — SessionRepo.Create inserts the caller's ID
// verbatim and does NOT mint one via newID(). CSRFToken is the per-session
// double-submit CSRF secret.
//
// The three time fields encode the dual-deadline policy: IdleExpiresAt is the
// sliding idle window (bumped by Touch on each request), AbsoluteExpiresAt is
// the hard ceiling that is never extended, and RevokedAt (nil while live) marks
// a server-side logout / session rotation. Validity / expiry / revocation logic
// lives in the Plan 03 session service, NOT in the DAL — SessionRepo.GetByID
// returns the raw row (including a set RevokedAt) as-is.
//
// ActiveTenantID is the session's mutable active tenant (the
// sessions.active_tenant_id column added by migration 0009) — the tenant the
// in-app switcher (Phase 21+) points this session at. "" represents a SQL NULL.
// It is an EXPLICIT new column, deliberately NOT a repurpose of TenantID:
// TenantID is the Phase-19 scoped tenant the running session code still reads,
// and changing its meaning mid-expand would alter live behavior. 0009 backfilled
// ActiveTenantID from each session's tenant_id; the FK is ON DELETE CASCADE, so
// deleting a tenant cannot leave a session pointing at a dead tenant. Both
// columns are independently readable until the CONTRACT migration reconciles
// them.
type Session struct {
	ID                string
	UserID            string
	TenantID          string
	CSRFToken         string
	CreatedAt         time.Time
	LastSeenAt        time.Time
	IdleExpiresAt     time.Time
	AbsoluteExpiresAt time.Time
	RevokedAt         *time.Time
	UserAgent         string
	ClientIP          string
	// ActiveTenantID is sessions.active_tenant_id (nullable FK ON DELETE
	// CASCADE). "" == SQL NULL. Backfilled from TenantID in 0009; TenantID
	// stays live until the CONTRACT migration.
	ActiveTenantID string
}
