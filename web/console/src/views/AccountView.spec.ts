// AccountView (UI-10, SC#1) — the member-facing My Account screen.
//
// These tests prove the load-bearing security + UX contract (D-01, D-02, D-03):
//   - identity / tokens / grants come ONLY from the cached /me (auth.user) —
//     the view NEVER calls the admin-gated /users/:id, /tokens?user_id=, or
//     /grants?user_id= endpoints (those 403 a member). The ONLY mount fetches
//     are the two member-safe sources: GET /api/v1/settings (public_url host)
//     and GET /api/v1/tenants/{tenant_id} (the caller's own slug).
//   - each grant renders a copyable clone command built from the gateway host
//     (settings.public_url) + the tenant slug + the grant's repo_path, with a
//     LITERAL <your-token> placeholder — NEVER the live PAT, NEVER the upstream.
//   - the tokens section renders metadata only (TokenDTO has no secret field).
//   - a 502 settings failure renders the ErrorState 502 state (not a raw string);
//     a non-502 failure surfaces the inline error + Retry.
//   - the "Create token" affordance opens TokenCreateModal.
//
// The api client is mocked so we can assert get() call paths precisely, and the
// auth store getToken() is stubbed to a sentinel PAT we assert is NEVER rendered.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { GrantDTO, MeDTO, SettingsDTO, TenantDTO, TokenDTO } from '@/api/types'

// The sentinel live PAT — getToken() returns it; it must NEVER appear in the DOM.
const LIVE_PAT = 'lethe_pat_SECRET_DO_NOT_RENDER_abcdef123456'
const UPSTREAM_HOST = 'gitlab.internal.upstream.example'

const getMock = vi.fn()

// The error classes are defined INSIDE the factory (vi.mock is hoisted to the top
// of the file, so it cannot close over module-level class declarations). The view
// + auth store both import from this module, so re-export AuthError too.
vi.mock('@/api/client', () => {
  class AuthError extends Error {}
  class NetworkError extends Error {
    constructor() {
      super("Couldn't reach the gateway. Check your connection and retry.")
      this.name = 'NetworkError'
    }
  }
  class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
      this.name = 'ApiResponseError'
    }
  }
  return {
    get: (path: string) => getMock(path),
    AuthError,
    NetworkError,
    ApiResponseError,
  }
})

import { ApiResponseError, NetworkError } from '@/api/client'
import AccountView from '@/views/AccountView.vue'

const tokens: TokenDTO[] = [
  {
    id: 'tok_1',
    user_id: 'usr_1',
    name: 'laptop',
    scopes: ['read'],
    expires_at: null,
    created_at: '2026-01-01T00:00:00Z',
    last_used_at: null,
  },
]

const grants: GrantDTO[] = [
  {
    id: 'grant_1',
    user_id: 'usr_1',
    repo_id: 'repo_uuid_should_not_render',
    repo_path: 'team/api',
    permission: 'read',
    created_at: '2026-01-01T00:00:00Z',
  },
]

function me(): MeDTO {
  return {
    user: {
      id: 'usr_1',
      tenant_id: 'org_1',
      email: 'member@acme.example',
      role: 'member',
      status: 'active',
      created_at: '2026-01-01T00:00:00Z',
      token_count: 0,
      grant_count: 0,
    },
    tokens: structuredClone(tokens),
    grants: structuredClone(grants),
    tenants: [],
    active_tenant_id: 'org_1',
  }
}

const settings: SettingsDTO = {
  public_url: 'https://gateway.lethe.example',
  git_listener: ':8080',
  management_listener: ':8081',
  tls_mode: 'TLS terminated at ingress',
  token_policy: { default_expiry: '90 days', rotation_reminder: '30 days' },
  password_login_enabled: true,
}

const tenant: TenantDTO = {
  id: 'org_1',
  slug: 'acme',
  name: 'Acme',
  status: 'active',
  created_at: '2026-01-01T00:00:00Z',
}

function wireHappyGet(): void {
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/settings') return Promise.resolve(structuredClone(settings))
    if (path === '/api/v1/tenants/org_1') return Promise.resolve(structuredClone(tenant))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
}

