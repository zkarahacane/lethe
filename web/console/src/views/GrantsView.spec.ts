// Proves the grants matrix (UI-06, D-08, success criterion #4):
//   - it builds a user x repo cell for EVERY pair from ONE tenant-wide grant
//     fetch (GET /api/v1/grants with no query params) + the users + repos lists
//   - exactly one of four cells is granted given one seeded grant
//   - an admin click on an EMPTY cell POSTs a grant and the cell becomes granted
//     IMMEDIATELY, with NO full re-fetch of the three lists (local reactive update)
//   - a click on a GRANTED cell DELETEs it and the cell clears immediately
//   - a member (non-admin effective role) cannot toggle (RoleGate-disabled)
//
// The api client is mocked so we can assert get/post/del call counts precisely.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { GrantDTO, MeDTO, RepoDTO, Role, UserDTO } from '@/api/types'

// Mock the api client module — every fetch the view makes goes through here.
const getMock = vi.fn()
const postMock = vi.fn()
const delMock = vi.fn()

vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
  post: (path: string, body: unknown) => postMock(path, body),
  del: (path: string) => delMock(path),
  // Re-export the error classes the view imports.
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import GrantsView from '@/views/GrantsView.vue'

const users: UserDTO[] = [
  { id: 'usr_1', tenant_id: 'org_1', email: 'a@acme.example', role: 'member', status: 'active', created_at: '2026-01-01T00:00:00Z', token_count: 0, grant_count: 0 },
  { id: 'usr_2', tenant_id: 'org_1', email: 'b@acme.example', role: 'member', status: 'active', created_at: '2026-01-02T00:00:00Z', token_count: 0, grant_count: 0 },
]

const repos: RepoDTO[] = [
  { id: 'repo_1', tenant_id: 'org_1', path: 'team/api', upstream: 'https://x/api.git', upstream_auth_type: 'public', created_at: '2026-01-01T00:00:00Z' },
  { id: 'repo_2', tenant_id: 'org_1', path: 'team/web', upstream: 'https://x/web.git', upstream_auth_type: 'public', created_at: '2026-01-02T00:00:00Z' },
]

// One seeded grant: usr_1 has read on repo_1. repo_path is "" on the admin
// grants-matrix path (it is populated only on /me — D-03).
const grants: GrantDTO[] = [
  { id: 'grant_1', user_id: 'usr_1', repo_id: 'repo_1', repo_path: '', permission: 'read', created_at: '2026-01-01T00:00:00Z' },
]

function meWithRole(role: Role): MeDTO {
  return {
    user: { id: 'usr_admin', tenant_id: 'org_1', email: 'admin@acme.example', role, status: 'active', created_at: '2026-01-01T00:00:00Z', token_count: 0, grant_count: 0 },
    tokens: [],
    grants: [],
    tenants: [],
    active_tenant_id: 'org_1',
  }
}

function wireGetMock(): void {
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/users') return Promise.resolve(structuredClone(users))
    if (path === '/api/v1/repos') return Promise.resolve(structuredClone(repos))
    if (path === '/api/v1/grants') return Promise.resolve(structuredClone(grants))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
}

