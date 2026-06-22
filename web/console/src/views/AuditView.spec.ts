// Proves the audit log screen (UI-07, D-15/D-16/D-17/D-18):
//   - mount fetches GET /api/v1/audit (server-side filtering, not Array.filter)
//   - a mgmt-plane row renders pill--mgmt; a git-plane row renders pill--neutral
//   - a denied verdict renders pill--negative
//   - changing the actor filter RE-FETCHES from the server with actor= in the
//     query (cursor reset) — the get call count increases and carries the param
//   - a full page shows "Load more"; clicking appends the next page passing the
//     last row's created_at as ?before=<lastCreatedAt>
//   - export buttons are disabled when the result is empty, enabled when non-empty
//   - the export GET is an authenticated direct browser GET (via fetch, NOT the typed
//     JSON client) carrying `credentials: 'same-origin'` so the httpOnly session
//     cookie rides along (19-06 — no PAT on the console path; getToken() returns null)
//
// The api client get() is mocked; the global fetch (used by the authenticated CSV/JSON
// export download) is spied.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { AuditEventDTO } from '@/api/types'

const getMock = vi.fn()

vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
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

// AuditView reads ?action= via useRoute() to seed the action filter (the
// Push-review tab's "View in audit log" deep link, 29-05). Stub the established
// pattern (RouterLink passthrough + minimal useRoute); per-test query override.
let routeQuery: Record<string, string> = {}
vi.mock('vue-router', () => ({
  RouterLink: { name: 'RouterLink', template: '<a><slot /></a>', props: ['to', 'custom'] },
  useRoute: () => ({ query: routeQuery }),
}))

import AuditView from '@/views/AuditView.vue'

// A full page is PAGE_LIMIT rows (so "Load more" shows). The view requests
// limit=25; the spec mirrors that so a full page triggers hasMore.
const PAGE_LIMIT = 25

function makeEvent(i: number, over: Partial<AuditEventDTO> = {}): AuditEventDTO {
  return {
    id: `evt_${i}`,
    tenant_id: 'org_1',
    plane: 'mgmt',
    actor: `actor${i}@acme.example`,
    action: 'user.created',
    resource: `usr_${i}`,
    result: 'ok',
    detail: null,
    created_at: `2026-03-${String((i % 28) + 1).padStart(2, '0')}T00:00:00Z`,
    ...over,
  }
}

// A mixed first page: a mgmt/ok row, a git/ok row, and a mgmt/denied row.
const mixedPage: AuditEventDTO[] = [
  makeEvent(1, { plane: 'mgmt', result: 'ok', action: 'user.created' }),
  makeEvent(2, { plane: 'git', result: 'ok', action: 'git.clone' }),
  makeEvent(3, { plane: 'mgmt', result: 'denied', action: 'token.revoked' }),
]

// A full page (PAGE_LIMIT rows) so the "Load more" cursor control appears.
function fullPage(): AuditEventDTO[] {
  return Array.from({ length: PAGE_LIMIT }, (_, i) => makeEvent(i + 1))
}

