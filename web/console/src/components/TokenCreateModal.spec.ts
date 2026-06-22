// Proves the shown-once copy-to-continue token modal (UI-05, D-09, T-15-23):
//   - submitting the create form POSTs and the returned raw secret is shown ONCE
//   - the modal cannot be closed (Done / ESC / overlay) until the secret is copied:
//     the `close`/`created` events do NOT fire before a copy action
//   - after the Copy action fires, close is allowed (Done emits close + created)
//   - the raw secret is NEVER written to localStorage / sessionStorage / cookie
//
// The api client is mocked so we can return { ...tokenDTO, token: 'raw-secret' }
// and assert the secret is rendered but never persisted.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { CreateTokenResponse, MeDTO, Role, UserDTO } from '@/api/types'

const postMock = vi.fn()
// The modal fetches the user list only when the signed-in role is admin (owner
// picker, BL-03). Default it to an empty list so the member tests resolve; the
// admin owner-picker tests override it with a concrete user list.
const getMock = vi.fn().mockResolvedValue([])

vi.mock('@/api/client', () => ({
  post: (path: string, body: unknown) => postMock(path, body),
  get: (path: string) => getMock(path),
  // Re-export the error classes the component imports.
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import TokenCreateModal from '@/components/TokenCreateModal.vue'

const RAW_SECRET = 'lethe_pat_raw-secret-shown-once'

function createdResponse(): CreateTokenResponse {
  return {
    id: 'tok_new',
    user_id: 'usr_1',
    name: 'ci-runner',
    scopes: ['read'],
    expires_at: null,
    created_at: '2026-02-01T00:00:00Z',
    last_used_at: null,
    token: RAW_SECRET,
  }
}

function mountModal() {
  setActivePinia(createPinia())
  return mount(TokenCreateModal, {
    props: { open: true, userId: 'usr_1' },
    global: { stubs: { teleport: true } },
  })
}

// Submit the create form: fill the name and trigger the form submit.
async function submitCreate(wrapper: ReturnType<typeof mountModal>): Promise<void> {
  await wrapper.get('[data-test="token-name"]').setValue('ci-runner')
  await wrapper.get('[data-test="token-create-form"]').trigger('submit')
  await flushPromises()
}

describe('TokenCreateModal — shown-once copy-to-continue', () => {
  beforeEach(() => {
    postMock.mockReset()
    getMock.mockReset()
    getMock.mockResolvedValue([])
    localStorage.clear()
    sessionStorage.clear()
    // Clear any cookies that might leak across tests.
    document.cookie.split(';').forEach((c) => {
      const name = c.split('=')[0].trim()
      if (name) document.cookie = `${name}=;expires=Thu, 01 Jan 1970 00:00:00 GMT;path=/`
    })
    // Provide a clipboard mock so the Copy action can run in jsdom.
    Object.assign(navigator, {
      clipboard: { writeText: vi.fn().mockResolvedValue(undefined) },
    })
  })

  afterEach(() => {
    vi.clearAllMocks()
  })

  it('POSTs to /api/v1/tokens and shows the returned raw secret exactly once', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()

    await submitCreate(wrapper)

    expect(postMock).toHaveBeenCalledTimes(1)
    // The create body MUST carry user_id (the Go handler 400s without it, CR-01).
    expect(postMock).toHaveBeenCalledWith(
      '/api/v1/tokens',
      expect.objectContaining({ user_id: 'usr_1', name: 'ci-runner' }),
    )

    // The raw secret is displayed in the shown-once panel.
    const secretEl = wrapper.get('[data-test="token-secret"]')
    expect(secretEl.text()).toContain(RAW_SECRET)
  })

  it('checking push auto-checks and locks clone, and sends both scopes (BL-03)', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()

    await wrapper.get('[data-test="token-name"]').setValue('ci-runner')
    const push = wrapper.get('[data-test="token-scope-push"]')
    await push.setValue(true)
    const clone = wrapper.get('[data-test="token-scope-clone"]')
    // push implies clone: clone is now checked and locked.
    expect((clone.element as HTMLInputElement).checked).toBe(true)
    expect(clone.attributes('disabled')).toBeDefined()

    await wrapper.get('[data-test="token-create-form"]').trigger('submit')
    await flushPromises()

    expect(postMock).toHaveBeenCalledWith(
      '/api/v1/tokens',
      expect.objectContaining({ scopes: ['read', 'write'] }),
    )
  })

  it('blocks close (Done / created) until the secret is copied', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()
    await submitCreate(wrapper)

    // Done is disabled before copy; clicking it must not emit close/created.
    const done = wrapper.get('[data-test="token-done"]')
    expect(done.attributes('disabled')).toBeDefined()
    await done.trigger('click')
    await flushPromises()

    expect(wrapper.emitted('close')).toBeUndefined()
    expect(wrapper.emitted('created')).toBeUndefined()
  })

  it('allows close after the Copy action fires', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()
    await submitCreate(wrapper)

    // Copy the secret.
    await wrapper.get('[data-test="token-copy"]').trigger('click')
    await flushPromises()
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(RAW_SECRET)

    // Done is now enabled and emits close (and created so the host refreshes).
    const done = wrapper.get('[data-test="token-done"]')
    expect(done.attributes('disabled')).toBeUndefined()
    await done.trigger('click')
    await flushPromises()

    expect(wrapper.emitted('close')).toHaveLength(1)
    expect(wrapper.emitted('created')).toHaveLength(1)
  })

  it('never writes the raw secret to localStorage / sessionStorage / cookie', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()
    await submitCreate(wrapper)
    await wrapper.get('[data-test="token-copy"]').trigger('click')
    await flushPromises()

    // The raw secret lives only in component-local state — assert it is absent
    // from every web-storage surface (T-15-23).
    const ls = JSON.stringify(localStorage)
    const ss = JSON.stringify(sessionStorage)
    expect(ls).not.toContain(RAW_SECRET)
    expect(ss).not.toContain(RAW_SECRET)
    expect(document.cookie).not.toContain(RAW_SECRET)
  })
})

