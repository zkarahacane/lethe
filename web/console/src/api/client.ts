// Typed fetch wrapper carrying the session cookie + CSRF header and the 401
// interceptor (D-06, WEB-04, 19-06).
//
// SESSION AUTH (BL-12, T-19-06-XSS/CSRF): every request sends
// `credentials: 'same-origin'` so the browser attaches the httpOnly `lethe_session`
// cookie automatically — JS never reads or stores the session id. On unsafe methods
// (POST/PUT/PATCH/DELETE) the client echoes the JS-readable CSRF token via the
// `X-CSRF-Token` header (double-submit); safe methods (GET/HEAD) do NOT send it.
// The CSRF token comes from the auth store's getCsrfToken() (a module-level closure
// — never web storage). The legacy Bearer PAT attach is preserved but optional: a
// null getToken() simply omits the Authorization header (the console human path no
// longer uses a PAT — getToken() returns null there).
//
// 401 contract (D-06): the gateway's 401 body is `text/plain` ("401 Unauthorized\n"),
// NOT the JSON `{ error }` envelope. The interceptor keys on the HTTP STATUS CODE
// only and MUST NOT call response.json() on a 401 (that would throw). On 401 it
// clears the in-memory token and redirects to the HARD-CODED literal
// '/sign-in?reason=session_expired' — `reason` is never sourced from the response,
// the URL, or user input, so no open-redirect (T-14-08) is constructible.

import type {
  ApiError,
  FreezeResult,
  LetheignoreConfig,
  PendingPushDTO,
  PushDecisionResult,
  PushMaturity,
  RepoPreviewResult,
  Role,
  SuggestionProposal,
  TokenDTO,
  UserDTO,
} from './types'

/** Thrown when an API call returns HTTP 401. Triggers the session-expired bounce. */
export class AuthError extends Error {
  constructor(message = 'session_expired') {
    super(message)
    this.name = 'AuthError'
  }
}

/** Thrown for network failure or 5xx — surfaced as the "Couldn't reach the gateway" copy. */
export class NetworkError extends Error {
  constructor(message = "Couldn't reach the gateway. Check your connection and retry.") {
    super(message)
    this.name = 'NetworkError'
  }
}

/** Thrown for non-2xx, non-401 responses carrying the `{ error }` envelope. */
export class ApiResponseError extends Error {
  readonly status: number
  constructor(status: number, message: string) {
    super(message)
    this.name = 'ApiResponseError'
    this.status = status
  }
}

/**
 * Collaborators the client needs, injected to avoid a circular import with the
 * auth store / router and to keep the interceptor unit-testable in isolation.
 */
export interface ClientDeps {
  /**
   * Reads the in-memory PAT for the optional Bearer header (auth store closure).
   * Returns null for the console human path (session-cookie auth), which omits the
   * Authorization header entirely.
   */
  getToken: () => string | null
  /**
   * Reads the in-memory, JS-readable CSRF token (auth store closure) attached as
   * `X-CSRF-Token` on unsafe methods (double-submit). Returns null before login —
   * the header is then omitted. This is NEVER the session id (which JS cannot read).
   */
  getCsrfToken: () => string | null
  /** Clears the cached user + CSRF token on 401 (auth store signOut). */
  onUnauthorized: () => void
  /** Navigates to the session-expired sign-in screen on 401 (router push). */
  redirectToSignIn: () => void
}

let deps: ClientDeps | null = null

/** Wire the client to the auth store + router. Called once from main.ts. */
export function configureClient(d: ClientDeps): void {
  deps = d
}

function requireDeps(): ClientDeps {
  if (deps === null) {
    throw new Error('api client: not configured — call configureClient() first')
  }
  return deps
}

/** A typed GET against /api/v1/*. Attaches the Bearer PAT and runs the 401 interceptor. */
export async function get<T>(path: string): Promise<T> {
  return request<T>('GET', path)
}

/**
 * A typed POST against /api/v1/* with a JSON body (D-10). Routes through the SAME
 * request() as get(), so the status-code-only 401 interceptor runs identically.
 */
export async function post<T>(path: string, body: unknown): Promise<T> {
  return request<T>('POST', path, body)
}

/**
 * A typed PATCH against /api/v1/* with a JSON body (D-10). Routes through the SAME
 * request() as get(), so the 401 interceptor runs identically.
 */
export async function patch<T>(path: string, body: unknown): Promise<T> {
  return request<T>('PATCH', path, body)
}

