// Typed DTOs mirroring the Go internal/api response shapes (D-08).
//
// These interfaces MUST mirror the JSON field names emitted by the gateway's
// GET /api/v1/me handler exactly (snake_case as on the wire). See 14-01-SUMMARY.md
// and the <interfaces> block in 14-02-PLAN.md for the authoritative contract.

export type Role = 'admin' | 'member'
export type Permission = 'read' | 'write'

/** A user identity as returned by GET /api/v1/me (mirrors Go userDTO). */
export interface UserDTO {
  id: string
  tenant_id: string
  email: string
  role: Role
  /**
   * Lifecycle status (D-13). `pending` is an invited-but-not-yet-accepted member
   * (renders a neutral "Pending" badge); `active` is the steady state. The wire
   * NEVER carries an invite/PAT secret — see CreateInviteResponse below.
   */
  status: UserStatus
  /** RFC3339 timestamp. */
  created_at: string
  /**
   * Number of personal access tokens owned by this user. Always present (the Go
   * userDTO emits it; default 0). Surfaced as the Members-list TOKENS column —
   * read straight off the list DTO, no per-user fetch (BL-01b).
   */
  token_count: number
  /**
   * Number of repository grants held by this user. Always present (default 0).
   * Surfaced as the Members-list GRANTS column — read off the list DTO (BL-01b).
   */
  grant_count: number
}

/** A user's lifecycle status on the wire (mirrors Go userDTO.status, D-13). */
export type UserStatus = 'active' | 'pending'

/** An organization's lifecycle status on the wire (mirrors Go tenantDTO.status, D-10). */
export type TenantStatus = 'active' | 'suspended'

/**
 * A personal access token's metadata (mirrors Go tokenDTO).
 *
 * SECURITY: the wire object NEVER carries token_hash — do not add that field.
 */
export interface TokenDTO {
  id: string
  user_id: string
  /**
   * The token owner's email. Present ONLY on the admin org-wide tokens list
   * (GET /api/v1/tokens with no user_id, caller is admin) — the Go tokenDTO emits
   * it with omitempty there and omits it on the single-user / member-self paths.
   * Drives the org-wide TokensView OWNER column (BL-01c).
   */
  owner_email?: string
  name: string
  scopes: string[]
  /** RFC3339 timestamp, or null when the token never expires. */
  expires_at: string | null
  created_at: string
  /** RFC3339 timestamp, or null when the token has never been used. */
  last_used_at: string | null
}

/** A repository permission grant (mirrors Go grantDTO). */
export interface GrantDTO {
  id: string
  user_id: string
  repo_id: string
  /**
   * Human-readable repo path. Populated ONLY in the `/me` response (D-03) so a
   * member-facing My Account screen can render a clone command without a UUID
   * and without an admin-gated fetch. On admin-list paths (the grants matrix) it
   * is `""`. Non-optional: Go always emits the key (empty string when absent),
   * so the wire shape always carries it.
   */
  repo_path: string
  permission: Permission
  created_at: string
}

/**
 * The upstream-authentication mode for a repo (D-01).
 *
 * The UI exposes ONLY `public` and `token`. SSH-key upstream auth is deferred to
 * V2 (GW-V2-03); the data model may reserve a `ssh_key` value for forward-compat,
 * but no UI exposes it — hence it is intentionally absent from this union.
 */
export type UpstreamAuthType = 'public' | 'token'

/**
 * A repository as returned by the management API (mirrors Go repoDTO).
 *
 * SECURITY: the wire object NEVER carries upstream_credential — do not add that
 * field (D-04). The per-repo credential is encrypted at rest server-side and
 * injected by the gateway at clone/push time; it never leaves the gateway and is
 * never serialized into any read DTO. The credential is request-only — see
 * CreateRepoRequest / UpdateRepoRequest below.
 */
