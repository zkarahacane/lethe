// SettingsView — the Authentication card renders ZERO SSO surface (19-06; owner
// decision 2026-06-12).
//
// The console human path is an email+password session. The Authentication card
// shows only the Method row: 'Email + password session' when the server reports
// password_login_enabled=true (the default local-password build), 'External
// identity provider' when false. No placeholder, no live button, no SSO string —
// in EITHER state. password_login_enabled stays the seam and still drives the row.
//
// The api client get() is mocked so /settings and /mapping/defaults resolve; the
// auth store is real (pinia) and seeded with an admin identity for the org row.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { MappingConfigDTO, MeDTO, SettingsDTO } from '@/api/types'

const getMock = vi.fn()
const putMock = vi.fn()

// Error classes live INSIDE the hoisted factory (vi.mock is hoisted above module
// scope); the view + auth store both import from this module.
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
      this.name = 'ApiResponseError'
      this.status = status
    }
  }
  return {
    get: (path: string) => getMock(path),
    put: (path: string, body: unknown) => putMock(path, body),
    AuthError,
    NetworkError,
    ApiResponseError,
  }
})

import SettingsView from '@/views/SettingsView.vue'

function me(): MeDTO {
  return {
    user: {
      id: 'usr_admin',
      tenant_id: 'org_8fq2k1',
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
    active_tenant_id: 'org_8fq2k1',
  }
}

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

const defaults: MappingConfigDTO = {
  disabled_categories: [],
  scope: 'all',
  allowlist: [],
  extra_fqdn_tlds: [],
  extra_namespace_suffixes: [],
  inherited: true,
}

async function mountSettings(passwordLoginEnabled: boolean) {
  setActivePinia(createPinia())
  const auth = useAuthStore()
  auth.user = me()
  getMock.mockImplementation((path: string) => {
    if (path === '/api/v1/settings') return Promise.resolve(settings(passwordLoginEnabled))
    if (path === '/api/v1/mapping/defaults') return Promise.resolve(structuredClone(defaults))
    return Promise.reject(new Error('unexpected GET ' + path))
  })
  const wrapper = mount(SettingsView, { global: { stubs: { teleport: true } } })
  await flushPromises()
  return wrapper
}

describe('SettingsView — authentication card (no SSO surface)', () => {
  beforeEach(() => {
    getMock.mockReset()
    putMock.mockReset()
  })
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('default local-password build: Method reads "Email + password session"; zero SSO surface', async () => {
    const wrapper = await mountSettings(true)

    expect(wrapper.text()).toContain('Email + password session')
    expect(wrapper.html()).not.toContain('SSO')
    expect(wrapper.find('[data-test="sso-placeholder"]').exists()).toBe(false)
  })

  it('non-password provider build: Method reads "External identity provider"; zero SSO surface', async () => {
    const wrapper = await mountSettings(false)

    expect(wrapper.text()).toContain('External identity provider')
    expect(wrapper.html()).not.toContain('SSO')
    expect(wrapper.find('[data-test="sso-live"]').exists()).toBe(false)
  })
})
