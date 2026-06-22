// UserDetailView (UI-04 + BL-05) — the admin-only edit-user controls.
//
// These tests cover the BL-05 contract:
//   - an admin sees a role control (admin↔member) that calls updateUserRole;
//   - the last admin cannot be demoted from the UI (member option disabled +
//     hint) and cannot be removed (remove disabled + hint) — the server 409 is
//     still authoritative, surfaced inline when it fires;
//   - "Remove from organization" opens DestructiveConfirm, and on confirm calls
//     removeUser then navigates back to /users;
//   - a member viewing their own page sees the role READ-ONLY (RoleGate hides the
//     controls) and no danger zone.
//
// The api client is mocked so call paths/args are asserted precisely; vue-router
// is mocked for the route id + a spyable router.push.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { GrantDTO, MeDTO, Role, TokenDTO, UserDTO } from '@/api/types'

const getMock = vi.fn()
const updateUserRoleMock = vi.fn()
const removeUserMock = vi.fn()
const pushMock = vi.fn()

vi.mock('@/api/client', () => {
  class AuthError extends Error {}
  class NetworkError extends Error {
    constructor() {
      super("Couldn't reach the gateway. Check your connection and retry.")
      this.name = 'NetworkError'
    }
  }
  class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
      this.name = 'ApiResponseError'
    }
  }
  return {
    get: (path: string) => getMock(path),
    updateUserRole: (id: string, role: Role) => updateUserRoleMock(id, role),
    removeUser: (id: string) => removeUserMock(id),
    AuthError,
    NetworkError,
    ApiResponseError,
  }
})

vi.mock('vue-router', () => ({
  useRoute: () => ({ params: { id: 'usr_target' } }),
  useRouter: () => ({ push: pushMock }),
  RouterLink: { name: 'RouterLink', template: '<a><slot /></a>' },
}))

import { ApiResponseError } from '@/api/client'
import UserDetailView from '@/views/UserDetailView.vue'

const targetTokens: TokenDTO[] = [
  {
    id: 'tok_1',
    user_id: 'usr_target',
    name: 'laptop',
    scopes: ['read'],
    expires_at: null,
    created_at: '2026-01-01T00:00:00Z',
    last_used_at: null,
  },
]

const targetGrants: GrantDTO[] = [
  {
    id: 'grant_1',
    user_id: 'usr_target',
    repo_id: 'repo_1',
    repo_path: '',
    permission: 'read',
    created_at: '2026-01-01T00:00:00Z',
  },
]

function targetUser(role: Role): UserDTO {
  return {
    id: 'usr_target',
    tenant_id: 'org_1',
    email: 'target@acme.example',
    role,
    status: 'active',
    created_at: '2026-01-01T00:00:00Z',
    token_count: 0,
    grant_count: 0,
  }
}