export interface RepoDTO {
  id: string
  tenant_id: string
  path: string
  upstream: string
  upstream_auth_type: UpstreamAuthType
  created_at: string
}

/** An organization (mirrors Go tenantDTO; "tenant" on the wire, "Organization" in UI copy). */
export interface TenantDTO {
  id: string
  slug: string
  name: string
  /**
   * Lifecycle status (D-10/D-12). `suspended` is a soft flag — console reads stay
   * open so the suspension banner can render; only mutations are server-blocked.
   */
  status: TenantStatus
  created_at: string
}

// ---------------------------------------------------------------------------
// Audit event (mirrors Go auditEventDTO — D-15/D-17). Carries NO secret.
// ---------------------------------------------------------------------------

/** The plane an audit event belongs to (mirrors Go audit.Plane). */
export type Plane = 'git' | 'mgmt'

/** The verdict of an audited operation (mirrors Go audit.Result). */
export type AuditResult = 'ok' | 'denied' | 'unauthorized'

/**
 * A single audit-store event as returned by GET /api/v1/audit (mirrors Go
 * auditEventDTO exactly — snake_case on the wire).
 *
 * SECURITY: the wire object NEVER carries a token/hash/credential/secret — do not
 * add such a field. It carries only the opaque structured `detail` object (or
 * null) plus the plain event facts; the audit DTO is not a secret-bearing surface.
 */
export interface AuditEventDTO {
  id: string
  tenant_id: string
  plane: Plane
  actor: string
  action: string
  resource: string
  result: AuditResult
  /** Opaque structured extras, or null when the event carries none. Never a secret. */
  detail: Record<string, unknown> | null
  /** RFC3339 timestamp. */
  created_at: string
}

/**
 * Per-organization aggregate counts for the dashboard stat cards (mirrors Go
 * statsDTO). Tenant-scoped on the server via the principal's tenant. The recent-
 * activity feed is NOT part of this shape — it renders an EmptyState until the
 * Phase 16 audit store exists (D-05).
 */
export interface StatsDTO {
  repos: number
  users: number
  active_tokens: number
  expired_tokens: number
  grants: {
    read: number
    write: number
  }
}

/**
 * The boot-captured token policy surfaced by GET /api/v1/settings (mirrors Go
 * settingsDTO.token_policy EXACTLY — the DTOs MUST mirror the wire field names).
 *
 * Both fields are honest, boot-captured descriptions (Go wires them from
 * Deps.TokenDefaultExpiry / Deps.TokenRotationReminder); they are always present
 * strings, never null.
 */
export interface TokenPolicyDTO {
  /** Default token-lifetime policy as a human string (e.g. "no expiry unless set at creation"). */
  default_expiry: string
  /** Rotation policy as a human string (e.g. "manual rotation; revoke and re-issue"). */
  rotation_reminder: string
}

/**
 * The effective gateway configuration surfaced by GET /api/v1/settings (mirrors
 * Go settingsDTO). Values are captured at boot into api.Deps and NEVER re-read
 * from the environment at request time (D-07).
 */
export interface SettingsDTO {
  public_url: string
  git_listener: string
  management_listener: string
  /** Transport security mode — e.g. "TLS terminated at ingress" per the locked copy (D-07/D-13). */
  tls_mode: string
  token_policy: TokenPolicyDTO
  /**
   * Whether the configured identity provider supports email+password console login
   * (mirrors Go settingsDTO.password_login_enabled, Plan 04). `true` for the default
   * local-password provider (the sign-in screen shows the password form); `false`
   * means the sign-in page renders the neutral "Password sign-in is disabled by the
   * configured identity provider." notice instead — no SSO UI ships (owner decision
   * 2026-06-12). The field remains the seam for a future non-password provider.
   */
  password_login_enabled: boolean
}

// ---------------------------------------------------------------------------
// Console session login (BL-12, Plan 04/06). The human path: email+password ->
// httpOnly session cookie + a JS-readable CSRF token (double-submit). The session
// id is NEVER returned in the body and NEVER readable by JS — only the CSRF token.
// ---------------------------------------------------------------------------