/**
 * A typed PUT against /api/v1/* with a JSON body (D-10). Routes through the SAME
 * request() as get(), so the 401 interceptor runs identically.
 */
export async function put<T>(path: string, body: unknown): Promise<T> {
  return request<T>('PUT', path, body)
}

/**
 * A DELETE against /api/v1/* (D-10). Carries no body; routes through the SAME
 * request() so the 401 interceptor runs identically. A 204 No Content resolves to
 * void WITHOUT calling response.json() (the empty body is not JSON).
 */
export async function del(path: string): Promise<void> {
  await request<void>('DELETE', path)
}

// ---------------------------------------------------------------------------
// Mapping suggestion review (Inspect engine). Both route through the SAME
// post() above, so the 401 interceptor and the 502 -> ApiResponseError(502)
// branch apply unchanged: a consumer renders the shared 502 ErrorState by
// checking `err instanceof ApiResponseError && err.status === 502`, and a 409
// surfaces as an ApiResponseError(409, <envelope message>) for an inline error.
// ---------------------------------------------------------------------------

/**
 * Analyze a repo and return a real -> fake mapping proposal for admin review
 * (POST /repos/:id/mapping/suggest). The optional `include_low` widens the
 * proposal to low-confidence entities (they arrive with `checked: false`).
 */
export async function suggestMapping(
  repoId: string,
  opts?: { include_low?: boolean },
): Promise<SuggestionProposal> {
  return post<SuggestionProposal>(
    `/api/v1/repos/${encodeURIComponent(repoId)}/mapping/suggest`,
    opts ?? {},
  )
}

/**
 * Freeze the admin-approved mappings from a reviewed proposal into the mapping
 * table (POST /repos/:id/mapping/freeze). The body is the SAME proposal with
 * each entity's `checked` reflecting the admin's selection. A 409 (a value is
 * already mapped differently) propagates as ApiResponseError(409, ...).
 */
export async function freezeMapping(
  repoId: string,
  proposal: SuggestionProposal,
): Promise<FreezeResult> {
  return post<FreezeResult>(
    `/api/v1/repos/${encodeURIComponent(repoId)}/mapping/freeze`,
    proposal,
  )
}

/**
 * Preview the whole-repo anonymization effect of the frozen mapping table
 * (POST /repos/:id/mapping/preview/repo, 28-02). The server materializes the REAL
 * upstream work tree, seeds a THROWAWAY store from the production table, runs the
 * store-driven forward sweep over HEAD blobs, and returns the bounded, MASKED
 * changed-file/line ranges the NEXT clone produces (preview == next clone) —
 * persisting nothing. Admin-only / tenant-scoped server-side. Routes through the
 * SAME post() so the 401 interceptor + the 502 -> ApiResponseError(502) branch
 * apply unchanged (the card renders the shared 502 ErrorState on
 * `err instanceof ApiResponseError && err.status === 502`).
 */
export async function previewRepoMapping(repoId: string): Promise<RepoPreviewResult> {
  return post<RepoPreviewResult>(
    `/api/v1/repos/${encodeURIComponent(repoId)}/mapping/preview/repo`,
    {},
  )
}

// ---------------------------------------------------------------------------
// Analysis ignore (.letheignore). Both route through the SAME get()/put() above,
// so the 401 interceptor and the 502 -> ApiResponseError(502) branch apply
// unchanged: a consumer renders the shared 502 ErrorState by checking
// `err instanceof ApiResponseError && err.status === 502`, other errors inline.
// ---------------------------------------------------------------------------

/**
 * Read the per-repo analysis-ignore glob set
 * (GET /repos/:id/letheignore). Admin-only, tenant-scoped server-side.
 */
export async function getLetheignore(repoId: string): Promise<LetheignoreConfig> {
  return get<LetheignoreConfig>(`/api/v1/repos/${encodeURIComponent(repoId)}/letheignore`)
}

/**
 * Replace the per-repo analysis-ignore glob set
 * (PUT /repos/:id/letheignore). The server echoes the saved set.
 */
export async function setLetheignore(
  repoId: string,
  patterns: string[],
): Promise<LetheignoreConfig> {
  return put<LetheignoreConfig>(`/api/v1/repos/${encodeURIComponent(repoId)}/letheignore`, {
    patterns,
  })
}

