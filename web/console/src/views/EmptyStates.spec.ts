// Proves the per-list empty-vs-zero-results copy paths (UI-13, D-06):
//   - ReposView with repos=[] and filter='' renders the EMPTY-state copy
//     ("No repositories yet"), NOT the zero-results copy.
//   - ReposView with a non-empty source and a filter matching nothing renders the
//     ZERO-RESULTS copy ("No matching repositories"), NOT the empty-state copy.
//   - UsersView mirrors both paths over the email filter.
//   - TokensView (no client-side filter) renders its single empty-state copy
//     ("No tokens") when the token list is empty.
//
// The api client get() is mocked per-view so mount() resolves a controlled list.
// RouterLink is stubbed (the views import it from vue-router); the auth store is
// real (pinia) so TokensView's user_id fallback resolves a signed-in identity.

import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { RepoDTO, UserDTO, TokenDTO } from '@/api/types'

const getMock = vi.fn()

vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
  // TokensView lists via listTokens() now (BL-01c) — route it through getMock with
  // the same path-dispatch the helper builds so the resolver keys unchanged.
  listTokens: (userId?: string) =>
    getMock(
      userId !== undefined && userId !== ''
        ? '/api/v1/tokens?user_id=' + encodeURIComponent(userId)
        : '/api/v1/tokens',
    ),
  // Re-export the error classes the views import.
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import ReposView from '@/views/ReposView.vue'
import UsersView from '@/views/UsersView.vue'
import TokensView from '@/views/TokensView.vue'

// vue-router's useRoute()/RouterLink are pulled in by the views. Stub RouterLink to
// a passthrough anchor and provide a minimal useRoute (TokensView reads route.query).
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

function makeRepo(over: Partial<RepoDTO> = {}): RepoDTO {
  return {
    id: 'repo_1',
    tenant_id: 'org_1',
    path: 'team/service',
    upstream: 'https://upstream.example/team/service.git',
    upstream_auth_type: 'public',
    created_at: '2026-01-01T00:00:00Z',
    ...over,
  } as RepoDTO
}

function makeUser(over: Partial<UserDTO> = {}): UserDTO {
  return {
    id: 'usr_1',
    tenant_id: 'org_1',
    email: 'member@acme.example',
    role: 'member',
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
    ...over,
  } as UserDTO
}

// Mount a list view with get('/api/v1/<resource>') resolving the supplied list.
// signIn() validates via get('/api/v1/me'); that path resolves ME.
async function mountList(
  Component: unknown,
  resourcePath: string,
  list: unknown[],
) {
  setActivePinia(createPinia())
  getMock.mockReset()
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/me') return Promise.resolve(structuredClone(ME))
    // ReposView also fetches the tenant-wide grant list (BL-01a) to derive its
    // GRANTS column — resolve it to an empty array so the empty/zero-results copy
    // paths under test are unaffected.
    if (path === '/api/v1/grants') return Promise.resolve([])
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

describe('ReposView — empty vs zero-results copy (D-06)', () => {
  it('renders the EMPTY-state copy when no repos exist and no filter is active', async () => {
    const wrapper = await mountList(ReposView, '/api/v1/repos', [])
    const text = wrapper.text()
    expect(text).toContain('No repositories yet')
    expect(text).not.toContain('No matching repositories')
  })

  it('renders the ZERO-RESULTS copy when a filter matches nothing on a non-empty source', async () => {
    const wrapper = await mountList(ReposView, '/api/v1/repos', [makeRepo()])
    // Source is non-empty; type a filter that matches no path/upstream.
    const filterInput = wrapper.get('input[aria-label="Filter repositories"]')
    await filterInput.setValue('zzz-no-match')
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('No matching repositories')
    expect(text).not.toContain('No repositories yet')
  })
})

describe('UsersView — empty vs zero-results copy (D-06)', () => {
  it('renders the EMPTY-state copy when no members exist and no filter is active', async () => {
    const wrapper = await mountList(UsersView, '/api/v1/users', [])
    const text = wrapper.text()
    expect(text).toContain('No members yet')
    expect(text).not.toContain('No matching members')
  })

  it('renders the ZERO-RESULTS copy when a filter matches nothing on a non-empty source', async () => {
    const wrapper = await mountList(UsersView, '/api/v1/users', [makeUser()])
    const filterInput = wrapper.get('input[aria-label="Filter members"]')
    await filterInput.setValue('zzz-no-match')
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('No matching members')
    expect(text).not.toContain('No members yet')
  })
})

describe('TokensView — single empty-state copy (no filter, D-06)', () => {
  it('renders the empty-state copy when the token list is empty', async () => {
    const wrapper = await mountList(TokensView, '/api/v1/tokens', [] as TokenDTO[])
    const text = wrapper.text()
    expect(text).toContain('No tokens')
  })
})