/** Body for POST /api/v1/auth/login (the console sign-in form — Plan 04). */
export interface LoginRequest {
  email: string
  password: string
  // email + password only (global identity; tenant resolved from the session's
  // default — UI-17). No `tenant` field: sign-in is org-free.
}

/**
 * The POST /api/v1/auth/login 200 response (mirrors Go loginResponse). Carries the
 * authenticated user and the JS-readable CSRF token to echo on unsafe requests.
 *
 * SECURITY: the session id is delivered ONLY in the httpOnly Set-Cookie (never in
 * this body, never readable by JS). `csrf_token` is the only secret the SPA holds,
 * and it is useless without the httpOnly session cookie (T-19-06-XSS).
 */
export interface LoginResponse {
  user: UserDTO
  csrf_token: string
}

/**
 * The GET /api/v1/auth/csrf 200 response (mirrors the Go `csrfResponse`,
 * `{ "csrf_token": string }`). Used by hydrate() to RE-PRIME the double-submit
 * CSRF token after a hard page reload wipes the in-memory `_csrf` closure (the
 * session itself survives via the httpOnly cookie). The token is `""` for a
 * PAT/degraded session.
 *
 * SECURITY: identical discipline to LoginResponse — the token is held ONLY in the
 * auth store's module-level `_csrf` closure, never in localStorage/sessionStorage,
 * a cookie, or Pinia reactive state.
 */
export interface CsrfResponse {
  csrf_token: string
}

// ---------------------------------------------------------------------------
// Request-body shapes (form payloads — D-11, D-14).
//
// These are the bodies the SPA POSTs/PATCHes. Unlike the read DTOs above, a
// repo create/update request MAY carry upstream_credential — it is REQUEST-ONLY
// (the gateway encrypts and stores it; the response RepoDTO never echoes it).
// ---------------------------------------------------------------------------

/** Body for POST /api/v1/repos (new-repo form — D-14). */
export interface CreateRepoRequest {
  path: string
  upstream: string
  upstream_auth_type: UpstreamAuthType
  /**
   * REQUEST-ONLY raw upstream credential (PAT) when upstream_auth_type === 'token'.
   * Optional — omitted/absent for 'public'. Never returned in any response DTO.
   */
  upstream_credential?: string
}

/**
 * Body for PATCH /api/v1/repos/:id (edit-repo form — D-14). `path` is read-only on
 * edit, so it is intentionally absent here; other fields are editable.
 */
export interface UpdateRepoRequest {
  upstream?: string
  upstream_auth_type?: UpstreamAuthType
  /** REQUEST-ONLY raw upstream credential — see CreateRepoRequest. */
  upstream_credential?: string
}

/**
 * Body for POST /api/v1/users (invite-member form — mirrors Go createUserRequest).
 * Any tenant_id is ignored server-side; the user is always created in the caller's
 * tenant. `role` is optional ("admin" | "member"); the server defaults it.
 */
export interface CreateUserRequest {
  email: string
  role?: Role
}

/**
 * Body for PATCH /api/v1/users/:id (edit-user / change-role — BL-05, mirrors Go
 * updateUserRequest). Only `role` is editable here; the server enforces the
 * last-admin demotion guard and returns 409 when it would leave the org without
 * an admin. The handler returns the updated UserDTO.
 */
export interface UpdateUserRequest {
  role: Role
}

/** Body for POST /api/v1/tokens (token-create form — D-09). */
export interface CreateTokenRequest {
  /**
   * The user the token is minted for (tokens are per-user). REQUIRED — the Go
   * handler returns 400 "user_id is required" when absent.
   */
  user_id: string
  name: string
  scopes: string[]
  /** RFC3339 expiry, or null/omitted for a non-expiring token. */
  expires_at?: string | null
}