// ---------------------------------------------------------------------------
// Push-side verification (Phase 29 — the four admin-gated routes, D-07/D-08).
// All route through the SAME get()/post() above, so the 401 interceptor and the
// 502 -> ApiResponseError(502) branch apply unchanged: the approve path's
// held-safe ErrorState renders on `err instanceof ApiResponseError &&
// err.status === 502` (the push is NOT lost — it stays held), and the 409
// stale-approve conflict surfaces as ApiResponseError(409, ...) for the
// SANITIZED inline copy (never echo a value from the response).
// ---------------------------------------------------------------------------

/**
 * Read the repo's derived push-trust level
 * (GET /repos/:id/push/maturity). Read-only — maturity is computed server-side
 * on read (D-01); there is no override endpoint. Admin-only server-side.
 */
export async function getPushMaturity(repoId: string): Promise<PushMaturity> {
  return get<PushMaturity>(`/api/v1/repos/${encodeURIComponent(repoId)}/push/maturity`)
}

/**
 * List the repo's held pushes, oldest first, with the revealed fake→real diff
 * carried inline (GET /repos/:id/push/pending). Unwraps the `{ pending }`
 * envelope. Admin-only server-side — the payload carries REAL values in clear
 * (D-05/D-10), so render it only behind the admin gate.
 */
export async function listPendingPushes(repoId: string): Promise<PendingPushDTO[]> {
  const resp = await get<{ pending: PendingPushDTO[] }>(
    `/api/v1/repos/${encodeURIComponent(repoId)}/push/pending`,
  )
  return resp.pending
}

/**
 * Approve a held push: the gateway replays it out-of-band to the real upstream
 * with freshly-resolved credentials (POST .../push/pending/:pushId/approve).
 * A 409 (staged content changed) and a 502 (upstream down — the push stays
 * held) propagate as ApiResponseError for the sanitized error states.
 */
export async function approvePush(repoId: string, pushId: string): Promise<PushDecisionResult> {
  return post<PushDecisionResult>(
    `/api/v1/repos/${encodeURIComponent(repoId)}/push/pending/${encodeURIComponent(pushId)}/approve`,
    {},
  )
}

/**
 * Reject a held push: discards it with NO upstream interaction
 * (POST .../push/pending/:pushId/reject). The upstream repository is not
 * touched; the developer must push again to retry.
 */
export async function rejectPush(repoId: string, pushId: string): Promise<PushDecisionResult> {
  return post<PushDecisionResult>(
    `/api/v1/repos/${encodeURIComponent(repoId)}/push/pending/${encodeURIComponent(pushId)}/reject`,
    {},
  )
}

// ---------------------------------------------------------------------------
// User administration (edit user / change role — BL-05). Both route through the
// SAME patch()/del() above, so the 401 interceptor applies unchanged. The
// last-admin demotion guard and the self/last-admin removal guards surface as
// ApiResponseError(409, <envelope message>) for an inline error; a cross-tenant
// id surfaces as ApiResponseError(404, ...) (existence is never revealed).
// ---------------------------------------------------------------------------

/**
 * Change a member's role (admin↔member) via PATCH /api/v1/users/:id. Admin-only,
 * tenant-scoped server-side. Returns the updated UserDTO. A 409 (demoting the
 * last admin) propagates as ApiResponseError(409, ...) for an inline message.
 */
export async function updateUserRole(userId: string, role: Role): Promise<UserDTO> {
  return patch<UserDTO>(`/api/v1/users/${encodeURIComponent(userId)}`, { role })
}

/**
 * Remove a member from the organization via DELETE /api/v1/users/:id. Admin-only,
 * tenant-scoped server-side; the FK cascade drops their tokens + grants. A 409
 * (removing yourself or the last admin) propagates as ApiResponseError(409, ...).
 */
export async function removeUser(userId: string): Promise<void> {
  return del(`/api/v1/users/${encodeURIComponent(userId)}`)
}

// ---------------------------------------------------------------------------
// Tokens list (BL-01c). The same GET /api/v1/tokens endpoint dispatches on the
// presence of `user_id`:
//   - WITH user_id  -> that user's tokens (admin may query anyone; a member only
//     self). Each token carries NO owner_email.
//   - WITHOUT user_id, caller is ADMIN  -> ALL tenant tokens, each enriched with
//     owner_email (drives the org-wide OWNER column).
//   - WITHOUT user_id, caller is MEMBER -> that member's own tokens, no owner_email.
// This helper supports BOTH call shapes so the org-wide admin view can pass no
// user_id; routes through the SAME get() so the 401 interceptor runs identically.
// ---------------------------------------------------------------------------

