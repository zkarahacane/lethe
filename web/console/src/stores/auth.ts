// Session-auth store (BL-12, Plan 06, T-19-06-XSS).
//
// SECURITY INVARIANT: the console human path is a session cookie. The session id
// lives ONLY in the httpOnly `lethe_session` cookie the browser manages — JS never
// reads it, never stores it, and this store never holds it. The ONLY secret the SPA
// holds client-side is the JS-readable CSRF token (the double-submit value), kept in
// the module-level `_csrf` closure below — never in Pinia state, never in any
// web-storage surface, never logged. `pinia-plugin-persistedstate` is banned.
// (auth.spec.ts asserts no CSRF/password in localStorage/sessionStorage/cookies.)
//
// The legacy `getToken()` is preserved (returns null) so the api client's optional
// Bearer attach stays a no-op for the console — no PAT is used by the human path.
//
// MULTI-TENANT (UI-16/UI-17, 21-02): /me now carries `tenants[]` + `active_tenant_id`,
// surfaced here as the `tenants` / `activeTenant` computeds. `switchTenant(id)` is an
// UNSAFE POST to /api/v1/me/active-tenant — the api client's post() attaches the
// X-CSRF-Token (double-submit) automatically; no new web-storage write is introduced.

import { computed, ref } from 'vue'
import { defineStore } from 'pinia'
import { get, post, AuthError } from '@/api/client'
import type {
  CsrfResponse,
  LoginRequest,
  LoginResponse,
  MeDTO,
  Role,
  TenantMembershipDTO,
} from '@/api/types'

/**
 * The ONLY permitted CSRF-token storage location: a module-level closure, scoped to
 * the running tab's memory and gone on reload. Deliberately NOT reactive Pinia state
 * (that could be devtools-inspected / serialized). The session id is NOT here — it
 * is the browser-managed httpOnly cookie, unreachable from JS by design.
 */
let _csrf: string | null = null

/**
 * Thrown by login() when the credentials are rejected (HTTP 401). The message is
 * deliberately GENERIC — it never distinguishes a wrong email from a wrong password
 * (no enumeration oracle, T-19-06-ENUM); the server already returns a uniform 401.
 */
export class InvalidCredentialsError extends Error {
  constructor() {
    super('Those credentials were not accepted.')
    this.name = 'InvalidCredentialsError'
  }
}