async function mountAccount() {
  setActivePinia(createPinia())
  const auth = useAuthStore()
  auth.user = me()
  // Stub getToken to the sentinel live PAT — the clone command must never use it.
  vi.spyOn(auth, 'getToken').mockReturnValue(LIVE_PAT)
  const wrapper = mount(AccountView, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

describe('AccountView — member self-service', () => {
  beforeEach(() => {
    getMock.mockReset()
  })
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('renders identity + token metadata from the cached /me with NO admin-gated fetch', async () => {
    wireHappyGet()
    const wrapper = await mountAccount()

    // Identity + token metadata come from cache.
    expect(wrapper.text()).toContain('member@acme.example')
    expect(wrapper.text()).toContain('laptop')

    const paths = getMock.mock.calls.map((c) => c[0] as string)
    // The ONLY two fetches are the member-safe host + own-slug sources.
    expect(paths).toContain('/api/v1/settings')
    expect(paths).toContain('/api/v1/tenants/org_1')
    // NEVER the admin-gated identity/tokens/grants endpoints (those 403 a member).
    expect(paths.some((p) => p.startsWith('/api/v1/users/'))).toBe(false)
    expect(paths.some((p) => p.startsWith('/api/v1/tokens'))).toBe(false)
    expect(paths.some((p) => p.startsWith('/api/v1/grants'))).toBe(false)
  })

  it('renders a clone command with the gateway host + repo_path + <your-token>, never the PAT or upstream', async () => {
    wireHappyGet()
    const wrapper = await mountAccount()

    const text = wrapper.text()
    // The literal non-secret placeholder is present.
    expect(text).toContain('<your-token>')
    // The gateway host (from public_url) and the human repo_path are present.
    expect(text).toContain('gateway.lethe.example')
    expect(text).toContain('team/api')
    // The tenant slug is present (clone URL uses it as user + path prefix).
    expect(text).toContain('acme')
    // The live PAT and any upstream substring are ABSENT.
    expect(text).not.toContain(LIVE_PAT)
    expect(text).not.toContain(UPSTREAM_HOST)
    // The repo UUID is not used as the clone path.
    expect(text).not.toContain('repo_uuid_should_not_render')
  })

  it('never renders a token secret (TokenDTO carries no secret field)', async () => {
    wireHappyGet()
    const wrapper = await mountAccount()
    // No raw token material — the sentinel PAT must not leak via the tokens section.
    expect(wrapper.text()).not.toContain(LIVE_PAT)
  })

  it('renders the ErrorState 502 state when GET /api/v1/settings rejects with a 502', async () => {
    getMock.mockImplementation((path: string) => {
      if (path === '/api/v1/settings') {
        return Promise.reject(new ApiResponseError(502, 'The upstream repository is unavailable. Try again shortly.'))
      }
      if (path === '/api/v1/tenants/org_1') return Promise.resolve(structuredClone(tenant))
      return Promise.reject(new Error('unexpected GET ' + path))
    })
    const wrapper = await mountAccount()
    // The 502 ErrorState renders its sanitized "upstream unavailable" copy + a Retry.
    expect(wrapper.text()).toContain('Upstream unavailable')
    expect(wrapper.find('[data-test="error-retry"]').exists()).toBe(true)
  })

  it('surfaces the inline error + Retry on a non-502 settings failure', async () => {
    getMock.mockImplementation((path: string) => {
      if (path === '/api/v1/settings') return Promise.reject(new NetworkError())
      if (path === '/api/v1/tenants/org_1') return Promise.resolve(structuredClone(tenant))
      return Promise.reject(new Error('unexpected GET ' + path))
    })
    const wrapper = await mountAccount()
    // A generic 5xx/transport failure stays inline (not the full-page 502 state).
    expect(wrapper.text()).not.toContain('Upstream unavailable')
    expect(wrapper.find('.state--error').exists()).toBe(true)
  })

  it('opens TokenCreateModal from the Create token affordance', async () => {
    wireHappyGet()
    const wrapper = await mountAccount()

    const createBtn = wrapper.find('[data-test="token-create"]')
    expect(createBtn.exists()).toBe(true)

    // Modal closed initially: the create form is not in the DOM.
    expect(wrapper.find('[data-test="token-create-form"]').exists()).toBe(false)

    await createBtn.trigger('click')
    await flushPromises()

    // The modal opened — its create form is now rendered.
    expect(wrapper.find('[data-test="token-create-form"]').exists()).toBe(true)
  })
})