/** The one-time POST /api/v1/tokens response — TokenDTO plus the raw secret shown once (D-09). */
export interface CreateTokenResponse extends TokenDTO {
  /** The raw PAT secret, returned EXACTLY once at creation. Never persisted, never re-fetchable. */
  token: string
}

/** Body for POST /api/v1/grants (grants-matrix cell toggle — D-08). */
export interface CreateGrantRequest {
  user_id: string
  repo_id: string
  permission: Permission
}

/**
 * Body for POST /api/v1/users/invite (invite-member form — D-13/D-14). Creates a
 * pending member and mints a one-time invite token. `role` is optional; the server
 * defaults it to "member".
 */
export interface InviteRequest {
  email: string
  role?: Role
}

/**
 * The one-time POST /api/v1/users/invite response — the pending UserDTO plus the
 * raw invite token shown EXACTLY once (D-13/D-14, mirrors Go createInviteResponse
 * which embeds userDTO + invite_token).
 *
 * SECURITY: `invite_token` is returned once at creation and never persisted raw,
 * never re-fetchable, never serialized into any list/detail DTO. The SPA holds it
 * only in the modal-local ref (copy-to-continue), identical to the PAT discipline.
 */
export interface CreateInviteResponse extends UserDTO {
  invite_token: string
}

// ---------------------------------------------------------------------------
// Mapping config + masked bijection + dry-run (Phase 17, D-12, UI-15).
//
// The Mapping tab and the org anonymization-defaults screen consume these.
// CRITICAL SECURITY INVARIANT (UI-15 / SC#4): the masked LIST DTO carries NO
// real original — only RevealMappingResponse does, and it is returned solely by
// the admin-only audit-logged reveal endpoint. Mirror exactly the Go DTOs in
// internal/api/mapping.go (17-03).
// ---------------------------------------------------------------------------

/**
 * A single masked mapping bijection entry as returned by
 * GET /api/v1/repos/:id/mappings (mirrors Go mappingEntryDTO).
 *
 * SECURITY: the wire object NEVER carries the real `original` value — do not add
 * an `original` field here (UI-15/D-12). This mirrors the TokenDTO/RepoDTO
 * secret-omission discipline: the masked placeholder (`••••••••`) is all the list
 * path ever exposes. The single real original is fetched ONLY via the admin-only,
 * audit-logged reveal endpoint, which returns RevealMappingResponse below.
 */
export interface MappingEntryDTO {
  id: string
  /** The engine pattern category: 'fqdn' | 'ipv4' | 'namespace' | 'hostname'. */
  category: string
  /** The anonymized (fake) value — safe to render; it is what the LLM already sees. */
  fake: string
  /** The masked placeholder for the original (always `••••••••` on the wire). */
  masked: string
}

/**
 * The POST /api/v1/repos/:id/mappings/:entryId/reveal response (mirrors Go
 * revealMappingResponse) — the ONLY type that carries the real original value.
 *
 * SECURITY: the original lives ONLY in a component-local ref after a reveal. It is
 * NEVER stored in Pinia, web-storage, or a cookie, and the reveal call itself is
 * recorded as `mapping.reveal` in the audit log server-side.
 */
export interface RevealMappingResponse {
  original: string
}

/**
 * Per-repo (or org-default) anonymization configuration (mirrors Go
 * mappingConfigDTO). `inherited` is driven by config-row PRESENCE server-side: a
 * repo with no override row reports `inherited: true` (the "Using Organization
 * defaults" indicator, SC#1/D-02); after a PUT it reports `false`.
 */
export interface MappingConfigDTO {
  disabled_categories: string[]
  scope: string
  allowlist: string[]
  extra_fqdn_tlds: string[]
  extra_namespace_suffixes: string[]
  inherited: boolean
}

/**
 * Per-repo substitution statistics (mirrors Go mappingStatsDTO). `last_clone_at`
 * is null until the repo is first cloned through the gateway (renders "Never").
 */
