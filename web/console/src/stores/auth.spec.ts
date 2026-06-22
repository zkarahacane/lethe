// Proves the session-auth invariants for the auth store (T-19-06-XSS):
//   - login(email, password) POSTs /api/v1/auth/login (email+password only, no
//     tenant — UI-17), caches the user, and holds the CSRF token in a module
//     closure — NEVER the session id (which lives only in the httpOnly cookie the
//     SPA can never read) and NEVER in any web-storage surface.
//   - a 401 login throws InvalidCredentialsError with a generic, non-enumerating
//     message.
//   - logout() POSTs /api/v1/auth/logout and clears the cached user + CSRF token.
//   - hydrate() re-establishes the session user from GET /me on boot (now carrying
//     tenants[] + active_tenant_id); a 401 leaves the store signed out.
//   - tenants / activeTenant derive from the cached MeDTO (the multi-tenant
//     contract Plan 23-02's switcher consumes).
//   - switchTenant(id) POSTs /api/v1/me/active-tenant (CSRF via the client closure),
//     swaps the cached MeDTO to the refreshed one, then reloads the window (via a
//     stubbable indirection so jsdom does not throw).
//   - getCsrfToken() exposes ONLY the JS-readable CSRF token (the double-submit
//     value), never the session id.

import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { configureClient } from '@/api/client'
import { useAuthStore, InvalidCredentialsError } from '@/stores/auth'
import type { LoginResponse, MeDTO, TenantMembershipDTO } from '@/api/types'

const EMAIL = 'op@acme.example'
const PASSWORD = 'correct-horse-battery-staple'
const CSRF = 'csrf_tok_abc123readablevalue'
// The token the hydrate() re-prime fetches from GET /api/v1/auth/csrf after a
// reload — deliberately DISTINCT from the login CSRF so a re-prime assertion can
// tell the two apart.
const CSRF_REPRIMED = 'csrf_tok_reprimed_after_reload'

const LOGIN_FIXTURE: LoginResponse = {
  user: {
    id: 'usr_1',
    tenant_id: 'org_8fq2k1',
    email: EMAIL,
    role: 'admin',
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
    token_count: 0,
    grant_count: 0,
  },
  csrf_token: CSRF,
}

const MEMBERSHIP_ONE: TenantMembershipDTO = {
  id: 'org_8fq2k1',
  slug: 'acme',
  name: 'Acme',
  role: 'admin',
}

const MEMBERSHIP_TWO: TenantMembershipDTO = {
  id: 'org_zr4n9p',
  slug: 'globex',
  name: 'Globex',
  role: 'member',
}

const ME_FIXTURE: MeDTO = {
  user: LOGIN_FIXTURE.user,
  tokens: [],
  grants: [],
  tenants: [],
  active_tenant_id: 'org_8fq2k1',
}