export const useAuthStore = defineStore('auth', () => {
  // The authenticated identity from /me (login response is promoted into this on
  // success; hydrate() refreshes it from /me on boot). Holds NO secret material.
  const user = ref<MeDTO | null>(null)
  // Reactive PRESENCE flag for the cached session user — a boolean only. `_csrf` is
  // the secret (non-reactive, devtools-opaque); this ref exists so `isAuthenticated`
  // recomputes when login/logout/hydrate toggle the cached session.
  const hasSession = ref(false)
  // Demo-only "viewing-as" role override (D-16). The design-freeze top bar carries
  // a role toggle so reviewers can preview member vs admin adaptation without a
  // second account. It drives effectiveRole ONLY and leaves the real `user`
  // identity untouched. null means "view as the real role"; resets on sign-out.
  const demoRole = ref<Role | null>(null)

  const isAuthenticated = computed(() => hasSession.value)
  const currentUser = computed<MeDTO | null>(() => user.value)
  const role = computed<Role | null>(() => user.value?.user.role ?? null)
  // The caller's tenant memberships from /me (UI-16). `[]` when signed out or when
  // the cached MeDTO predates a /me (e.g. straight after login — the full
  // memberships arrive on the next hydrate or switch).
  const tenants = computed<TenantMembershipDTO[]>(() => user.value?.tenants ?? [])
  // The membership the session is currently scoped to: the one whose id matches
  // active_tenant_id, else the first membership, else null. The switcher highlights it.
  const activeTenant = computed<TenantMembershipDTO | null>(() => {
    const t = tenants.value
    const id = user.value?.active_tenant_id
    return t.find((m) => m.id === id) ?? t[0] ?? null
  })
  // The role the role-adaptive UI should reflect: the demo override when set,
  // otherwise the real server-provided role.
  const effectiveRole = computed<Role | null>(() => demoRole.value ?? role.value)

  /**
   * Set the demo "viewing-as" role (D-16 scaffold). Affects effectiveRole / the
   * role-adaptive UI only — it does NOT touch the cached `user` identity. Passing
   * null clears the override and reverts to the real role.
   */
  function setDemoRole(next: Role | null): void {
    demoRole.value = next
  }

  /**
   * Establish a console session: POST /api/v1/auth/login with email+password ONLY
   * (org-free sign-in, UI-17 — no tenant is typed; the active tenant defaults from
   * the session's default tenant server-side). On 200 the server sets the httpOnly
   * session cookie (browser-managed) and returns the user + the JS-readable CSRF
   * token, which we cache and hold in the `_csrf` closure for subsequent unsafe
   * requests. On 401 throw InvalidCredentialsError for the inline generic message.
   * The password is passed to the request body and nowhere else — never logged,
   * never echoed, never stored.
   */
  async function login(email: string, password: string): Promise<void> {
    const body: LoginRequest = { email, password }
    try {
      const res = await post<LoginResponse>('/api/v1/auth/login', body)
      _csrf = res.csrf_token
      // The login response carries only `user` — build a minimal valid MeDTO. The
      // full memberships (tenants[]) arrive on the next /me (hydrate or a switch);
      // active_tenant_id seeds from the user's tenant_id meanwhile.
      user.value = {
        user: res.user,
        tokens: [],
        grants: [],
        tenants: [],
        active_tenant_id: res.user.tenant_id,
      }
      hasSession.value = true
    } catch (err) {
      _csrf = null
      hasSession.value = false
      user.value = null
      if (err instanceof AuthError) {
        // The interceptor already fired onUnauthorized() on a 401; collapse it into
        // the generic credential error for the form.
        throw new InvalidCredentialsError()
      }
      throw err
    }
  }

  /**
   * End the session server-side: POST /api/v1/auth/logout (clears the cookies) then
   * drop the cached user + CSRF token locally. Best-effort on the network — the
   * client state is cleared regardless so the SPA returns to the sign-in screen.
   */
  async function logout(): Promise<void> {
    try {
      await post<void>('/api/v1/auth/logout', {})
    } catch {
      // A logout network/HTTP error must not strand the user in the app; clear
      // local state regardless (the cookie may already be invalid/expired).
    } finally {
      signOut()
    }
  }

  /**
   * Re-establish the cached session user on app boot from GET /api/v1/me, relying on
   * the httpOnly session cookie the browser still holds from a prior login. On 401
   * (no/expired session) the store stays signed out and the router guard bounces to
   * /sign-in.
   *
   * A hard page reload (F5, deep-link, or the forced reload in switchTenant()) wipes
   * tab memory, so the module-level `_csrf` closure is null after boot even though the
   * session survives in the httpOnly cookie. /me does NOT carry the CSRF token, so
   * once /me succeeds we RE-PRIME `_csrf` via a best-effort GET /api/v1/auth/csrf —
   * otherwise the next unsafe request (POST/PUT/PATCH/DELETE) would omit X-CSRF-Token
   * and the server's VerifyCSRF would return 403.
   *
   * That re-prime runs in its OWN try/catch, isolated from the /me try/catch: a
   * failure (503/5xx/network) is swallowed, leaving `_csrf` unchanged and the
   * just-established session AUTHENTICATED — it must never tear down a live session.
   * The /me 401 path remains the ONLY sign-out trigger here; a 401 on the csrf call is
   * handled by the client.ts interceptor (signOut + redirect) and the thrown AuthError
   * is simply swallowed by the inner catch (no double-handling).
   */
  async function hydrate(): Promise<void> {
    try {
      const me = await get<MeDTO>('/api/v1/me')
      user.value = me
      hasSession.value = true
    } catch {
      // 401 (or any failure) on boot: remain signed out.
      _csrf = null
      hasSession.value = false
      user.value = null
      return
    }
    // /me succeeded and the session is authenticated. Best-effort CSRF re-prime in an
    // ISOLATED try/catch — a failure here must NOT sign the user out (leave `_csrf`,
    // `hasSession`, and `user` exactly as they are; the session stays authenticated).
    try {
      const res = await get<CsrfResponse>('/api/v1/auth/csrf')
      _csrf = res.csrf_token
    } catch {
      // 503/5xx/network: leave `_csrf` as-is; the session stays authenticated. A 401
      // already bounced via the client interceptor; the thrown AuthError is swallowed.
    }
  }

  /**
   * Switch the session's active tenant (UI-16): POST /api/v1/me/active-tenant
   * `{ tenant_id }`. This is an UNSAFE method, so the api client's post() attaches
   * the X-CSRF-Token header (double-submit) from the module closure — no new
   * web-storage write. On 200 the server returns the refreshed /me (new
   * active_tenant_id + role); we swap the cached MeDTO and trigger a full page
   * reload so every view re-fetches under the new tenant scope. On a 401 the client
   * interceptor already bounced; we rethrow (and rethrow other errors too) so the
   * switcher can surface the failure. The membership check is the SERVER's job — a
   * non-member id returns 404 (no-oracle); the SPA only offers tenants /me listed.
   */
  async function switchTenant(tenantId: string): Promise<void> {
    try {
      const res = await post<MeDTO>('/api/v1/me/active-tenant', { tenant_id: tenantId })
      user.value = res
      hasSession.value = true
      reloadWindow()
    } catch (err) {
      // AuthError: the client already fired onUnauthorized()/redirect on the 401;
      // rethrow so the caller does not treat the switch as succeeded. Other errors
      // (404 not-a-member, 5xx, network) also propagate to the switcher.
      throw err
    }
  }

  /**
   * Tiny indirection over the hard window reload so the unit test can spy/stub it
   * (a real navigation throws "Not implemented" under jsdom). NOT part of the secret
   * surface — it triggers a same-origin reload only.
   */
  function reloadWindow(): void {
    window.location.reload()
  }

  /** Clear the cached session user + CSRF token (no network call). */
  function signOut(): void {
    _csrf = null
    hasSession.value = false
    user.value = null
    demoRole.value = null
  }

  /**
   * Legacy Bearer-PAT accessor (preserved for the api client's optional Authorization
   * attach). Returns null on the console human path — no PAT is used for the session.
   */
  function getToken(): string | null {
    return null
  }

  /** Read the JS-readable CSRF token for the X-CSRF-Token header (never the session id). */
  function getCsrfToken(): string | null {
    return _csrf
  }

  return {
    user,
    currentUser,
    role,
    tenants,
    activeTenant,
    demoRole,
    effectiveRole,
    setDemoRole,
    isAuthenticated,
    login,
    logout,
    hydrate,
    switchTenant,
    reloadWindow,
    signOut,
    getToken,
    getCsrfToken,
  }
})