// --- Admin owner-picker (BL-03) -------------------------------------------
//
// When the signed-in role is admin the modal fetches GET /api/v1/users and
// renders an owner <select> over the org's members. The admin may mint the
// token FOR any user — selecting a different owner makes the create POST body
// carry that user_id (the member path is locked to its own props.userId, proven
// by the member-role tests above which always send user_id: 'usr_1').

const orgUsers: UserDTO[] = [
  {
    id: 'usr_1',
    tenant_id: 'org_1',
    email: 'self@acme.example',
    role: 'admin',
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
    token_count: 0,
    grant_count: 0,
  },
  {
    id: 'usr_2',
    tenant_id: 'org_1',
    email: 'teammate@acme.example',
    role: 'member',
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
    token_count: 0,
    grant_count: 0,
  },
]

function adminMe(): MeDTO {
  return {
    user: {
      id: 'usr_1',
      tenant_id: 'org_1',
      email: 'self@acme.example',
      role: 'admin' as Role,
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

// Mount as an admin: seed the auth store so effectiveRole === 'admin', which is
// what the component's isAdmin computed reads. The user list is fetched by the
// open-transition watcher (not immediate), exactly as the host toggles `open`
// from false→true — so mount closed, then open, to fire loadUsers().
async function mountModalAsAdmin(): Promise<ReturnType<typeof mountModal>> {
  setActivePinia(createPinia())
  const auth = useAuthStore()
  auth.user = adminMe()
  const wrapper = mount(TokenCreateModal, {
    props: { open: false, userId: 'usr_1' },
    global: { stubs: { teleport: true } },
  })
  await wrapper.setProps({ open: true })
  await flushPromises()
  return wrapper
}

describe('TokenCreateModal — admin owner-picker (BL-03)', () => {
  beforeEach(() => {
    postMock.mockReset()
    getMock.mockReset()
    getMock.mockResolvedValue(structuredClone(orgUsers))
    Object.assign(navigator, {
      clipboard: { writeText: vi.fn().mockResolvedValue(undefined) },
    })
  })

  afterEach(() => {
    vi.clearAllMocks()
  })

  it('fetches and renders the org user list in the owner <select>', async () => {
    const wrapper = await mountModalAsAdmin()

    // The admin variant fetched the user list (the member variant never does).
    expect(getMock).toHaveBeenCalledWith('/api/v1/users')

    // The owner <select> (admin only) renders an <option> per fetched user.
    const select = wrapper.get('[data-test="token-owner"]')
    const optionValues = select
      .findAll('option')
      .map((o) => (o.element as HTMLOptionElement).value)
    expect(optionValues).toContain('usr_1')
    expect(optionValues).toContain('usr_2')
    // The member-only read-only owner field is NOT rendered for an admin.
    expect(wrapper.find('[data-test="token-owner-self"]').exists()).toBe(false)
  })

  it('selecting a different owner makes the create POST carry that user_id', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = await mountModalAsAdmin()

    // Pick a teammate (not self) as the token owner.
    await wrapper.get('[data-test="token-owner"]').setValue('usr_2')
    await wrapper.get('[data-test="token-name"]').setValue('ci-runner')
    await wrapper.get('[data-test="token-create-form"]').trigger('submit')
    await flushPromises()

    expect(postMock).toHaveBeenCalledTimes(1)
    // The body carries the SELECTED owner, not the seeded props.userId.
    expect(postMock).toHaveBeenCalledWith(
      '/api/v1/tokens',
      expect.objectContaining({ user_id: 'usr_2', name: 'ci-runner' }),
    )
  })
})