function me(role: Role, id = 'usr_admin'): MeDTO {
  return {
    user: {
      id,
      tenant_id: 'org_1',
      email: id + '@acme.example',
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

// Wire the three load fetches. `admins` controls how many admins the org list
// reports (drives the last-admin UI guard); `targetRole` is the viewed member.
function wireGet(targetRole: Role, admins: UserDTO[]): void {
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/users/usr_target') return Promise.resolve(targetUser(targetRole))
    if (path.startsWith('/api/v1/tokens')) return Promise.resolve(structuredClone(targetTokens))
    if (path.startsWith('/api/v1/grants')) return Promise.resolve(structuredClone(targetGrants))
    if (path === '/api/v1/users') return Promise.resolve(structuredClone(admins))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
}

async function mountView(viewerRole: Role, viewerId = 'usr_admin') {
  setActivePinia(createPinia())
  const auth = useAuthStore()
  auth.user = me(viewerRole, viewerId)
  const wrapper = mount(UserDetailView, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

// A two-admin org so the viewed admin is NOT the last admin.
const twoAdmins: UserDTO[] = [targetUser('admin'), { ...targetUser('admin'), id: 'usr_admin', email: 'usr_admin@acme.example' }]
// A one-admin org so the viewed admin IS the last admin.
const oneAdmin: UserDTO[] = [targetUser('admin')]

describe('UserDetailView — edit user / change role (BL-05)', () => {
  beforeEach(() => {
    getMock.mockReset()
    updateUserRoleMock.mockReset()
    removeUserMock.mockReset()
    pushMock.mockReset()
  })
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('an admin sees a role control and promoting a member calls updateUserRole', async () => {
    wireGet('member', twoAdmins)
    updateUserRoleMock.mockResolvedValue(targetUser('admin'))
    const wrapper = await mountView('admin')

    const select = wrapper.find('[data-test="role-select"]')
    expect(select.exists()).toBe(true)

    await select.setValue('admin')
    await flushPromises()

    expect(updateUserRoleMock).toHaveBeenCalledWith('usr_target', 'admin')
  })

  it('disables the member option and shows a hint when the user is the last admin', async () => {
    wireGet('admin', oneAdmin)
    const wrapper = await mountView('admin')

    // The member <option> is disabled — the UI never offers an impossible demotion.
    const memberOption = wrapper.find('[data-test="role-select"] option[value="member"]')
    expect(memberOption.attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-test="last-admin-hint"]').exists()).toBe(true)

    // The remove control is also disabled with its own hint.
    const removeBtn = wrapper.find('[data-test="remove-user"]')
    expect(removeBtn.attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-test="remove-last-admin-hint"]').exists()).toBe(true)
  })

  it('surfaces the server 409 inline when a demotion is rejected', async () => {
    // Two admins client-side (so the UI lets the attempt through), but the server
    // rejects with 409 — the inline error must render verbatim.
    wireGet('admin', twoAdmins)
    updateUserRoleMock.mockRejectedValue(
      new ApiResponseError(409, 'cannot demote the last admin; promote another member to admin first'),
    )
    const wrapper = await mountView('admin')

    await wrapper.find('[data-test="role-select"]').setValue('member')
    await flushPromises()

    const err = wrapper.find('[data-test="role-error"]')
    expect(err.exists()).toBe(true)
    expect(err.text()).toContain('last admin')
  })

  it('removes the member: confirm calls removeUser and navigates back to /users', async () => {
    wireGet('member', twoAdmins)
    removeUserMock.mockResolvedValue(undefined)
    const wrapper = await mountView('admin')

    // Open the destructive confirm.
    await wrapper.find('[data-test="remove-user"]').trigger('click')
    await flushPromises()

    // Confirm (no type-to-confirm required for a member removal).
    const confirmBtn = wrapper.find('[data-test="confirm"]')
    expect(confirmBtn.exists()).toBe(true)
    await confirmBtn.trigger('click')
    await flushPromises()

    expect(removeUserMock).toHaveBeenCalledWith('usr_target')
    expect(pushMock).toHaveBeenCalledWith('/users')
  })

  it('hides the danger zone when an admin views their OWN page (isSelf, BL-05)', async () => {
    // Viewer id === target id, both admin, org has two admins (so the last-admin
    // guard is NOT what hides it). The `RoleGate v-if="!isSelf"` self-removal guard
    // must omit the entire danger zone / Remove control on one's own page.
    wireGet('admin', twoAdmins)
    const wrapper = await mountView('admin', 'usr_target')

    // The whole danger zone (and its Remove button) is absent for self.
    expect(wrapper.find('[data-test="remove-user"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('Danger zone')
  })

  it('renders the danger zone when an admin views ANOTHER member (BL-05)', async () => {
    // Contrast: viewer is a DIFFERENT admin (usr_admin) viewing usr_target. isSelf
    // is false, so the Remove control IS rendered (and enabled — not the last admin).
    wireGet('member', twoAdmins)
    const wrapper = await mountView('admin', 'usr_admin')

    const removeBtn = wrapper.find('[data-test="remove-user"]')
    expect(removeBtn.exists()).toBe(true)
    expect(removeBtn.attributes('disabled')).toBeUndefined()
    expect(wrapper.text()).toContain('Danger zone')
  })

  it('a member viewing their OWN page sees the role read-only and no danger zone', async () => {
    // Viewer id === target id, viewer role member: RoleGate hides the controls.
    wireGet('member', oneAdmin)
    const wrapper = await mountView('member', 'usr_target')

    // No editable role control for a member.
    expect(wrapper.find('[data-test="role-select"]').exists()).toBe(false)
    // The read-only badge is shown instead.
    expect(wrapper.text()).toContain('Member')
    // No danger zone / remove control on one's own page.
    expect(wrapper.find('[data-test="remove-user"]').exists()).toBe(false)
  })
})
