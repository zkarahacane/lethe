// Proves useRole().isAdmin derives correctly from the authenticated role (UI-14, D-16).

import { beforeEach, describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import { useRole } from '@/composables/useRole'
import type { MeDTO, Role } from '@/api/types'

function meWithRole(role: Role): MeDTO {
  return {
    user: {
      id: 'usr_1',
      tenant_id: 'org_8fq2k1',
      email: 'op@acme.example',
      role,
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

describe('useRole', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('isAdmin is true for an admin user', () => {
    useAuthStore().user = meWithRole('admin')
    const { isAdmin } = useRole()
    expect(isAdmin.value).toBe(true)
  })

  it('isAdmin is false for a member user', () => {
    useAuthStore().user = meWithRole('member')
    const { isAdmin } = useRole()
    expect(isAdmin.value).toBe(false)
  })

  it('isAdmin is false when unauthenticated (no user)', () => {
    const { isAdmin } = useRole()
    expect(isAdmin.value).toBe(false)
  })

  // WR-02: the demo "viewing-as" toggle drives the role-adaptive UI via the
  // store's effectiveRole override and MUST NOT mutate the cached /me identity.
  it('demo role override flips isAdmin without mutating the real identity', () => {
    const auth = useAuthStore()
    auth.user = meWithRole('member')
    const { isAdmin } = useRole()

    expect(isAdmin.value).toBe(false)

    // Preview "admin" via the demo toggle.
    auth.setDemoRole('admin')
    expect(isAdmin.value).toBe(true)
    expect(auth.effectiveRole).toBe('admin')
    // The real, server-provided identity is unchanged.
    expect(auth.user?.user.role).toBe('member')
    expect(auth.role).toBe('member')

    // Clearing the override reverts to the real role.
    auth.setDemoRole(null)
    expect(isAdmin.value).toBe(false)
    expect(auth.user?.user.role).toBe('member')
  })

  it('signOut clears the demo role override', () => {
    const auth = useAuthStore()
    auth.user = meWithRole('member')
    auth.setDemoRole('admin')
    expect(auth.effectiveRole).toBe('admin')

    auth.signOut()
    expect(auth.demoRole).toBeNull()
  })
})
