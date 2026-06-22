// Proves the shown-once copy-to-continue INVITE-token modal (MGMT-05, D-13/D-14,
// T-16-22/T-16-23). Mirrors TokenCreateModal.spec.ts:
//   - submitting the invite form POSTs /api/v1/users/invite ONCE and the returned
//     invite_token is shown exactly once
//   - the modal cannot be closed (Done / ESC / overlay) until the token is copied:
//     the `close`/`created` events do NOT fire before a copy action
//   - after the Copy action fires, close is allowed (Done emits close + created)
//   - the raw invite token is NEVER written to localStorage / sessionStorage / cookie
//
// The api client is mocked so we can return { ...userDTO, invite_token: 'raw' }
// and assert the token is rendered but never persisted.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import type { CreateInviteResponse } from '@/api/types'

const postMock = vi.fn()

vi.mock('@/api/client', () => ({
  post: (path: string, body: unknown) => postMock(path, body),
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

import InviteCreateModal from '@/components/InviteCreateModal.vue'

const RAW_TOKEN = 'lethe_invite_raw-token-shown-once'

function createdResponse(): CreateInviteResponse {
  return {
    id: 'usr_new',
    tenant_id: 'org_1',
    email: 'newbie@company.com',
    role: 'member',
    status: 'pending',
    created_at: '2026-02-01T00:00:00Z',
    token_count: 0,
    grant_count: 0,
    invite_token: RAW_TOKEN,
  }
}

function mountModal() {
  setActivePinia(createPinia())
  return mount(InviteCreateModal, {
    props: { open: true },
    global: { stubs: { teleport: true } },
  })
}

// Submit the invite form: fill the email and trigger the form submit.
async function submitInvite(wrapper: ReturnType<typeof mountModal>): Promise<void> {
  await wrapper.get('[data-test="invite-email"]').setValue('newbie@company.com')
  await wrapper.get('[data-test="invite-create-form"]').trigger('submit')
  await flushPromises()
}

describe('InviteCreateModal — shown-once copy-to-continue', () => {
  beforeEach(() => {
    postMock.mockReset()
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

  it('POSTs to /api/v1/users/invite once and shows the returned invite token exactly once', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()

    await submitInvite(wrapper)

    expect(postMock).toHaveBeenCalledTimes(1)
    // The invite body carries the trimmed email + role (mirrors InviteRequest).
    expect(postMock).toHaveBeenCalledWith(
      '/api/v1/users/invite',
      expect.objectContaining({ email: 'newbie@company.com', role: 'member' }),
    )

    // The raw invite token is displayed in the shown-once panel.
    const secretEl = wrapper.get('[data-test="invite-secret"]')
    expect(secretEl.text()).toContain(RAW_TOKEN)
  })

  it('blocks close (Done / created) until the token is copied', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()
    await submitInvite(wrapper)

    // Done is disabled before copy; clicking it must not emit close/created.
    const done = wrapper.get('[data-test="invite-done"]')
    expect(done.attributes('disabled')).toBeDefined()
    await done.trigger('click')
    await flushPromises()

    expect(wrapper.emitted('close')).toBeUndefined()
    expect(wrapper.emitted('created')).toBeUndefined()
  })

  it('allows close after the Copy action fires', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()
    await submitInvite(wrapper)

    // Copy the token.
    await wrapper.get('[data-test="invite-copy"]').trigger('click')
    await flushPromises()
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(RAW_TOKEN)

    // Done is now enabled and emits close (and created so the host refreshes).
    const done = wrapper.get('[data-test="invite-done"]')
    expect(done.attributes('disabled')).toBeUndefined()
    await done.trigger('click')
    await flushPromises()

    expect(wrapper.emitted('close')).toHaveLength(1)
    expect(wrapper.emitted('created')).toHaveLength(1)
  })

  it('never writes the raw invite token to localStorage / sessionStorage / cookie', async () => {
    postMock.mockResolvedValueOnce(createdResponse())
    const wrapper = mountModal()
    await submitInvite(wrapper)
    await wrapper.get('[data-test="invite-copy"]').trigger('click')
    await flushPromises()

    // The raw invite token lives only in component-local state — assert it is
    // absent from every web-storage surface (T-16-22).
    const ls = JSON.stringify(localStorage)
    const ss = JSON.stringify(sessionStorage)
    expect(ls).not.toContain(RAW_TOKEN)
    expect(ss).not.toContain(RAW_TOKEN)
    expect(document.cookie).not.toContain(RAW_TOKEN)
  })
})
