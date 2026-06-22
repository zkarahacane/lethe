// LetheignoreEditor — per-repo analysis-ignore (.letheignore) editor (admin-only).
//
// Proves the editor contract:
//   (1) on mount it loads patterns via getLetheignore(repoId) and renders each as
//       a removable chip
//   (2) adding a glob (Enter) + removing one mutates the working set; Save calls
//       setLetheignore(repoId, <updated array>) and re-hydrates from the echoed set
//   (3) a member never sees the panel (the whole card self-gates on isAdmin)
//   (4) a 502 from the load renders the shared upstream-unavailable ErrorState
//
// The api client is mocked so getLetheignore/setLetheignore call shapes are
// asserted precisely (same idiom as SuggestionPanel.spec.ts).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { LetheignoreConfig, MeDTO, Role } from '@/api/types'

const getLetheignoreMock = vi.fn()
const setLetheignoreMock = vi.fn()

vi.mock('@/api/client', () => ({
  getLetheignore: (repoId: string) => getLetheignoreMock(repoId),
  setLetheignore: (repoId: string, patterns: string[]) => setLetheignoreMock(repoId, patterns),
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import LetheignoreEditor from '@/components/LetheignoreEditor.vue'

function config(patterns: string[]): LetheignoreConfig {
  return { patterns }
}

function meWithRole(role: Role): MeDTO {
  return {
    user: {
      id: 'usr_1',
      tenant_id: 'org_1',
      email: 'x@acme.example',
      role,
      status: 'active',
      created_at: '2026-01-01T00:00:00Z',
      token_count: 0,
      grant_count: 0,
    },
    tokens: [],
    grants: [],
    tenants: [],
    active_tenant_id: 'org_1',
  }
}

function mountEditor(role: Role) {
  setActivePinia(createPinia())
  useAuthStore().user = meWithRole(role)
  return mount(LetheignoreEditor, { props: { repoId: 'repo_1' } })
}

describe('LetheignoreEditor — analysis-ignore editor (admin-only)', () => {
  beforeEach(() => {
    getLetheignoreMock.mockReset()
    setLetheignoreMock.mockReset()
  })
  afterEach(() => vi.clearAllMocks())

  it('loads patterns on mount and renders each as a removable chip', async () => {
    getLetheignoreMock.mockResolvedValueOnce(config(['vendor/**', '**/*.lock']))
    const wrapper = mountEditor('admin')
    await flushPromises()

    expect(getLetheignoreMock).toHaveBeenCalledTimes(1)
    expect(getLetheignoreMock).toHaveBeenCalledWith('repo_1')

    const chips = wrapper.findAll('[data-test="letheignore-editor"] .editor__entry').map((n) => n.text())
    expect(chips).toEqual(['vendor/**', '**/*.lock'])

    // The hint copy reads as "analysis ignore", not per-file overrides.
    expect(wrapper.get('[data-test="letheignore-hint"]').text()).toContain(
      'skipped during mapping analysis (Suggest)',
    )
  })

  it('adds a pattern via Enter then Save posts the updated array', async () => {
    getLetheignoreMock.mockResolvedValueOnce(config(['vendor/**']))
    const wrapper = mountEditor('admin')
    await flushPromises()

    const input = wrapper.get('[data-test="letheignore-input"]')
    await input.setValue('Dockerfile*')
    await input.trigger('keydown.enter')
    await flushPromises()

    const chips = wrapper.findAll('[data-test="letheignore-editor"] .editor__entry').map((n) => n.text())
    expect(chips).toEqual(['vendor/**', 'Dockerfile*'])

    setLetheignoreMock.mockResolvedValueOnce(config(['vendor/**', 'Dockerfile*']))
    await wrapper.get('[data-test="letheignore-save"]').trigger('click')
    await flushPromises()

    expect(setLetheignoreMock).toHaveBeenCalledTimes(1)
    const [repoId, posted] = setLetheignoreMock.mock.calls[0]
    expect(repoId).toBe('repo_1')
    expect(posted).toEqual(['vendor/**', 'Dockerfile*'])
  })

  it('removes a pattern then Save posts the trimmed array', async () => {
    getLetheignoreMock.mockResolvedValueOnce(config(['vendor/**', '**/*.lock', 'third_party/**']))
    const wrapper = mountEditor('admin')
    await flushPromises()

    // Remove the middle pattern (**/*.lock).
    const removes = wrapper.findAll('[data-test="letheignore-remove"]')
    expect(removes).toHaveLength(3)
    await removes[1].trigger('click')
    await flushPromises()

    const chips = wrapper.findAll('[data-test="letheignore-editor"] .editor__entry').map((n) => n.text())
    expect(chips).toEqual(['vendor/**', 'third_party/**'])

    setLetheignoreMock.mockResolvedValueOnce(config(['vendor/**', 'third_party/**']))
    await wrapper.get('[data-test="letheignore-save"]').trigger('click')
    await flushPromises()

    expect(setLetheignoreMock).toHaveBeenCalledTimes(1)
    expect(setLetheignoreMock.mock.calls[0][1]).toEqual(['vendor/**', 'third_party/**'])
  })

  it('does not add an empty or duplicate pattern', async () => {
    getLetheignoreMock.mockResolvedValueOnce(config(['vendor/**']))
    const wrapper = mountEditor('admin')
    await flushPromises()

    const input = wrapper.get('[data-test="letheignore-input"]')
    // Duplicate.
    await input.setValue('vendor/**')
    await input.trigger('keydown.enter')
    // Whitespace-only.
    await input.setValue('   ')
    await input.trigger('keydown.enter')
    await flushPromises()

    const chips = wrapper.findAll('[data-test="letheignore-editor"] .editor__entry').map((n) => n.text())
    expect(chips).toEqual(['vendor/**'])
  })

  it('does NOT render the panel for a member (whole card self-gates on isAdmin)', async () => {
    const wrapper = mountEditor('member')
    await flushPromises()

    expect(wrapper.find('[data-test="letheignore-panel"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="letheignore-editor"]').exists()).toBe(false)
    // A member never even triggers the load.
    expect(getLetheignoreMock).not.toHaveBeenCalled()
  })

  it('renders the shared 502 ErrorState when the load hits an unavailable upstream', async () => {
    const { ApiResponseError } = await import('@/api/client')
    getLetheignoreMock.mockRejectedValueOnce(new ApiResponseError(502, 'upstream down'))
    const wrapper = mountEditor('admin')
    await flushPromises()

    expect(wrapper.find('[data-test="letheignore-upstream"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('Upstream unavailable')
    // The editor itself is not rendered while the upstream is down.
    expect(wrapper.find('[data-test="letheignore-editor"]').exists()).toBe(false)
  })

  it('surfaces a non-502 load error inline', async () => {
    const { ApiResponseError } = await import('@/api/client')
    getLetheignoreMock.mockRejectedValueOnce(new ApiResponseError(500, 'boom'))
    const wrapper = mountEditor('admin')
    await flushPromises()

    // A 500 is not the dedicated 502 branch (the real client maps 5xx -> NetworkError,
    // but the contract here is: any non-502 ApiResponseError shows inline, not full-page).
    expect(wrapper.find('[data-test="letheignore-upstream"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="letheignore-load-error"]').exists()).toBe(true)
  })
})
