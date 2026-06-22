// RepoForm (UI-11, BL-02, D-01/D-04/D-14) — the new/edit repository form.
//
// These tests cover the BL-02 form-control contract:
//   - the three upstream-auth radio-cards render (token / SSH key / public) with
//     the SSH-key card DISABLED (deferred to V2, GW-V2-03 — the UpstreamAuthType
//     union has no ssh_key member);
//   - selecting token vs public updates the hidden `repo-auth` mirror <select>
//     value (and token reveals the request-only credential input, D-04);
//   - the slug-prefix split field shows the locked org-slug prefix (fetched from
//     the caller's tenant) plus an editable path input;
//   - the inherit/override segmented control toggles the underlying state — proven
//     via the hidden `repo-anon-override` checkbox mirror (anonymizeOverride).
//
// The api client is mocked: the org slug is fetched from GET /api/v1/tenants/:id
// (same source as AccountView); the auth store is seeded so currentUser carries a
// tenant_id (otherwise the fetch is skipped).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { MeDTO, TenantDTO } from '@/api/types'

const getMock = vi.fn()
const postMock = vi.fn()
const patchMock = vi.fn()

vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
  post: (path: string, body: unknown) => postMock(path, body),
  patch: (path: string, body: unknown) => patchMock(path, body),
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import RepoForm from '@/components/RepoForm.vue'

const ORG_SLUG = 'acme'

function tenant(): TenantDTO {
  return {
    id: 'org_1',
    slug: ORG_SLUG,
    name: 'Acme',
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
  }
}

function adminMe(): MeDTO {
  return {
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
    tenants: [],
    active_tenant_id: 'org_1',
  }
}

// Mount a create-mode form with the auth store seeded so the tenant fetch fires.
async function mountForm() {
  setActivePinia(createPinia())
  const auth = useAuthStore()
  auth.user = adminMe()
  const wrapper = mount(RepoForm, {
    props: { mode: 'create' as const },
    global: { stubs: { teleport: true } },
  })
  await flushPromises()
  return wrapper
}

describe('RepoForm — BL-02 form controls', () => {
  beforeEach(() => {
    getMock.mockReset()
    postMock.mockReset()
    patchMock.mockReset()
    // The org slug is fetched on mount from GET /api/v1/tenants/:id.
    getMock.mockResolvedValue(tenant())
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('renders the three upstream-auth radio-cards with the SSH-key card disabled', async () => {
    const wrapper = await mountForm()

    const token = wrapper.find('[data-test="repo-auth-token"]')
    const ssh = wrapper.find('[data-test="repo-auth-ssh_key"]')
    const pub = wrapper.find('[data-test="repo-auth-public"]')

    expect(token.exists()).toBe(true)
    expect(ssh.exists()).toBe(true)
    expect(pub.exists()).toBe(true)

    // The SSH-key card is rendered for visual fidelity but DISABLED (V2 deferral).
    expect(ssh.attributes('disabled')).toBeDefined()
    // The selectable cards are not disabled.
    expect(token.attributes('disabled')).toBeUndefined()
    expect(pub.attributes('disabled')).toBeUndefined()
  })

  it('the SSH-key card cannot be selected (click is a no-op)', async () => {
    const wrapper = await mountForm()
    const select = wrapper.get('[data-test="repo-auth"]')
    const before = (select.element as HTMLSelectElement).value

    await wrapper.get('[data-test="repo-auth-ssh_key"]').trigger('click')
    await flushPromises()

    // The hidden mirror keeps its prior value — SSH is never the selected mode.
    expect((select.element as HTMLSelectElement).value).toBe(before)
    expect((select.element as HTMLSelectElement).value).not.toBe('ssh_key')
  })

  it('selecting token vs public updates the hidden mirror <select> value', async () => {
    const wrapper = await mountForm()
    const select = wrapper.get('[data-test="repo-auth"]')

    // Default is public (no repo prop).
    expect((select.element as HTMLSelectElement).value).toBe('public')

    // Select token: the hidden mirror reflects it and the credential input appears.
    await wrapper.get('[data-test="repo-auth-token"]').trigger('click')
    await flushPromises()
    expect((select.element as HTMLSelectElement).value).toBe('token')
    expect(wrapper.find('[data-test="repo-credential"]').exists()).toBe(true)

    // Back to public: the mirror reflects it and the credential input is hidden.
    await wrapper.get('[data-test="repo-auth-public"]').trigger('click')
    await flushPromises()
    expect((select.element as HTMLSelectElement).value).toBe('public')
    expect(wrapper.find('[data-test="repo-credential"]').exists()).toBe(false)
  })

  it('shows the locked org-slug prefix plus an editable path input', async () => {
    const wrapper = await mountForm()

    // The fetched org slug renders as the locked prefix segment.
    expect(getMock).toHaveBeenCalledWith('/api/v1/tenants/org_1')
    expect(wrapper.get('.rf__prefix').text()).toBe(ORG_SLUG + '/')

    // The path input is editable in create mode (not disabled/readonly).
    const path = wrapper.get('[data-test="repo-path"]')
    expect(path.attributes('disabled')).toBeUndefined()
    expect(path.attributes('readonly')).toBeUndefined()
    await path.setValue('team/service')
    expect((path.element as HTMLInputElement).value).toBe('team/service')
  })

  it('falls back to a generic prefix when the tenant slug cannot be fetched', async () => {
    getMock.mockRejectedValue(new Error('boom'))
    const wrapper = await mountForm()

    // Decorative only — the form never breaks; the placeholder prefix is shown.
    expect(wrapper.get('.rf__prefix').text()).toBe('<org-slug>/')
  })

  it('the inherit/override segmented control toggles anonymizeOverride (hidden checkbox mirror)', async () => {
    const wrapper = await mountForm()
    const mirror = wrapper.get('[data-test="repo-anon-override"]')

    // Defaults to inherit: the hidden checkbox is unchecked.
    expect((mirror.element as HTMLInputElement).checked).toBe(false)

    // Click Override: the underlying anonymizeOverride flips true.
    await wrapper.get('[data-test="repo-anon-override-seg"]').trigger('click')
    await flushPromises()
    expect((mirror.element as HTMLInputElement).checked).toBe(true)

    // Click Inherit: it flips back to false.
    await wrapper.get('[data-test="repo-anon-inherit"]').trigger('click')
    await flushPromises()
    expect((mirror.element as HTMLInputElement).checked).toBe(false)
  })
})