function mockLoginOk(): void {
  vi.stubGlobal(
    'fetch',
    vi.fn(async () =>
      new Response(JSON.stringify(LOGIN_FIXTURE), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    ),
  )
}

function mockOk(body: unknown): void {
  vi.stubGlobal(
    'fetch',
    vi.fn(async () =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    ),
  )
}

function mock401(): void {
  vi.stubGlobal(
    'fetch',
    vi.fn(async () =>
      new Response('401 Unauthorized\n', {
        status: 401,
        headers: { 'Content-Type': 'text/plain; charset=utf-8' },
      }),
    ),
  )
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

/**
 * Stub fetch routing by path: GET /api/v1/me -> ME_FIXTURE (200), and
 * GET /api/v1/auth/csrf -> the supplied csrf Response (default 200
 * `{ csrf_token: CSRF_REPRIMED }`). request() in client.ts calls the real fetch,
 * so we dispatch on String(input). Returns the spy so a test can assert the
 * /auth/csrf path was hit.
 */
function mockHydrateWithCsrf(csrf?: () => Response): ReturnType<typeof vi.fn> {
  const spy = vi.fn(async (input: RequestInfo | URL) => {
    const path = String(input)
    if (path === '/api/v1/auth/csrf') {
      return csrf ? csrf() : jsonResponse({ csrf_token: CSRF_REPRIMED })
    }
    // Default: GET /api/v1/me (and any other path) returns the session user.
    return jsonResponse(ME_FIXTURE)
  })
  vi.stubGlobal('fetch', spy)
  return spy
}

describe('auth store — session login holds only the JS CSRF token in a closure', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    const auth = useAuthStore()
    configureClient({
      getToken: () => auth.getToken(),
      getCsrfToken: () => auth.getCsrfToken(),
      onUnauthorized: () => auth.signOut(),
      redirectToSignIn: () => {},
    })
    localStorage.clear()
    sessionStorage.clear()
    document.cookie.split(';').forEach((c) => {
      const name = c.split('=')[0]?.trim()
      if (name) {
        document.cookie = `${name}=;expires=Thu, 01 Jan 1970 00:00:00 GMT;path=/`
      }
    })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('login() authenticates, caches the user, and primes the CSRF token', async () => {
    mockLoginOk()
    const auth = useAuthStore()

    expect(auth.isAuthenticated).toBe(false)
    await auth.login(EMAIL, PASSWORD)

    expect(auth.isAuthenticated).toBe(true)
    expect(auth.currentUser?.user.role).toBe('admin')
    expect(auth.getCsrfToken()).toBe(CSRF)
    // The console no longer uses a PAT for the human path.
    expect(auth.getToken()).toBeNull()
  })

  it('login() POSTs /api/v1/auth/login with the email+password body (no tenant — UI-17)', async () => {
    let capturedInit: RequestInit | undefined
    let capturedPath: string | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        capturedPath = String(input)
        capturedInit = init
        return new Response(JSON.stringify(LOGIN_FIXTURE), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )
    const auth = useAuthStore()

    await auth.login(EMAIL, PASSWORD)

    expect(capturedPath).toBe('/api/v1/auth/login')
    expect(capturedInit?.method).toBe('POST')
    // No tenant key — the active tenant defaults from the session server-side.
    expect(capturedInit?.body).toBe(JSON.stringify({ email: EMAIL, password: PASSWORD }))
  })

  it('never writes the CSRF token or any secret to localStorage, sessionStorage, or cookies', async () => {
    mockLoginOk()
    const auth = useAuthStore()

    await auth.login(EMAIL, PASSWORD)

    // No key in either web-storage surface; no JS-written cookie holding a secret.
    expect(localStorage.length).toBe(0)
    expect(sessionStorage.length).toBe(0)

    const allLocal = Object.keys(localStorage).map((k) => localStorage.getItem(k) ?? '')
    const allSession = Object.keys(sessionStorage).map((k) => sessionStorage.getItem(k) ?? '')
    // The CSRF token (and the password) must not be discoverable via web storage.
    expect(allLocal.some((v) => v.includes(CSRF) || v.includes(PASSWORD))).toBe(false)
    expect(allSession.some((v) => v.includes(CSRF) || v.includes(PASSWORD))).toBe(false)
    expect(document.cookie.includes(CSRF)).toBe(false)
    expect(document.cookie.includes(PASSWORD)).toBe(false)
  })

  it('throws InvalidCredentialsError on a 401 login with a generic, non-enumerating message', async () => {
    mock401()
    const auth = useAuthStore()

    const err = await auth.login(EMAIL, PASSWORD).catch((e) => e)
    expect(err).toBeInstanceOf(InvalidCredentialsError)
    // Generic — never email-vs-password specific (no enumeration oracle).
    expect((err as Error).message.toLowerCase()).not.toContain('email')
    expect((err as Error).message.toLowerCase()).not.toContain('password')

    expect(auth.isAuthenticated).toBe(false)
    expect(auth.getCsrfToken()).toBeNull()
    expect(auth.currentUser).toBeNull()
  })

  it('logout() POSTs /api/v1/auth/logout and clears the cached user + CSRF token', async () => {
    mockLoginOk()
    const auth = useAuthStore()
    await auth.login(EMAIL, PASSWORD)
    expect(auth.getCsrfToken()).toBe(CSRF)

    let capturedPath: string | undefined
    let capturedMethod: string | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        capturedPath = String(input)
        capturedMethod = init?.method
        return new Response(null, { status: 204 })
      }),
    )

    await auth.logout()

    expect(capturedPath).toBe('/api/v1/auth/logout')
    expect(capturedMethod).toBe('POST')
    expect(auth.isAuthenticated).toBe(false)
    expect(auth.getCsrfToken()).toBeNull()
    expect(auth.currentUser).toBeNull()
  })

  it('hydrate() re-establishes the session user from GET /me on boot', async () => {
    mockOk(ME_FIXTURE)
    const auth = useAuthStore()

    expect(auth.isAuthenticated).toBe(false)
    await auth.hydrate()

    expect(auth.isAuthenticated).toBe(true)
    expect(auth.currentUser?.user.email).toBe(EMAIL)
  })

  it('hydrate() leaves the store signed out when /me returns 401', async () => {
    mock401()
    const auth = useAuthStore()

    await auth.hydrate()

    expect(auth.isAuthenticated).toBe(false)
    expect(auth.currentUser).toBeNull()
  })

  it('hydrate() re-primes the CSRF token from GET /api/v1/auth/csrf after /me succeeds', async () => {
    const spy = mockHydrateWithCsrf()
    const auth = useAuthStore()

    // After a hard reload the in-memory closure is empty until the re-prime lands.
    expect(auth.getCsrfToken()).toBeNull()

    await auth.hydrate()

    expect(auth.isAuthenticated).toBe(true)
    // The next unsafe request would now carry this re-primed token (no more 403).
    expect(auth.getCsrfToken()).toBe(CSRF_REPRIMED)
    // The re-prime hit the dedicated endpoint.
    const csrfHit = spy.mock.calls.some((c) => String(c[0]) === '/api/v1/auth/csrf')
    expect(csrfHit).toBe(true)
  })

  it('hydrate() stays authenticated when the CSRF re-prime call fails', async () => {
    // /me succeeds (200 ME_FIXTURE), but /auth/csrf fails with a 503 envelope.
    // A 503 (NOT a 401 — a 401 would correctly bounce via the client interceptor)
    // must be swallowed: the session established by /me stays authenticated.
    mockHydrateWithCsrf(() =>
      jsonResponse({ error: 'session plane not wired' }, 503),
    )
    const auth = useAuthStore()

    await auth.hydrate()

    // The just-established session is intact — the failed re-prime did NOT sign out.
    expect(auth.isAuthenticated).toBe(true)
    expect(auth.currentUser?.user.email).toBe(EMAIL)
    // The re-prime did not land; getCsrfToken() may be null but must not throw.
    expect(() => auth.getCsrfToken()).not.toThrow()
  })

  it('hydrate() re-prime writes no secret to web storage', async () => {
    mockHydrateWithCsrf()
    const auth = useAuthStore()

    await auth.hydrate()

    // No key in either web-storage surface (the re-prime introduces no storage write).
    expect(localStorage.length).toBe(0)
    expect(sessionStorage.length).toBe(0)

    const allLocal = Object.keys(localStorage).map((k) => localStorage.getItem(k) ?? '')
    const allSession = Object.keys(sessionStorage).map((k) => sessionStorage.getItem(k) ?? '')
    // The re-primed CSRF token must not be discoverable via web storage or cookies.
    expect(allLocal.some((v) => v.includes(CSRF_REPRIMED))).toBe(false)
    expect(allSession.some((v) => v.includes(CSRF_REPRIMED))).toBe(false)
    expect(document.cookie.includes(CSRF_REPRIMED)).toBe(false)
  })

  it('signOut() clears the cached user and CSRF token without a network call', () => {
    const auth = useAuthStore()
    auth.signOut()
    expect(auth.isAuthenticated).toBe(false)
    expect(auth.getCsrfToken()).toBeNull()
    expect(auth.currentUser).toBeNull()
  })

  it('tenants / activeTenant derive from the hydrated MeDTO (active_tenant_id picks the membership)', async () => {
    // /me carries two memberships, with the active tenant pointing at the SECOND.
    mockOk({
      ...ME_FIXTURE,
      tenants: [MEMBERSHIP_ONE, MEMBERSHIP_TWO],
      active_tenant_id: MEMBERSHIP_TWO.id,
    } satisfies MeDTO)
    const auth = useAuthStore()

    await auth.hydrate()

    expect(auth.tenants).toHaveLength(2)
    expect(auth.tenants.map((m) => m.id)).toEqual([MEMBERSHIP_ONE.id, MEMBERSHIP_TWO.id])
    // activeTenant is the membership whose id === active_tenant_id (the second).
    expect(auth.activeTenant?.id).toBe(MEMBERSHIP_TWO.id)
    expect(auth.activeTenant?.slug).toBe('globex')
  })

  it('tenants is [] and activeTenant is null when there is no cached session', () => {
    const auth = useAuthStore()
    expect(auth.tenants).toEqual([])
    expect(auth.activeTenant).toBeNull()
  })

  it('switchTenant() POSTs /api/v1/me/active-tenant, swaps the cached MeDTO, and reloads', async () => {
    const auth = useAuthStore()
    // Stub the hard reload so jsdom does not throw on a navigation. The store's
    // reloadWindow() seam calls window.location.reload(); spy on that directly so
    // the assertion holds regardless of Pinia's action wrapping.
    const reloadSpy = vi.fn()
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: { ...window.location, reload: reloadSpy },
    })

    const REFRESHED: MeDTO = {
      ...ME_FIXTURE,
      tenants: [MEMBERSHIP_ONE, MEMBERSHIP_TWO],
      active_tenant_id: MEMBERSHIP_TWO.id,
      user: { ...LOGIN_FIXTURE.user, tenant_id: MEMBERSHIP_TWO.id, role: 'member' },
    }

    let capturedPath: string | undefined
    let capturedInit: RequestInit | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        capturedPath = String(input)
        capturedInit = init
        return new Response(JSON.stringify(REFRESHED), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    await auth.switchTenant(MEMBERSHIP_TWO.id)

    expect(capturedPath).toBe('/api/v1/me/active-tenant')
    expect(capturedInit?.method).toBe('POST')
    expect(capturedInit?.body).toBe(JSON.stringify({ tenant_id: MEMBERSHIP_TWO.id }))
    // The cached MeDTO is swapped to the refreshed one (new active tenant + role).
    expect(auth.activeTenant?.id).toBe(MEMBERSHIP_TWO.id)
    expect(auth.role).toBe('member')
    // And a full page reload is triggered (via the stubbable indirection).
    expect(reloadSpy).toHaveBeenCalledTimes(1)
  })

  it('switchTenant() rethrows on a 401 so the client 401 interceptor bounces', async () => {
    const auth = useAuthStore()
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: { ...window.location, reload: vi.fn() },
    })
    mock401()

    await expect(auth.switchTenant('org_zr4n9p')).rejects.toThrow()
  })
})
