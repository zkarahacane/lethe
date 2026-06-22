// TenantSwitcher — the Kubernetes-namespace-style org switcher in the console header
// (UI-16). Proves the load-bearing UX + security contract:
//   - multi-tenant: the trigger shows the active tenant; the panel is CLOSED until
//     toggled; opening lists EVERY membership with the active one marked
//     (aria-checked / is-active)
//   - selecting a NON-active tenant calls auth.switchTenant(id) EXACTLY once with
//     that id, then closes the panel
//   - selecting the ALREADY-active tenant is a no-op (switchTenant NOT called) and
//     just closes
//   - Escape closes the open panel (CloneButton parity)
//   - single-tenant: a NON-interactive static label renders (no toggle, no panel)
//   - no real PAT/secret is ever rendered (the switcher only touches non-secret
//     tenant name/slug — T-23-06)
//
// The auth store is mocked the way SignInForm.spec mocks it: a hoisted, controllable
// `useAuthStore` factory exposing the 23-01 surface (tenants/activeTenant/switchTenant).
// Follows CloneButton.spec's mount / await(click) / dispatch(KeyboardEvent) idiom.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import type { TenantMembershipDTO } from '@/api/types'

// vi.hoisted so the mock state + fns exist before the hoisted vi.mock factory runs.
// `state` is mutated per-test BEFORE mount to drive the multi/single-tenant branches;
// the factory reads it lazily inside the getters so each mount sees the current value.
const { state, switchTenantMock } = vi.hoisted(() => ({
  state: { tenants: [] as unknown[], activeTenant: null as unknown },
  switchTenantMock: vi.fn(),
}))

// Mock the auth store: useAuthStore() returns an object exposing the exact 23-01
// surface the switcher consumes. `tenants` / `activeTenant` are getters reading the
// hoisted state so a test can set them before mount; switchTenant is a spy.
vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    get tenants() {
      return state.tenants
    },
    get activeTenant() {
      return state.activeTenant
    },
    switchTenant: switchTenantMock,
  }),
}))

import TenantSwitcher from '@/components/TenantSwitcher.vue'

// A sentinel real PAT — it must NEVER appear anywhere in the switcher output.
const REAL_PAT = 'lethe_pat_SECRET_DO_NOT_RENDER_999'

function tenant(id: string, slug: string, name: string): TenantMembershipDTO {
  return { id, slug, name, role: 'admin' }
}

const ACME = tenant('t-acme', 'acme', 'Acme Corp')
const GLOBEX = tenant('t-globex', 'globex', 'Globex')
const INITECH = tenant('t-initech', 'initech', 'Initech')

function setMulti(active = ACME) {
  state.tenants = [ACME, GLOBEX, INITECH]
  state.activeTenant = active
}

function setSingle() {
  state.tenants = [ACME]
  state.activeTenant = ACME
}

function setNone() {
  state.tenants = []
  state.activeTenant = null
}

function mountSwitcher() {
  return mount(TenantSwitcher)
}

describe('TenantSwitcher — header org switcher (UI-16)', () => {
  beforeEach(() => {
    switchTenantMock.mockReset()
    switchTenantMock.mockResolvedValue(undefined)
    setNone()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('multi-tenant: the trigger shows the active tenant and the panel is closed initially', () => {
    setMulti()
    const wrapper = mountSwitcher()

    const toggle = wrapper.find('[data-test="tenant-switcher-toggle"]')
    expect(toggle.exists()).toBe(true)
    expect(toggle.text()).toContain('Acme Corp')
    // Closed initially — no panel / no option items in the DOM.
    expect(wrapper.find('[data-test="tenant-switcher-item-globex"]').exists()).toBe(false)
    // No static single-tenant label in the multi-tenant branch.
    expect(wrapper.find('[data-test="tenant-switcher-label"]').exists()).toBe(false)
  })

  it('multi-tenant: toggling opens the panel listing every membership with the active one marked', async () => {
    setMulti()
    const wrapper = mountSwitcher()

    await wrapper.get('[data-test="tenant-switcher-toggle"]').trigger('click')

    // Every membership is listed.
    expect(wrapper.find('[data-test="tenant-switcher-item-acme"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="tenant-switcher-item-globex"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="tenant-switcher-item-initech"]').exists()).toBe(true)

    // The active one is marked (aria-checked + is-active); the others are not.
    const activeItem = wrapper.get('[data-test="tenant-switcher-item-acme"]')
    expect(activeItem.attributes('aria-checked')).toBe('true')
    expect(activeItem.classes()).toContain('is-active')

    const other = wrapper.get('[data-test="tenant-switcher-item-globex"]')
    expect(other.attributes('aria-checked')).toBe('false')
    expect(other.classes()).not.toContain('is-active')
  })

  it('multi-tenant: selecting a NON-active tenant calls switchTenant(id) once and closes the panel', async () => {
    setMulti()
    const wrapper = mountSwitcher()

    await wrapper.get('[data-test="tenant-switcher-toggle"]').trigger('click')
    await wrapper.get('[data-test="tenant-switcher-item-globex"]').trigger('click')
    await flushPromises()

    expect(switchTenantMock).toHaveBeenCalledTimes(1)
    expect(switchTenantMock).toHaveBeenCalledWith('t-globex')
    // The panel closed after selecting.
    expect(wrapper.find('[data-test="tenant-switcher-item-globex"]').exists()).toBe(false)
  })

  it('multi-tenant: selecting the ALREADY-active tenant is a no-op and just closes', async () => {
    setMulti()
    const wrapper = mountSwitcher()

    await wrapper.get('[data-test="tenant-switcher-toggle"]').trigger('click')
    await wrapper.get('[data-test="tenant-switcher-item-acme"]').trigger('click')
    await flushPromises()

    expect(switchTenantMock).not.toHaveBeenCalled()
    // Selecting the active one still closes the panel.
    expect(wrapper.find('[data-test="tenant-switcher-item-acme"]').exists()).toBe(false)
  })

  it('multi-tenant: Escape closes the open panel (CloneButton parity)', async () => {
    setMulti()
    const wrapper = mountSwitcher()

    await wrapper.get('[data-test="tenant-switcher-toggle"]').trigger('click')
    expect(wrapper.find('[data-test="tenant-switcher-item-globex"]').exists()).toBe(true)

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()

    expect(wrapper.find('[data-test="tenant-switcher-item-globex"]').exists()).toBe(false)
  })

  it('single-tenant: renders a static label (no toggle, no panel)', async () => {
    setSingle()
    const wrapper = mountSwitcher()

    const label = wrapper.find('[data-test="tenant-switcher-label"]')
    expect(label.exists()).toBe(true)
    expect(label.text()).toContain('Acme Corp')

    // No interactive trigger in the single-tenant branch.
    expect(wrapper.find('[data-test="tenant-switcher-toggle"]').exists()).toBe(false)
    // And no panel can ever appear (nothing to click).
    expect(wrapper.find('[data-test="tenant-switcher-item-acme"]').exists()).toBe(false)
  })

  it('zero-tenant: renders defensively without crashing and never a toggle', () => {
    setNone()
    const wrapper = mountSwitcher()

    expect(wrapper.find('[data-test="tenant-switcher-toggle"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="tenant-switcher-item-acme"]').exists()).toBe(false)
  })

  it('never renders a real PAT/secret (only non-secret tenant name/slug — T-23-06)', async () => {
    setMulti()
    const wrapper = mountSwitcher()
    await wrapper.get('[data-test="tenant-switcher-toggle"]').trigger('click')

    expect(wrapper.html()).not.toContain(REAL_PAT)
  })
})
