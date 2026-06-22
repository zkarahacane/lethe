// Proves the table-richness enrichments (BL-01):
//   - UsersView renders an AvatarChip per member row and a role pill whose tone
//     distinguishes admin (solid) from member (neutral)
//   - TokensView renders each scope as its own pill and flags a token expiring
//     within 14 days with the amber "expiring-soon" warning pill (while an already-
//     expired token stays the red "Expired" pill and a far-future one stays plain)
//
// The api client get() is mocked per-view; vue-router is stubbed (the views import
// RouterLink / useRoute). The auth store is real (pinia) for TokensView's user_id
// fallback. Mirrors EmptyStates.spec.ts's mock idiom.

import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { TokenDTO, UserDTO } from '@/api/types'

const getMock = vi.fn()

// TokensView fetches its list via the client's listTokens() helper now (BL-01c).
// Route it through getMock with the SAME path-dispatch the helper builds so the
// per-view mountWith() resolver keys on '/api/v1/tokens' unchanged: scoped ->
// '/api/v1/tokens?user_id=<id>', org-wide -> '/api/v1/tokens'.
vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
  listTokens: (userId?: string) =>
    getMock(
      userId !== undefined && userId !== ''
        ? '/api/v1/tokens?user_id=' + encodeURIComponent(userId)
        : '/api/v1/tokens',
    ),
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import UsersView from '@/views/UsersView.vue'
import TokensView from '@/views/TokensView.vue'

vi.mock('vue-router', () => ({
  RouterLink: { name: 'RouterLink', template: '<a><slot /></a>', props: ['to', 'custom'] },
  useRoute: () => ({ query: {} }),
}))

const ME = {
  user: {
    id: 'usr_self',
    tenant_id: 'org_1',
    email: 'self@acme.example',
    role: 'member',
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
  },
  tokens: [],
  grants: [],
}

function isoInDays(days: number): string {
  return new Date(Date.now() + days * 24 * 60 * 60 * 1000).toISOString()
}

async function mountWith(Component: unknown, resourcePath: string, list: unknown[]) {
  setActivePinia(createPinia())
  getMock.mockReset()
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/me') return Promise.resolve(structuredClone(ME))
    if (path.startsWith(resourcePath)) return Promise.resolve(structuredClone(list))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
  // Seed an authenticated session (session-auth: hydrate() validates via /me).
  await useAuthStore().hydrate().catch(() => undefined)
  const wrapper = mount(Component as never, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

afterEach(() => {
  vi.clearAllMocks()
})

describe('UsersView — avatar + role-pill richness (BL-01)', () => {
  const members: UserDTO[] = [
    { id: 'usr_a', tenant_id: 'org_1', email: 'ada.lovelace@acme.example', role: 'admin', status: 'active', created_at: '2026-01-01T00:00:00Z', token_count: 3, grant_count: 2 },
    { id: 'usr_b', tenant_id: 'org_1', email: 'grace@acme.example', role: 'member', status: 'active', created_at: '2026-01-02T00:00:00Z', token_count: 0, grant_count: 5 },
  ]

  it('renders an avatar chip per member with derived initials', async () => {
    const wrapper = await mountWith(UsersView, '/api/v1/users', members)
    const avatars = wrapper.findAll('.avatar')
    expect(avatars).toHaveLength(2)
    expect(avatars[0].text()).toBe('AL') // ada.lovelace -> AL
    expect(avatars[1].text()).toBe('GR') // grace -> first two letters
  })

  it('distinguishes the admin role pill (solid) from the member pill (neutral)', async () => {
    const wrapper = await mountWith(UsersView, '/api/v1/users', members)
    // The admin row carries a solid pill; the member row does not.
    expect(wrapper.find('.pill--solid').exists()).toBe(true)
    expect(wrapper.text()).toContain('Admin')
    expect(wrapper.text()).toContain('Member')
  })

  it('renders the token/grant count columns straight off the list DTO (BL-01b)', async () => {
    const wrapper = await mountWith(UsersView, '/api/v1/users', members)
    const tokenCounts = wrapper.findAll('[data-test="user-token-count"]').map((c) => c.text())
    const grantCounts = wrapper.findAll('[data-test="user-grant-count"]').map((c) => c.text())
    // One cell per member row, in list order — read verbatim off token_count /
    // grant_count (no extra fetch). A zero count still renders "0".
    expect(tokenCounts).toEqual(['3', '0'])
    expect(grantCounts).toEqual(['2', '5'])
    // The TOKENS/GRANTS column headers are present.
    expect(wrapper.text()).toContain('Tokens')
    expect(wrapper.text()).toContain('Grants')
  })
})

describe('TokensView — scope pills + amber expiry-soon (BL-01)', () => {
  const tokens: TokenDTO[] = [
    // Expiring soon (within 14 days) -> amber warning pill.
    { id: 'tok_soon', user_id: 'usr_self', name: 'ci-runner', scopes: ['clone', 'push'], expires_at: isoInDays(5), created_at: '2026-01-01T00:00:00Z', last_used_at: null },
    // Already expired -> red Expired pill.
    { id: 'tok_old', user_id: 'usr_self', name: 'legacy', scopes: ['clone'], expires_at: isoInDays(-3), created_at: '2026-01-01T00:00:00Z', last_used_at: null },
    // Far-future -> plain date, no warning pill.
    { id: 'tok_far', user_id: 'usr_self', name: 'long-lived', scopes: ['clone'], expires_at: isoInDays(120), created_at: '2026-01-01T00:00:00Z', last_used_at: null },
  ]

  it('renders each scope as its own pill', async () => {
    const wrapper = await mountWith(TokensView, '/api/v1/tokens', tokens)
    // The two-scope token contributes two scope pills inside one .scopes cell.
    const scopeGroups = wrapper.findAll('.scopes')
    expect(scopeGroups).toHaveLength(3)
    expect(scopeGroups[0].findAll('.pill')).toHaveLength(2)
    expect(scopeGroups[0].text()).toContain('clone')
    expect(scopeGroups[0].text()).toContain('push')
  })

  it('flags an expiring-soon token amber, keeps expired red, and leaves far-future plain', async () => {
    const wrapper = await mountWith(TokensView, '/api/v1/tokens', tokens)
    // Scope to the token table — the AppShell top bar also renders a `demo`
    // warning pill, which is not what we are asserting here.
    const tableEl = wrapper.get('.table')
    const expiry = tableEl.findAll('.pill--warning').map((p) => p.text())
    const expired = tableEl.findAll('.pill--negative').map((p) => p.text())
    // Exactly one amber "Expires …" pill — the 5-day token. The far-future
    // (120d) token is NOT flagged.
    expect(expiry).toHaveLength(1)
    expect(expiry[0]).toContain('Expires')
    // The expired token keeps the red "Expired …" pill.
    expect(expired).toHaveLength(1)
    expect(expired[0]).toContain('Expired')
  })
})
