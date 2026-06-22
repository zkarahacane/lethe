// Proves the TokensView org-wide admin vs scoped/member branching + OWNER column
// (BL-01c):
//   - ADMIN at the top-level Tokens view (no ?user_id=) sees the ORG-WIDE list:
//     GET /api/v1/tokens with NO param, and an OWNER column rendering each token's
//     owner_email (AvatarChip + mono email)
//   - ADMIN navigated WITH ?user_id=<id> sees the SCOPED single-user list:
//     GET /api/v1/tokens?user_id=<id>, and NO OWNER column
//   - a MEMBER (no ?user_id=) sees only their own tokens: GET
//     /api/v1/tokens?user_id=<self>, NO OWNER column
//   - the scope pills + amber expiry-soon highlighting (BL-01) survive in every
//     variant
//
// listTokens() is mocked to record its argument so we can assert the org-wide call
// passes NO user_id and the scoped calls pass one. The route query and the
// authenticated role are both controllable per test.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { MeDTO, Role, TokenDTO } from '@/api/types'

const listTokensMock = vi.fn()
const getMock = vi.fn()

vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
  listTokens: (userId?: string) => listTokensMock(userId),
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

// A mutable route query the mock useRoute() reads, so each test can drive the
// ?user_id= branch without re-mocking the module.
let routeQuery: Record<string, string> = {}
vi.mock('vue-router', () => ({
  RouterLink: { name: 'RouterLink', template: '<a><slot /></a>', props: ['to', 'custom'] },
  useRoute: () => ({ query: routeQuery }),
}))

import TokensView from '@/views/TokensView.vue'

function isoInDays(days: number): string {
  return new Date(Date.now() + days * 24 * 60 * 60 * 1000).toISOString()
}

function meWithRole(role: Role): MeDTO {
  return {
    user: { id: 'usr_self', tenant_id: 'org_1', email: 'self@acme.example', role, status: 'active', created_at: '2026-01-01T00:00:00Z', token_count: 0, grant_count: 0 },
    tokens: [],
    grants: [],
    tenants: [],
    active_tenant_id: 'org_1',
  }
}

// Org-wide list: each token carries owner_email (admin path only). One token is
// expiring soon (5d) to prove the amber pill survives the org-wide variant.
const orgWideTokens: TokenDTO[] = [
  { id: 'tok_1', user_id: 'usr_a', owner_email: 'ada.lovelace@acme.example', name: 'ci', scopes: ['clone', 'push'], expires_at: isoInDays(5), created_at: '2026-01-01T00:00:00Z', last_used_at: null },
  { id: 'tok_2', user_id: 'usr_b', owner_email: 'grace@acme.example', name: 'deploy', scopes: ['clone'], expires_at: null, created_at: '2026-01-02T00:00:00Z', last_used_at: null },
]

// Scoped list: no owner_email (single-user / member path).
const scopedTokens: TokenDTO[] = [
  { id: 'tok_3', user_id: 'usr_target', name: 'laptop', scopes: ['clone'], expires_at: isoInDays(5), created_at: '2026-01-01T00:00:00Z', last_used_at: null },
]

async function mountAs(role: Role, query: Record<string, string>, list: TokenDTO[]) {
  setActivePinia(createPinia())
  listTokensMock.mockReset()
  getMock.mockReset()
  routeQuery = query
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/me') return Promise.resolve(structuredClone(meWithRole(role)))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
  listTokensMock.mockResolvedValue(structuredClone(list))
  await useAuthStore().hydrate().catch(() => undefined)
  const wrapper = mount(TokensView, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  routeQuery = {}
})

afterEach(() => {
  vi.clearAllMocks()
})

describe('TokensView — org-wide admin OWNER column (BL-01c)', () => {
  it('admin with no user_id fetches the org-wide list (no param) and renders an OWNER column', async () => {
    const wrapper = await mountAs('admin', {}, orgWideTokens)
    // Org-wide: listTokens called with NO user_id.
    expect(listTokensMock).toHaveBeenCalledTimes(1)
    expect(listTokensMock).toHaveBeenCalledWith(undefined)
    // The OWNER header + one owner cell per token, each with the owner email.
    expect(wrapper.text()).toContain('Owner')
    const owners = wrapper.findAll('[data-test="token-owner"]')
    expect(owners).toHaveLength(2)
    expect(owners[0].text()).toContain('ada.lovelace@acme.example')
    expect(owners[1].text()).toContain('grace@acme.example')
    // The AvatarChip monogram renders alongside the email.
    expect(owners[0].find('.avatar').text()).toBe('AL')
    // The scope pills + amber expiry-soon highlighting survive (BL-01).
    const tableEl = wrapper.get('.table')
    expect(tableEl.findAll('.scopes')).toHaveLength(2)
    expect(tableEl.findAll('.pill--warning')).toHaveLength(1)
  })
})

describe('TokensView — scoped / member variants (BL-01c)', () => {
  it('admin WITH a ?user_id= fetches that user scoped and renders NO OWNER column', async () => {
    const wrapper = await mountAs('admin', { user_id: 'usr_target' }, scopedTokens)
    // Scoped: listTokens called with the explicit target id.
    expect(listTokensMock).toHaveBeenCalledTimes(1)
    expect(listTokensMock).toHaveBeenCalledWith('usr_target')
    // No OWNER column / owner cells.
    expect(wrapper.text()).not.toContain('Owner')
    expect(wrapper.findAll('[data-test="token-owner"]')).toHaveLength(0)
    // Scope pills + amber expiry survive.
    expect(wrapper.get('.table').findAll('.pill--warning')).toHaveLength(1)
  })

  it('a member with no user_id fetches only their own tokens (self-scoped) and NO OWNER column', async () => {
    const wrapper = await mountAs('member', {}, scopedTokens)
    // Member self-scopes to the signed-in identity (usr_self) — never org-wide.
    expect(listTokensMock).toHaveBeenCalledTimes(1)
    expect(listTokensMock).toHaveBeenCalledWith('usr_self')
    expect(wrapper.text()).not.toContain('Owner')
    expect(wrapper.findAll('[data-test="token-owner"]')).toHaveLength(0)
  })
})