export interface MappingStatsDTO {
  total: number
  counts: Record<string, number>
  /** RFC3339 timestamp, or null when the repo has never been cloned. */
  last_clone_at: string | null
}

/**
 * The POST /api/v1/repos/:id/mapping/preview response (mirrors Go
 * mappingPreviewResponse). The dry-run anonymized output plus the match list.
 *
 * SECURITY: each match carries `original_masked` (the `••••••••` placeholder),
 * NEVER the real original — the preview path is masked exactly like the list path.
 */
export interface MappingPreviewResponse {
  anonymized: string
  matches: MappingPreviewMatch[]
}

/** A single dry-run match (mirrors Go previewMatch). `original_masked` is masked. */
export interface MappingPreviewMatch {
  type: string
  /** Masked placeholder — the preview NEVER echoes a real original. */
  original_masked: string
  anonymized: string
  allowlisted: boolean
}

// ---------------------------------------------------------------------------
// Whole-repo preview (PREV-01) — POST /api/v1/repos/:id/mapping/preview/repo.
//
// Mirrors the Go repoPreviewResponse (28-02). The server materializes the REAL
// upstream work tree, seeds a THROWAWAY store from the production table, runs
// the store-driven forward sweep over HEAD blobs, and returns the bounded,
// MASKED changed-file/line ranges the NEXT clone produces (preview == next
// clone). Persists nothing.
//
// SECURITY: every change carries `original_masked` (the `••••••••` placeholder),
// NEVER the real original — and there is NO reveal affordance on this surface
// (unlike the Mapping-entries list). Output is BOUNDED to 200 files / 1000
// occurrences; `cap_hit` + the TRUE totals drive the honest-cap banner (no
// silent truncation).
// ---------------------------------------------------------------------------

/**
 * One masked changed occurrence on a single line (mirrors Go repoPreviewChange).
 * `original_masked` is the `••••••••` placeholder; `fake` is the substitution the
 * next clone applies on that line.
 */
export interface RepoPreviewChange {
  line: number
  /** Masked placeholder — the preview NEVER echoes a real original. */
  original_masked: string
  fake: string
}

/**
 * One changed file (mirrors Go repoPreviewFile): the repo-relative logical path,
 * the number of changed occurrences actually rendered, and the per-occurrence
 * change rows.
 */
export interface RepoPreviewFile {
  path: string
  change_count: number
  changes: RepoPreviewChange[]
}

/**
 * The whole-repo preview result (mirrors Go repoPreviewResponse). `files` holds
 * at most 200 entries. When `cap_hit` is true the output cap was hit and
 * `total_changed_files` / `total_occurrences` carry the TRUE totals so the SPA
 * renders the honest-cap banner; otherwise the totals equal the rendered counts.
 */
export interface RepoPreviewResult {
  files: RepoPreviewFile[]
  cap_hit: boolean
  total_changed_files: number
  total_occurrences: number
}

// ---------------------------------------------------------------------------
// Mapping suggestion review (Inspect engine — POST .../mapping/suggest + freeze).
//
// An ADMIN-ONLY review surface: `suggest` analyzes the repo and proposes
// real -> fake mappings the admin reviews/toggles, then `freeze` commits the
// approved ones into the mapping table. Mirror the pinned `inspect.v1` contract.
//
// SECURITY: a SuggestionCandidate.value is the REAL infra value (e.g.
// "payment-service-prod"). The proposal is fetched ONLY from the admin-gated
// suggest endpoint and rendered ONLY behind the admin gate — it is never shown
// to a member and never persisted client-side beyond the in-flight review.
// ---------------------------------------------------------------------------

/** Confidence tier attached to a suggested entity / candidate (mirrors Go). */
export type SuggestionConfidence = 'high' | 'medium' | 'low'