async function mountAsAdmin() {
  setActivePinia(createPinia())
  useAuthStore().user = meWithRole('admin')
  wireGetMock()
  const wrapper = mount(GrantsView, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

describe('GrantsView — user x repo matrix', () => {
  beforeEach(() => {
    getMock.mockReset()
    postMock.mockReset()
    delMock.mockReset()
  })

  afterEach(() => {
    vi.clearAllMocks()
  })

  it('fetches the tenant-wide grant list with NO query params, plus users and repos', async () => {
    await mountAsAdmin()
    const paths = getMock.mock.calls.map((c) => c[0])
    expect(paths).toContain('/api/v1/users')
    expect(paths).toContain('/api/v1/repos')
    // Tenant-wide: no user_id / repo_id query params (D-08).
    expect(paths).toContain('/api/v1/grants')
    expect(paths.some((p: string) => p.startsWith('/api/v1/grants?'))).toBe(false)
  })

  it('renders a cell for every user x repo pair with exactly one granted', async () => {
    const wrapper = await mountAsAdmin()
    const cells = wrapper.findAll('[data-test="grant-cell"]')
    expect(cells).toHaveLength(users.length * repos.length) // 2 x 2 = 4
    const granted = wrapper.findAll('[data-test="grant-cell"][data-granted="true"]')
    expect(granted).toHaveLength(1)
  })

  it('admin click on an EMPTY cell POSTs a grant and the cell becomes granted without re-fetching the lists', async () => {
    const wrapper = await mountAsAdmin()
    const getCallsBefore = getMock.mock.calls.length

    postMock.mockResolvedValueOnce({
      id: 'grant_new',
      user_id: 'usr_2',
      repo_id: 'repo_2',
      repo_path: '',
      permission: 'read',
      created_at: '2026-02-01T00:00:00Z',
    } satisfies GrantDTO)

    // usr_2 x repo_2 is the empty cell.
    const emptyCell = wrapper.get('[data-test="grant-cell"][data-user="usr_2"][data-repo="repo_2"]')
    expect(emptyCell.attributes('data-granted')).toBe('false')

    await emptyCell.trigger('click')
    await flushPromises()

    expect(postMock).toHaveBeenCalledTimes(1)
    expect(postMock).toHaveBeenCalledWith('/api/v1/grants', {
      user_id: 'usr_2',
      repo_id: 'repo_2',
      permission: 'read',
    })

    // The cell reflects the grant immediately.
    const updated = wrapper.get('[data-test="grant-cell"][data-user="usr_2"][data-repo="repo_2"]')
    expect(updated.attributes('data-granted')).toBe('true')

    // NO full re-fetch: the three list GETs did not run again.
    expect(getMock.mock.calls.length).toBe(getCallsBefore)
  })

  it('click on a GRANTED cell DELETEs it and the cell clears immediately', async () => {
    const wrapper = await mountAsAdmin()
    delMock.mockResolvedValueOnce(undefined)

    const grantedCell = wrapper.get('[data-test="grant-cell"][data-user="usr_1"][data-repo="repo_1"]')
    expect(grantedCell.attributes('data-granted')).toBe('true')

    await grantedCell.trigger('click')
    await flushPromises()

    expect(delMock).toHaveBeenCalledTimes(1)
    expect(delMock).toHaveBeenCalledWith('/api/v1/grants/grant_1')

    const cleared = wrapper.get('[data-test="grant-cell"][data-user="usr_1"][data-repo="repo_1"]')
    expect(cleared.attributes('data-granted')).toBe('false')
  })

  it('renders compact R/W chips and a legend instead of verbose access text (BL-04)', async () => {
    const wrapper = await mountAsAdmin()
    const text = wrapper.text()
    // The old verbose copy is gone.
    expect(text).not.toContain('no access')
    // Legend documents R (read/clone) and W (write/push).
    expect(text).toContain('Read · clone')
    expect(text).toContain('Write · push')
    // Every cell renders exactly two R/W chips.
    const grantedCell = wrapper.get('[data-test="grant-cell"][data-user="usr_1"][data-repo="repo_1"]')
    expect(grantedCell.findAll('.rw')).toHaveLength(2)
    // The granted (read) cell lights R but not W.
    expect(grantedCell.find('.rw--on').exists()).toBe(true)
    expect(grantedCell.find('.rw--write').exists()).toBe(false)
    // An ungranted cell lights neither.
    const emptyCell = wrapper.get('[data-test="grant-cell"][data-user="usr_2"][data-repo="repo_2"]')
    expect(emptyCell.find('.rw--on').exists()).toBe(false)
    expect(emptyCell.find('.rw--write').exists()).toBe(false)
  })

  it('shows a per-repo grant count derived from the loaded lookup (BL-04)', async () => {
    const wrapper = await mountAsAdmin()
    // One seeded grant on repo_1, none on repo_2.
    const text = wrapper.text()
    expect(text).toContain('1 granted')
    expect(text).toContain('0 granted')
  })

  it('a member (non-admin) cannot toggle a cell — no post/del fires on click', async () => {
    setActivePinia(createPinia())
    useAuthStore().user = meWithRole('member')
    wireGetMock()
    const wrapper = mount(GrantsView, { global: { stubs: { teleport: true } } })
    await flushPromises()

    const emptyCell = wrapper.get('[data-test="grant-cell"][data-user="usr_2"][data-repo="repo_2"]')
    await emptyCell.trigger('click')
    await flushPromises()

    expect(postMock).not.toHaveBeenCalled()
    expect(delMock).not.toHaveBeenCalled()
  })
})
