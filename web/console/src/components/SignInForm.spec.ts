// Proves the email+password SignInForm (BL-12, Plan 06, T-19-06-PW/ENUM; UI-17):
//   - the form has email + password (type=password) inputs and NO PAT-paste field
//     and NO Organization field (org-free sign-in — UI-17)
//   - a valid submit calls auth.login(email, password) — exactly two args — and
//     routes to '/'
//   - a rejected login (InvalidCredentialsError) shows a SINGLE generic inline error
//     (no email-vs-password distinction — no enumeration oracle)
//   - the password form is driven by GET /api/v1/settings.password_login_enabled:
//       * true  -> the password form is shown; no SSO string is ever rendered
//       * false -> the form is hidden; the neutral "Password sign-in is disabled by
//         the configured identity provider." notice renders instead — no button, no
//         SSO surface (owner decision 2026-06-12; the field stays the seam)
//
// vue-router's useRoute()/useRouter() and the api client get() are mocked; the auth
// store's login() is mocked so we can assert the call and simulate the 401 path.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import type { SettingsDTO } from '@/api/types'

// vi.hoisted so these mock fns exist before the hoisted vi.mock factories run.
const { pushMock, getMock, loginMock } = vi.hoisted(() => ({
  pushMock: vi.fn(),
  getMock: vi.fn(),
  loginMock: vi.fn(),
}))

vi.mock('vue-router', () => ({
  useRoute: () => ({ query: {} }),
  useRouter: () => ({ push: pushMock }),
}))

// Mock the api client: get() feeds /settings; preserve the error classes the
// component imports (NetworkError) and InvalidCredentialsError comes from the store.
vi.mock('@/api/client', () => ({
  get: (path: string) => getMock(path),
  NetworkError: class NetworkError extends Error {},
}))

// Mock the auth store so we control login(); the error class is declared INSIDE the
// hoisted factory (a top-level local would be inaccessible at hoist time) and then
// imported below for use in the test bodies.
vi.mock('@/stores/auth', () => {
  class InvalidCredentialsError extends Error {
    constructor() {
      super('Those credentials were not accepted.')
      this.name = 'InvalidCredentialsError'
    }
  }
  return {
    useAuthStore: () => ({ login: loginMock }),
    InvalidCredentialsError,
  }
})

import SignInForm from '@/components/SignInForm.vue'
import { InvalidCredentialsError } from '@/stores/auth'

function settings(passwordLoginEnabled: boolean): SettingsDTO {
  return {
    public_url: 'https://gateway.lethe.example',
    git_listener: ':8080',
    management_listener: ':8081',
    tls_mode: 'TLS terminated at ingress',
    token_policy: { default_expiry: '90 days', rotation_reminder: '30 days' },
    password_login_enabled: passwordLoginEnabled,
  }
}

async function mountForm(passwordLoginEnabled = true) {
  setActivePinia(createPinia())
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/settings') return Promise.resolve(settings(passwordLoginEnabled))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
  const wrapper = mount(SignInForm)
  await flushPromises()
  return wrapper
}

describe('SignInForm — email+password console login', () => {
  beforeEach(() => {
    pushMock.mockReset()
    getMock.mockReset()
    loginMock.mockReset()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('renders email + password (type=password) inputs and NO PAT/org field (UI-17)', async () => {
    const wrapper = await mountForm(true)

    const password = wrapper.get('#password-field')
    expect(password.attributes('type')).toBe('password')
    expect(wrapper.find('#email-field').exists()).toBe(true)
    // Org-free sign-in (UI-17): no Organization field, no organization input.
    expect(wrapper.find('#org-field').exists()).toBe(false)
    expect(wrapper.find('input[name="organization"]').exists()).toBe(false)
    // No PAT-paste field remains.
    expect(wrapper.find('#pat-field').exists()).toBe(false)
    expect(wrapper.html().toLowerCase()).not.toContain('personal access token')
  })

  it('a valid submit calls auth.login(email, password) and routes to "/"', async () => {
    loginMock.mockResolvedValue(undefined)
    const wrapper = await mountForm(true)

    await wrapper.get('#email-field').setValue('op@acme.example')
    await wrapper.get('#password-field').setValue('s3cret-pass')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    expect(loginMock).toHaveBeenCalledTimes(1)
    // Exactly two args — the tenant arg is gone end-to-end (UI-17).
    expect(loginMock).toHaveBeenCalledWith('op@acme.example', 's3cret-pass')
    expect(pushMock).toHaveBeenCalledWith('/')
  })

  it('a 401 (InvalidCredentialsError) shows a single generic inline error (no enumeration) and does not route', async () => {
    loginMock.mockRejectedValue(new InvalidCredentialsError())
    const wrapper = await mountForm(true)

    await wrapper.get('#email-field').setValue('op@acme.example')
    await wrapper.get('#password-field').setValue('wrong-pass')
    await wrapper.get('form').trigger('submit.prevent')
    await flushPromises()

    const alert = wrapper.get('[role="alert"]')
    expect(alert.text()).toBe('Those credentials were not accepted.')
    // Never email-vs-password specific.
    expect(alert.text().toLowerCase()).not.toContain('email')
    expect(alert.text().toLowerCase()).not.toContain('password')
    expect(pushMock).not.toHaveBeenCalled()
  })

  it('when password_login_enabled is true: the password form is shown and no SSO string is rendered', async () => {
    const wrapper = await mountForm(true)

    expect(wrapper.find('form').exists()).toBe(true)
    expect(wrapper.find('#password-field').exists()).toBe(true)
    // No SSO surface exists in either state (owner decision 2026-06-12).
    expect(wrapper.html()).not.toContain('SSO')
  })

  it('when password_login_enabled is false: the form is hidden and the neutral disabled-password notice renders (no SSO)', async () => {
    const wrapper = await mountForm(false)

    expect(wrapper.find('form').exists()).toBe(false)
    expect(wrapper.find('#password-field').exists()).toBe(false)
    // The neutral notice replaces the removed SSO button — exact locked copy, no action.
    const notice = wrapper.get('[data-test="password-login-disabled"]')
    expect(notice.text()).toBe('Password sign-in is disabled by the configured identity provider.')
    expect(wrapper.html()).not.toContain('SSO')
  })
})