/**
 * List personal access tokens (metadata only — never a secret/hash). Pass `userId`
 * to scope to a single user; omit it for the org-wide list (admin) or the caller's
 * own tokens (member). The server decides the scope from the session + the param.
 */
export async function listTokens(userId?: string): Promise<TokenDTO[]> {
  const path =
    userId !== undefined && userId !== ''
      ? `/api/v1/tokens?user_id=${encodeURIComponent(userId)}`
      : '/api/v1/tokens'
  return get<TokenDTO[]>(path)
}

// `body` is omitted (undefined) for GET/DELETE and present for POST/PATCH/PUT.
// When present, the body is JSON-stringified and a Content-Type header is set;
// the no-body path stays byte-identical to the original GET behavior.
// Unsafe HTTP methods that mutate state and therefore require the double-submit
// CSRF header on a session-authenticated request (the server, Plan 04, enforces it).
// Safe methods (GET/HEAD/OPTIONS/TRACE) are CSRF-exempt and never send the header.
const UNSAFE_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE'])

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  const d = requireDeps()
  const headers: Record<string, string> = {
    Accept: 'application/json',
  }
  // Optional legacy Bearer PAT: omitted (null) on the console session path.
  const token = d.getToken()
  if (token !== null) {
    headers.Authorization = `Bearer ${token}`
  }
  // Double-submit CSRF: echo the JS-readable token on unsafe methods only, and only
  // when one is held (omitted pre-login, e.g. on POST /auth/login itself). The
  // session id is sent automatically by the browser via the httpOnly cookie below —
  // JS never reads it. (T-19-06-CSRF)
  if (UNSAFE_METHODS.has(method)) {
    const csrf = d.getCsrfToken()
    if (csrf !== null) {
      headers['X-CSRF-Token'] = csrf
    }
  }

  // `credentials: 'same-origin'` sends the httpOnly lethe_session cookie on every
  // same-origin (:8081) /api call so the session is authenticated without JS ever
  // touching the session id. (T-19-06-XSS)
  const init: RequestInit = { method, headers, credentials: 'same-origin' }
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json'
    init.body = JSON.stringify(body)
  }

  let response: Response
  try {
    response = await fetch(path, init)
  } catch {
    // fetch() rejects only on network failure — never on an HTTP error status.
    throw new NetworkError()
  }

  // 401 interceptor — key on the STATUS CODE only. The body is text/plain; do
  // NOT call response.json() on this path (it would throw). This block runs for
  // EVERY method (get/post/del/patch/put) because they all funnel through here.
  if (response.status === 401) {
    d.onUnauthorized()
    d.redirectToSignIn()
    throw new AuthError('session_expired')
  }

  // 502 interceptor — the gateway emits 502 when the upstream repository is
  // unreachable. Split it out of the generic 5xx catch (D-05) so callers can
  // render the full-page "upstream unavailable + retry" ErrorState by checking
  // `err instanceof ApiResponseError && err.status === 502`. The message is a
  // HARD-CODED sanitized literal — do NOT call response.json()/text() on this
  // path so no raw upstream error or URL leaks to the member (T-18-03-IE2).
  if (response.status === 502) {
    throw new ApiResponseError(502, 'The upstream repository is unavailable. Try again shortly.')
  }

  if (response.status >= 500) {
    throw new NetworkError()
  }

  if (!response.ok) {
    // Non-401, non-5xx: parse the { error } envelope (application/json).
    let message = `request failed with status ${response.status}`
    try {
      const errBody = (await response.json()) as ApiError
      if (errBody && typeof errBody.error === 'string') {
        message = errBody.error
      }
    } catch {
      // Malformed/empty error body — keep the status-based message.
    }
    throw new ApiResponseError(response.status, message)
  }

  // 204 No Content (typically a successful DELETE) has an empty body — do NOT
  // call response.json() on it (it would throw). A successful DELETE that returns
  // a non-204 2xx (e.g. a 200, or a proxy that rewrites 204->200) is ALSO treated
  // as void rather than JSON-parsed, so an empty body never throws (WR-01). All
  // current DELETE handlers return 204; this keeps the client robust if that
  // changes or a proxy intervenes.
  if (response.status === 204 || method === 'DELETE') {
    return undefined as T
  }

  return (await response.json()) as T
}