/**
 * A single inspect candidate: a concrete real infra value plus the engine's
 * proposed fake substitution. `value` is the REAL original — admin-only.
 */
export interface SuggestionCandidate {
  /** The real infra value detected in the repo (admin-only). */
  value: string
  /** The engine pattern category: 'fqdn' | 'ipv4' | 'namespace' | 'hostname' | ... */
  category: string
  /** Number of occurrences across the analyzed corpus. */
  frequency: number
  /** Number of distinct files the value appears in. */
  file_spread: number
  /** The proposed fake substitution for this value. */
  suggestion: {
    fake: string
    confidence: SuggestionConfidence
    why: string
  }
  /**
   * Per-candidate approval toggle (mirrors the Go `omitempty` tri-state):
   * `undefined` = inherit the entity-level `checked` decision (legacy
   * contract); explicit `false` = the freeze loop skips THIS candidate's rows
   * silently; explicit `true` = approved (under a checked entity).
   */
  checked?: boolean
}

/**
 * A grouped suggestion entity: a shared `fake_root` plus its candidates.
 * `checked` is the admin's approve toggle — low-confidence entities arrive with
 * `checked: false` and that default MUST be respected on render.
 */
export interface SuggestionEntity {
  id: string
  fake_root: string
  confidence: SuggestionConfidence
  why: string
  /** Admin approve toggle. Posted back unchanged-except-for-edits to freeze. */
  checked: boolean
  candidates: SuggestionCandidate[]
}

/** The POST .../mapping/suggest proposal (the `inspect.v1` envelope). */
export interface SuggestionProposal {
  version: string
  repo: string
  entities: SuggestionEntity[]
}

/**
 * The POST .../mapping/freeze result. `frozen`/`skipped`/`refused` summarize how
 * many entity mappings were committed, left unselected, and refused by the
 * freeze-side ecosystem guard (Plan-01 SUGG-04 — an approved ecosystem/import
 * term is skipped, never failing the batch). `skipped = checked - frozen -
 * refused` (refused accounted separately, never double-counted). A 409 (conflict
 * — a value already mapped differently) is surfaced as an inline error, not in
 * this shape.
 */
export interface FreezeResult {
  frozen: number
  skipped: number
  /** Approved-but-ecosystem-derived rows the freeze guard refused (additive). */
  refused: number
  version: string
}

// ---------------------------------------------------------------------------
// Analysis ignore (.letheignore) — per-repo glob patterns skipped during the
// mapping-analysis (Suggest) phase to cut noise (vendored deps, lockfiles,
// generated code, Dockerfiles). v1 purpose = skip-during-analysis ONLY. Mirror
// the pinned contract:
//   GET  /api/v1/repos/:id/letheignore -> { patterns: string[] }
//   PUT  /api/v1/repos/:id/letheignore  { patterns: string[] } -> { patterns }
// Admin-only, tenant-scoped server-side.
// ---------------------------------------------------------------------------

/** The per-repo analysis-ignore glob set (mirrors the Go letheignoreConfig DTO). */
export interface LetheignoreConfig {
  patterns: string[]
}

// ---------------------------------------------------------------------------
// Push-side verification (Phase 29 — PUSH-01/PUSH-02, D-05/D-07/D-08/D-10).
//
// Mirror the Go internal/api/push_verification.go wire DTOs EXACTLY — the REST
// handlers are the authoritative contract (D-07/D-08): pushMaturityResponse,
// pendingPushDTO (note `held_at`, the handler field name), pushDecisionResponse,
// plus the pushverify.DiffPayload JSON shape carried verbatim on `diff`.
//
// SECURITY — the deliberate masking INVERSION (D-05/D-10): unlike every
// clone-side preview above (RepoPreviewChange / MappingPreviewMatch render
// `original_masked`, never a real value), the push diff carries BOTH the fake
// AND the real value IN CLEAR. The admin reviewer is gating a deanonymization
// about to leave the gateway and MUST see the real values to catch an injected
// probe. The payload is admin-only server-side (requireAdmin) and renders only
// behind RoleGate mode="hide" — a member never paints it.
// ---------------------------------------------------------------------------

