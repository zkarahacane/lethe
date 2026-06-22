// MappingTab — masked-by-default + admin reveal + inheritance + save (UI-15/SC#4/SC#1).
//
// Proves the Phase-17 security + interaction contract:
//   (1) every Original cell shows the masked placeholder on first paint, and the
//       reveal control is ABSENT for a member (RoleGate hide)
//   (2) for an admin, clicking Reveal calls POST .../reveal and swaps in
//       resp.original for THAT one row only (other rows stay masked); the revealed
//       value never lands in web-storage
//   (3) inherited=true renders the "Using Organization defaults"/inherited
//       indicator; inherited=false renders the overridden indicator
//   (4) a toggle + Save PUTs the per-repo config
//
// The api client is mocked so get/post/put call shapes are asserted precisely.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type {
  MappingConfigDTO,
  MappingEntryDTO,
  MappingPreviewResponse,
  MappingStatsDTO,
  MeDTO,
  Role,
} from '@/api/types'

const getMock = vi.fn()
const postMock = vi.fn()
const putMock = vi.fn()

vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
  post: (path: string, body: unknown) => postMock(path, body),
  put: (path: string, body: unknown) => putMock(path, body),
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import MappingTab from '@/views/MappingTab.vue'

const MASK = '••••••••'

const entries: MappingEntryDTO[] = [
  { id: 'fqdn:app.prod.internal', category: 'fqdn', fake: 'atlas.ridge.local', masked: MASK },
  { id: 'ipv4:10.42.3.15', category: 'ipv4', fake: '10.91.7.22', masked: MASK },
]

const inheritedConfig: MappingConfigDTO = {
  disabled_categories: [],
  scope: 'internal TLDs only',
  allowlist: [],
  extra_fqdn_tlds: [],
  extra_namespace_suffixes: [],
  inherited: true,
}

const overriddenConfig: MappingConfigDTO = {
  ...inheritedConfig,
  disabled_categories: ['ipv4'],
  inherited: false,
}

const stats: MappingStatsDTO = {
  total: 42,
  counts: { fqdn: 20, ipv4: 10, namespace: 8, hostname: 4 },
  last_clone_at: '2026-05-30T09:00:00Z',
}

function meWithRole(role: Role): MeDTO {
  return {
    user: { id: 'usr_1', tenant_id: 'org_1', email: 'x@acme.example', role, status: 'active', created_at: '2026-01-01T00:00:00Z', token_count: 0, grant_count: 0 },
    tokens: [],
    grants: [],
    tenants: [],
    active_tenant_id: 'org_1',
  }
}