async function mountView() {
  setActivePinia(createPinia())
  // Seed an authenticated session (session-auth: hydrate() validates via /me; the
  // export then authenticates via the httpOnly session cookie, not a PAT).
  await useAuthStore().hydrate().catch(() => undefined)
  const wrapper = mount(AuditView, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

describe('AuditView — audit log screen', () => {
  beforeEach(() => {
    getMock.mockReset()
    // Default: no deep-link query (tests override to exercise ?action= seeding).
    routeQuery = {}
    // Default: a mixed first page (not full -> no Load more unless overridden).
    getMock.mockResolvedValue(structuredClone(mixedPage))
    // signIn() validates the PAT via get('/api/v1/me'); make that resolve too.
    getMock.mockImplementation((path: string) => {
      if (path === '/api/v1/me') {
        return Promise.resolve({
          user: {
            id: 'usr_admin',
            tenant_id: 'org_1',
            email: 'admin@acme.example',
            role: 'admin',
            status: 'active',
            created_at: '2026-01-01T00:00:00Z',
          },
          tokens: [],
          grants: [],
        })
      }
      if (path.startsWith('/api/v1/audit')) {
        return Promise.resolve(structuredClone(mixedPage))
      }
      return Promise.reject(new Error('unexpected GET ' + path))
    })
  })

  afterEach(() => {
    vi.clearAllMocks()
    vi.unstubAllGlobals()
  })

  it('fetches /api/v1/audit on mount (server-side, not client filtering)', async () => {
    await mountView()
    const auditCalls = getMock.mock.calls
      .map((c) => c[0] as string)
      .filter((p) => p.startsWith('/api/v1/audit'))
    expect(auditCalls.length).toBeGreaterThanOrEqual(1)
    expect(auditCalls[0]).toContain('/api/v1/audit')
    // The cursor model requests a bounded page.
    expect(auditCalls[0]).toContain('limit=')
  })

  it('seeds the action filter from ?action= (the Push-review deep link, 29-05)', async () => {
    routeQuery = { action: 'git.push.held' }
    await mountView()
    const auditCalls = getMock.mock.calls
      .map((c) => c[0] as string)
      .filter((p) => p.startsWith('/api/v1/audit'))
    expect(auditCalls.length).toBeGreaterThanOrEqual(1)
    // The first fetch already carries the seeded server-side action filter,
    // URL-encoded via URLSearchParams (never interpolated raw).
    expect(auditCalls[0]).toContain('action=git.push.held')
  })

  it('renders a mgmt-plane chip as pill--mgmt and a git-plane chip as pill--neutral', async () => {
    const wrapper = await mountView()
    // Scope to the plane chips inside the table (NOT the nav role pill) via data-test.
    const planeChips = wrapper.findAll('[data-test="plane-chip"]')
    expect(planeChips.length).toBe(mixedPage.length)
    const classes = planeChips.map((c) => c.classes())
    // Row 1 is mgmt, row 2 is git, row 3 is mgmt.
    expect(classes[0]).toContain('pill--mgmt')
    expect(classes[1]).toContain('pill--neutral')
    expect(classes[2]).toContain('pill--mgmt')
  })

  it('renders a denied verdict as pill--negative', async () => {
    const wrapper = await mountView()
    const verdictChips = wrapper.findAll('[data-test="verdict-chip"]')
    expect(verdictChips.length).toBe(mixedPage.length)
    // Row 3 is the denied verdict.
    expect(verdictChips[2].classes()).toContain('pill--negative')
    // Rows 1 & 2 are ok -> positive.
    expect(verdictChips[0].classes()).toContain('pill--positive')
  })

  it('changing the actor filter re-fetches from the server with actor= (cursor reset)', async () => {
    const wrapper = await mountView()
    const before = getMock.mock.calls.filter((c) => (c[0] as string).startsWith('/api/v1/audit')).length

    const actorInput = wrapper.get('input[aria-label="Filter by actor"]')
    await actorInput.setValue('alice')
    await flushPromises()

    const auditCalls = getMock.mock.calls
      .map((c) => c[0] as string)
      .filter((p) => p.startsWith('/api/v1/audit'))
    // A new server fetch fired carrying the actor param.
    expect(auditCalls.length).toBeGreaterThan(before)
    expect(auditCalls.some((p) => p.includes('actor=alice'))).toBe(true)
  })

  it('shows "Load more" on a full page and appends with before=<lastCreatedAt>', async () => {
    const page = fullPage()
    getMock.mockImplementation((path: string) => {
      if (path === '/api/v1/me') {
        return Promise.resolve({
          user: { id: 'u', tenant_id: 'org_1', email: 'a@a', role: 'admin', status: 'active', created_at: '2026-01-01T00:00:00Z' },
          tokens: [],
          grants: [],
        })
      }
      if (path.startsWith('/api/v1/audit')) {
        return Promise.resolve(structuredClone(page))
      }
      return Promise.reject(new Error('unexpected GET ' + path))
    })

    const wrapper = await mountView()
    const lastCreatedAt = page[page.length - 1].created_at

    const loadMore = wrapper.find('[data-test="load-more"]')
    expect(loadMore.exists()).toBe(true)

    await loadMore.trigger('click')
    await flushPromises()

    const auditCalls = getMock.mock.calls
      .map((c) => c[0] as string)
      .filter((p) => p.startsWith('/api/v1/audit'))
    expect(auditCalls.some((p) => p.includes('before=' + encodeURIComponent(lastCreatedAt)))).toBe(true)
  })

  it('disables export buttons when empty and enables them when non-empty', async () => {
    // Empty result first.
    getMock.mockImplementation((path: string) => {
      if (path === '/api/v1/me') {
        return Promise.resolve({
          user: { id: 'u', tenant_id: 'org_1', email: 'a@a', role: 'admin', status: 'active', created_at: '2026-01-01T00:00:00Z' },
          tokens: [],
          grants: [],
        })
      }
      if (path.startsWith('/api/v1/audit')) {
        return Promise.resolve([])
      }
      return Promise.reject(new Error('unexpected GET ' + path))
    })
    const emptyWrapper = await mountView()
    const emptyCsv = emptyWrapper.get('[data-test="export-csv"]')
    expect((emptyCsv.element as HTMLButtonElement).disabled).toBe(true)

    // Non-empty result: re-point the audit mock to a populated page.
    getMock.mockImplementation((path: string) => {
      if (path === '/api/v1/me') {
        return Promise.resolve({
          user: { id: 'u', tenant_id: 'org_1', email: 'a@a', role: 'admin', status: 'active', created_at: '2026-01-01T00:00:00Z' },
          tokens: [],
          grants: [],
        })
      }
      if (path.startsWith('/api/v1/audit')) {
        return Promise.resolve(structuredClone(mixedPage))
      }
      return Promise.reject(new Error('unexpected GET ' + path))
    })
    const nonEmpty = await mountView()
    const csvBtn = nonEmpty.get('[data-test="export-csv"]')
    expect((csvBtn.element as HTMLButtonElement).disabled).toBe(false)
  })

  it('export performs an authenticated direct GET on the session cookie (credentials: same-origin, no Bearer on the console path)', async () => {
    const fetchSpy = vi.fn().mockResolvedValue({
      ok: true,
      blob: () => Promise.resolve(new Blob(['x'], { type: 'text/csv' })),
    })
    vi.stubGlobal('fetch', fetchSpy)
    // jsdom lacks createObjectURL/revokeObjectURL — stub them so the download path runs.
    vi.stubGlobal('URL', {
      createObjectURL: vi.fn(() => 'blob:fake'),
      revokeObjectURL: vi.fn(),
    })

    const wrapper = await mountView()
    const csvBtn = wrapper.get('[data-test="export-csv"]')
    await csvBtn.trigger('click')
    await flushPromises()

    expect(fetchSpy).toHaveBeenCalledTimes(1)
    const [url, init] = fetchSpy.mock.calls[0]
    expect(String(url)).toContain('/api/v1/audit/export?format=csv')
    // The session cookie authenticates the export — sent via credentials, not a header.
    expect((init as RequestInit).credentials).toBe('same-origin')
    // The console human path holds no PAT, so no Authorization header is attached.
    const headers = (init as RequestInit).headers as Record<string, string>
    expect(headers.Authorization).toBeUndefined()
  })
})
