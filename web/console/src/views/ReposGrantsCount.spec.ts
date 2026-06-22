// Proves the ReposView GRANTS column (BL-01a):
//   - the view derives each repo's grant count from ONE tenant-wide grant fetch
//     (GET /api/v1/grants with no query params) aggregated by repo_id — NO
//     per-repo fetch
//   - the rendered count per row matches the aggregation (including 0 for a repo
//     with no grants)
//
// The api client get() is mocked so we can both feed controlled lists AND assert
// the grant fetch is tenant-wide (no params) and made exactly once. Mirrors the
// EmptyStates/GrantsView mock idiom; the auth store is real (pinia).

import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { GrantDTO, RepoDTO } from '@/api/types'

const getMock = vi.fn()

vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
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

vi.mock('vue-router', () => ({
  RouterLink: { name: 'RouterLink', template: '<a><slot /></a>', props: ['to', 'custom'] },
  useRoute: () => ({ query: {} }),
}))

const ME = {
  user: {
    id: 'usr_admin',
    tenant_id: 'org_1',
    email: 'admin@acme.example',
    role: 'admin',
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
    token_count: 0,
    grant_count: 0,
  },
  tokens: [],
  grants: [],
}

const repos: RepoDTO[] = [
  { id: 'repo_1', tenant_id: 'org_1', path: 'team/api', upstream: 'https://x/api.git', upstream_auth_type: 'public', created_at: '2026-01-01T00:00:00Z' },
  { id: 'repo_2', tenant_id: 'org_1', path: 'team/web', upstream: 'https://x/web.git', upstream_auth_type: 'token', created_at: '2026-01-02T00:00:00Z' },
]

// repo_1 has two grants (different users), repo_2 has none.
const grants: GrantDTO[] = [
  { id: 'grant_1', user_id: 'usr_a', repo_id: 'repo_1', repo_path: '', permission: 'read', created_at: '2026-01-01T00:00:00Z' },
  { id: 'grant_2', user_id: 'usr_b', repo_id: 'repo_1', repo_path: '', permission: 'write', created_at: '2026-01-02T00:00:00Z' },
]

async function mountView() {
  setActivePinia(createPinia())
  getMock.mockReset()
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/me') return Promise.resolve(structuredClone(ME))
    if (path === '/api/v1/repos') return Promise.resolve(structuredClone(repos))
    if (path === '/api/v1/grants') return Promise.resolve(structuredClone(grants))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
  await useAuthStore().hydrate().catch(() => undefined)
  const wrapper = mount(ReposView, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

afterEach(() => {
  vi.clearAllMocks()
})

describe('ReposView — GRANTS count column (BL-01a)', () => {
  it('fetches the tenant-wide grant list ONCE with no query params (no per-repo fetch)', async () => {
    await mountView()
    const paths = getMock.mock.calls.map((c) => c[0] as string)
    // Exactly one tenant-wide grant fetch, with no user_id/repo_id params.
    const grantCalls = paths.filter((p) => p.startsWith('/api/v1/grants'))
    expect(grantCalls).toEqual(['/api/v1/grants'])
    expect(paths.some((p) => p.startsWith('/api/v1/grants?'))).toBe(false)
  })

  it('renders each repo grant count aggregated by repo_id, including 0', async () => {
    const wrapper = await mountView()
    const counts = wrapper.findAll('[data-test="repo-grant-count"]').map((c) => c.text())
    // repo_1 -> 2 grants, repo_2 -> 0. One cell per row, in list order.
    expect(counts).toEqual(['2', '0'])
    // The GRANTS column header is present.
    expect(wrapper.text()).toContain('Grants')
  })
})