function wireGet(config: MappingConfigDTO): void {
  getMock.mockImplementation((path: string) => {
    if (path.endsWith('/mapping/config')) return Promise.resolve(structuredClone(config))
    if (path.endsWith('/mapping/stats')) return Promise.resolve(structuredClone(stats))
    if (path.endsWith('/mappings')) return Promise.resolve(structuredClone(entries))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
}

async function mountTab(role: Role, config: MappingConfigDTO = inheritedConfig) {
  setActivePinia(createPinia())
  useAuthStore().user = meWithRole(role)
  wireGet(config)
  const wrapper = mount(MappingTab, {
    props: { repoId: 'repo_1' },
    global: { stubs: { teleport: true } },
  })
  await flushPromises()
  return wrapper
}

describe('MappingTab — masked-by-default + admin reveal + inheritance', () => {
  beforeEach(() => {
    getMock.mockReset()
    postMock.mockReset()
    putMock.mockReset()
  })
  afterEach(() => vi.clearAllMocks())

  it('masks every Original cell on first paint and HIDES the reveal control for a member', async () => {
    const wrapper = await mountTab('member')
    const cells = wrapper.findAll('[data-test="mapping-original"]')
    expect(cells).toHaveLength(entries.length)
    for (const cell of cells) {
      expect(cell.text()).toContain(MASK)
    }
    // RoleGate hide: a member never sees a reveal control.
    expect(wrapper.find('[data-test="mapping-reveal"]').exists()).toBe(false)
  })

  it('admin reveal calls POST .../reveal and swaps in the original for ONE row only', async () => {
    const wrapper = await mountTab('admin')
    const reveals = wrapper.findAll('[data-test="mapping-reveal"]')
    expect(reveals.length).toBe(entries.length)

    postMock.mockResolvedValueOnce({ original: 'app.prod.internal' })
    await reveals[0].trigger('click')
    await flushPromises()

    expect(postMock).toHaveBeenCalledTimes(1)
    expect(postMock).toHaveBeenCalledWith(
      '/api/v1/repos/repo_1/mappings/' + encodeURIComponent(entries[0].id) + '/reveal',
      {},
    )

    const cells = wrapper.findAll('[data-test="mapping-original"]')
    // Row 0 now shows the revealed original; row 1 stays masked.
    expect(cells[0].text()).toContain('app.prod.internal')
    expect(cells[0].text()).not.toContain(MASK)
    expect(cells[1].text()).toContain(MASK)

    // SECURITY: the revealed original must never reach web-storage.
    const probe = 'app.prod.internal'
    expect(JSON.stringify(localStorage)).not.toContain(probe)
    expect(JSON.stringify(sessionStorage)).not.toContain(probe)
    expect(document.cookie).not.toContain(probe)
  })

  it('renders the "Using Organization defaults" indicator when inherited=true', async () => {
    const wrapper = await mountTab('admin', inheritedConfig)
    expect(wrapper.text()).toContain('Using Organization defaults')
    expect(wrapper.text()).not.toContain('overrides the Organization defaults')
  })

  it('renders the overridden indicator when inherited=false', async () => {
    const wrapper = await mountTab('admin', overriddenConfig)
    expect(wrapper.text()).toContain('overrides the Organization defaults')
    expect(wrapper.text()).not.toContain('Using Organization defaults')
  })

  it('the dry-run box is admin-only (RoleGate hide) — absent for a member', async () => {
    const member = await mountTab('member')
    expect(member.find('[data-test="dryrun-box"]').exists()).toBe(false)
    const admin = await mountTab('admin')
    expect(admin.find('[data-test="dryrun-box"]').exists()).toBe(true)
  })

  it('gates over-50-lines CLIENT-side (disabled Preview + amber copy, no POST)', async () => {
    const wrapper = await mountTab('admin')
    const tooLong = Array.from({ length: 51 }, (_, i) => `line ${i}`).join('\n')
    await wrapper.get('[data-test="dryrun-snippet"]').setValue(tooLong)
    await flushPromises()

    expect(wrapper.get('[data-test="dryrun-limit"]').text()).toContain(
      'Snippet is too long. Keep it to 50 lines or fewer.',
    )
    const previewBtn = wrapper.get('[data-test="dryrun-preview"]')
    expect(previewBtn.attributes('disabled')).toBeDefined()

    await previewBtn.trigger('click')
    await flushPromises()
    expect(postMock).not.toHaveBeenCalled()
  })

  it('surfaces a server 413 with the SAME locked amber copy', async () => {
    const wrapper = await mountTab('admin')
    await wrapper.get('[data-test="dryrun-snippet"]').setValue('one short line')
    await flushPromises()

    // Server-side 413 (a client passing snippet that the server still rejects).
    const { ApiResponseError } = await import('@/api/client')
    postMock.mockRejectedValueOnce(new ApiResponseError(413, 'too long'))
    await wrapper.get('[data-test="dryrun-preview"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-test="dryrun-limit"]').text()).toContain(
      'Snippet is too long. Keep it to 50 lines or fewer.',
    )
  })

  it('the preview match Original cell is ALWAYS masked (never a real original)', async () => {
    const wrapper = await mountTab('admin')
    await wrapper.get('[data-test="dryrun-snippet"]').setValue('connect 10.42.3.15')
    await flushPromises()

    postMock.mockResolvedValueOnce({
      anonymized: 'connect 10.91.7.22',
      matches: [
        { type: 'ipv4', original_masked: '••••••••', anonymized: '10.91.7.22', allowlisted: false },
      ],
    } satisfies MappingPreviewResponse)

    await wrapper.get('[data-test="dryrun-preview"]').trigger('click')
    await flushPromises()

    const cell = wrapper.get('[data-test="preview-original"]')
    expect(cell.text()).toContain('••••••••')
    // The response/match never carried the real original; nothing leaked to storage.
    expect(JSON.stringify(localStorage)).not.toContain('10.42.3.15')
  })

  it('a toggle + Save PUTs the per-repo config', async () => {
    const wrapper = await mountTab('admin', inheritedConfig)
    putMock.mockResolvedValueOnce(structuredClone(overriddenConfig))

    // Toggle the first pattern (fqdn) off, then Save.
    const toggles = wrapper.findAll('[role="switch"]')
    expect(toggles.length).toBe(4)
    await toggles[0].trigger('click')

    await wrapper.get('[data-test="mapping-save"]').trigger('click')
    await flushPromises()

    expect(putMock).toHaveBeenCalledTimes(1)
    const [path, body] = putMock.mock.calls[0]
    expect(path).toBe('/api/v1/repos/repo_1/mapping/config')
    // fqdn was toggled OFF, so it must appear in disabled_categories.
    expect((body as MappingConfigDTO).disabled_categories).toContain('fqdn')
  })
})