/**
 * The repo's derived push-trust level (mirrors Go pushMaturityResponse, D-01).
 * A discrete two-state enum — never a score, never an intermediate state, and
 * computed server-side on read (there is no override endpoint).
 */
export interface PushMaturity {
  level: 'LOW' | 'HIGH'
}

/**
 * One fake→real diff line (mirrors Go pushverify.DiffLine).
 *
 * BOTH columns are IN CLEAR by design (admin-only, D-05/D-10) — the deliberate
 * inversion of the masked RepoPreviewChange: `fake` is the value as the
 * developer pushed it; `real` is the REAL value Lethe will write upstream.
 */
export interface PushDiffLine {
  kind: 'context' | 'added' | 'removed'
  fake: string
  real: string
}

/**
 * One changed file in the revealed diff (mirrors Go pushverify.DiffFile).
 * `file` is the repo-relative logical path — never a server filesystem path.
 */
export interface PushDiffFile {
  file: string
  lines: PushDiffLine[]
}

/**
 * The bounded revealed-diff payload (mirrors Go pushverify.DiffPayload). When
 * `cap_hit` is true the rendered `files` were capped and `total_files` /
 * `total_lines` carry the TRUE totals for the honest-cap banner.
 * `pairing_degraded` flags an approximate fake|real line pairing.
 * `commit_count` is the number of commits the push introduces — the diff is an
 * ENDPOINTS comparison, so the UI flags `commit_count > 1` ("the diff shows
 * the combined result; intermediate states are not shown"). Rows captured
 * before the field existed carry 0 (unknown — no flag).
 */
export interface PushDiffPayload {
  files: PushDiffFile[]
  cap_hit: boolean
  total_files: number
  total_lines: number
  pairing_degraded: boolean
  commit_count: number
}

/**
 * One held push (mirrors Go pendingPushDTO). `held_at` is RFC3339;
 * `ref_summary` is the server-derived short-OID summary; `change_count` equals
 * the diff's total_files. Server-side fields (refspecs, shadow OIDs, real
 * parent, request id) are structurally absent from the wire type.
 */
export interface PendingPushDTO {
  push_id: string
  held_at: string
  client_identity: string
  ref_summary: string
  change_count: number
  diff: PushDiffPayload
}

/** A successful approve/reject outcome (mirrors Go pushDecisionResponse). */
export interface PushDecisionResult {
  push_id: string
  result: 'approved' | 'rejected'
  forwarded: boolean
}

/**
 * A single tenant the caller is a member of, as returned in the `tenants[]` of
 * GET /api/v1/me (mirrors the Go membershipDTO — 21-02). `role` is the caller's
 * role IN THAT tenant (it can differ per tenant). Drives the TenantSwitcher
 * (UI-16, Plan 23-02) and the org-free sign-in's default-tenant landing (UI-17).
 */
export interface TenantMembershipDTO {
  id: string
  slug: string
  name: string
  role: Role
}

/** The full GET /api/v1/me payload (mirrors Go meDTO). */
export interface MeDTO {
  user: UserDTO
  tokens: TokenDTO[]
  grants: GrantDTO[]
  /**
   * The caller's tenant memberships, ordered by slug (21-02). Always present —
   * `[]` (never null) when the caller has no memberships. Drives the switcher.
   */
  tenants: TenantMembershipDTO[]
  /** The session's currently-active tenant id (21-02). Always present on the wire. */
  active_tenant_id: string
}

/**
 * The non-401 error envelope (mirrors Go errorEnvelope, application/json).
 * NOTE: a 401 response body is text/plain, NOT this shape — never .json() a 401.
 */
export interface ApiError {
  error: string
}
