// PushReviewTab — the held-push review surface (PUSH-01/02/03, D-05/D-10).
//
// The most security-sensitive UI of Phase 29: the ONLY place real values
// render in clear. Proves (WR-09):
//   (1) a member gets the 403 ErrorState, fires NO fetch, and never paints the
//       diff or the approve/reject controls (RoleGate hide + the load() early
//       return — the server requireAdmin stays authoritative)
//   (2) the maturity badge renders both states (LOW warning / HIGH positive)
//       with the locked copy, plus the matching empty states
//   (3) an admin sees BOTH diff columns (fake AND real in clear — the
//       deliberate inversion of the masked clone preview)
//   (4) approve is an inline two-step confirm: arm → confirm calls the API,
//       removes the row and shows the positive success copy
//   (5) approve 409 renders the FIXED sanitized stale copy (never echoing the
//       response body); the row is retained
//   (6) approve 502 renders the held-safe ErrorState + reassurance note; the
//       row is retained (the push is NOT lost)
//   (7) reject goes through the DestructiveConfirm modal; confirm calls the
//       API, removes the row and shows the muted success copy
//   (8) the honest banners render: cap_hit, pairing_degraded, and the WR-02
//       multi-commit note
//
// The api client is mocked so call shapes are asserted precisely (the
// MappingTab.spec.ts idiom).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { MeDTO, PendingPushDTO, PushDiffPayload, Role } from '@/api/types'

const getPushMaturityMock = vi.fn()
const listPendingPushesMock = vi.fn()
const approvePushMock = vi.fn()
const rejectPushMock = vi.fn()

vi.mock('@/api/client', () => ({
  getPushMaturity: (repoId: string) => getPushMaturityMock(repoId),
  listPendingPushes: (repoId: string) => listPendingPushesMock(repoId),
  approvePush: (repoId: string, pushId: string) => approvePushMock(repoId, pushId),
  rejectPush: (repoId: string, pushId: string) => rejectPushMock(repoId, pushId),
  NetworkError: class NetworkError extends Error {
    constructor() {
      super("Couldn't reach the gateway. Check your connection and retry.")
      this.name = 'NetworkError'
    }
  },
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
      this.name = 'ApiResponseError'
    }
  },
}))

import PushReviewTab from '@/views/PushReviewTab.vue'

// Synthetic fixture pair — the deliberate admin-gated reveal shows BOTH.
const FAKE_VALUE = 'atlas.north.horizon.internal'
const REAL_VALUE = 'app.prod.acme.internal'

function pendingFixture(diffOverrides: Partial<PushDiffPayload> = {}): PendingPushDTO {
  return {
    push_id: 'push-1',
    held_at: '2026-06-11T08:30:00Z',
    client_identity: 'dev@acme',
    ref_summary: 'refs/heads/main (1111111 → 2222222)',
    change_count: 1,
    diff: {
      files: [
        {
          file: 'cmd/app/main.go',
          lines: [{ kind: 'added', fake: FAKE_VALUE, real: REAL_VALUE }],
        },
      ],
      cap_hit: false,
      total_files: 1,
      total_lines: 1,
      pairing_degraded: false,
      commit_count: 1,
      ...diffOverrides,
    },
  }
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

async function mountTab(
  role: Role,
  level: 'LOW' | 'HIGH' = 'LOW',
  pending: PendingPushDTO[] = [],
): Promise<VueWrapper> {
  setActivePinia(createPinia())
  useAuthStore().user = meWithRole(role)
  getPushMaturityMock.mockResolvedValue({ level })
  listPendingPushesMock.mockResolvedValue(pending)
  const wrapper = mount(PushReviewTab, {
    props: { repoId: 'repo_1' },
    global: { stubs: { teleport: true, RouterLink: true } },
  })
  await flushPromises()
  return wrapper
}

// Expand the first pending row (collapsed by default) so the diff + actions render.
async function expandFirstRow(wrapper: VueWrapper): Promise<void> {
  await wrapper.get('[data-test="push-pending-toggle"]').trigger('click')
  await flushPromises()
}

describe('PushReviewTab — member gate + maturity badge + review loop', () => {
  beforeEach(() => {
    getPushMaturityMock.mockReset()
    listPendingPushesMock.mockReset()
    approvePushMock.mockReset()
    rejectPushMock.mockReset()
  })
  afterEach(() => vi.clearAllMocks())

  it('member: renders the 403 ErrorState, fires NO fetch, paints no diff and no actions', async () => {
    const wrapper = await mountTab('member', 'LOW', [pendingFixture()])

    // The same 403 the API would answer — presentation of the server gate.
    expect(wrapper.text()).toContain('Forbidden')
    expect(wrapper.text()).toContain('You do not have permission to view this page.')

    // No doomed member fetch is ever fired (the load() early return).
    expect(getPushMaturityMock).not.toHaveBeenCalled()
    expect(listPendingPushesMock).not.toHaveBeenCalled()

    // Neither real value nor any control reaches a member's DOM.
    expect(wrapper.text()).not.toContain(REAL_VALUE)
    expect(wrapper.text()).not.toContain(FAKE_VALUE)
    expect(wrapper.find('[data-test="push-diff"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="push-approve"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="push-reject"]').exists()).toBe(false)
  })

  it('LOW maturity: warning badge with the locked copy + the LOW empty state', async () => {
    const wrapper = await mountTab('admin', 'LOW', [])
    const badge = wrapper.get('[data-test="push-maturity"]')
    expect(badge.text()).toContain('Maturity: LOW — pushes held for review')
    expect(wrapper.find('[data-test="push-empty-low"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="push-empty-high"]').exists()).toBe(false)
  })

  it('HIGH maturity: positive badge with the locked copy + the HIGH empty state', async () => {
    const wrapper = await mountTab('admin', 'HIGH', [])
    const badge = wrapper.get('[data-test="push-maturity"]')
    expect(badge.text()).toContain('Maturity: HIGH — pushes flow transparently')
    expect(wrapper.find('[data-test="push-empty-high"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="push-empty-low"]').exists()).toBe(false)
  })

  it('admin: the expanded diff reveals BOTH columns (fake AND real in clear)', async () => {
    const wrapper = await mountTab('admin', 'LOW', [pendingFixture()])
    await expandFirstRow(wrapper)

    expect(wrapper.get('[data-test="push-diff-fake"]').text()).toContain(FAKE_VALUE)
    expect(wrapper.get('[data-test="push-diff-real"]').text()).toContain(REAL_VALUE)
  })

  it('approve: inline two-step confirm calls the API, removes the row, positive success copy', async () => {
    const wrapper = await mountTab('admin', 'LOW', [pendingFixture()])
    await expandFirstRow(wrapper)

    // Step 1 — arm. No API call yet; the confirm CTA appears.
    await wrapper.get('[data-test="push-approve"]').trigger('click')
    await flushPromises()
    expect(approvePushMock).not.toHaveBeenCalled()

    // Step 2 — confirm.
    approvePushMock.mockResolvedValueOnce({ push_id: 'push-1', result: 'approved', forwarded: true })
    await wrapper.get('[data-test="push-approve-confirm"]').trigger('click')
    await flushPromises()

    expect(approvePushMock).toHaveBeenCalledTimes(1)
    expect(approvePushMock).toHaveBeenCalledWith('repo_1', 'push-1')

    // Row removed; positive success line.
    expect(wrapper.find('[data-test="push-pending-row"]').exists()).toBe(false)
    const success = wrapper.get('[data-test="push-success"]')
    expect(success.text()).toContain('Push forwarded · upstream updated')
    expect(success.classes()).not.toContain('success--muted')
  })

  it('approve 409: FIXED sanitized stale copy (no response echo), row retained', async () => {
    const wrapper = await mountTab('admin', 'LOW', [pendingFixture()])
    await expandFirstRow(wrapper)

    const { ApiResponseError } = await import('@/api/client')
    approvePushMock.mockRejectedValueOnce(
      new ApiResponseError(409, 'server says: secret-internal-value-must-not-echo'),
    )
    await wrapper.get('[data-test="push-approve"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-test="push-approve-confirm"]').trigger('click')
    await flushPromises()

    const err = wrapper.get('[data-test="push-approve-error"]')
    expect(err.text()).toContain(
      'This push can no longer be forwarded as reviewed (the staged content changed). Reject it and ask the developer to push again.',
    )
    // SANITIZED: the response body is never echoed.
    expect(wrapper.text()).not.toContain('secret-internal-value-must-not-echo')

    // The row is retained — the admin rejects it explicitly.
    expect(wrapper.find('[data-test="push-pending-row"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="push-success"]').exists()).toBe(false)
  })

  it('approve 502: held-safe ErrorState + reassurance note, row retained', async () => {
    const wrapper = await mountTab('admin', 'LOW', [pendingFixture()])
    await expandFirstRow(wrapper)

    const { ApiResponseError } = await import('@/api/client')
    approvePushMock.mockRejectedValueOnce(new ApiResponseError(502, 'upstream down'))
    await wrapper.get('[data-test="push-approve"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-test="push-approve-confirm"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-test="push-upstream"]').exists()).toBe(true)
    expect(wrapper.get('[data-test="push-upstream-held"]').text()).toContain(
      'Upstream unavailable. The push stays held; try forwarding again shortly.',
    )
    // Held-safe: the row survives a 502.
    expect(wrapper.find('[data-test="push-pending-row"]').exists()).toBe(true)
  })

  it('reject: DestructiveConfirm modal flow calls the API, removes the row, muted success copy', async () => {
    const wrapper = await mountTab('admin', 'LOW', [pendingFixture()])
    await expandFirstRow(wrapper)

    // Open the destructive confirm (no API call yet).
    await wrapper.get('[data-test="push-reject"]').trigger('click')
    await flushPromises()
    expect(rejectPushMock).not.toHaveBeenCalled()

    // Confirm inside the modal (no type-to-confirm for a single-push reject).
    rejectPushMock.mockResolvedValueOnce({ push_id: 'push-1', result: 'rejected', forwarded: false })
    const confirmBtn = wrapper.find('[data-test="confirm"]')
    expect(confirmBtn.exists()).toBe(true)
    await confirmBtn.trigger('click')
    await flushPromises()

    expect(rejectPushMock).toHaveBeenCalledTimes(1)
    expect(rejectPushMock).toHaveBeenCalledWith('repo_1', 'push-1')

    // Row removed; MUTED success line (UI-SPEC: reject is not a celebration).
    expect(wrapper.find('[data-test="push-pending-row"]').exists()).toBe(false)
    const success = wrapper.get('[data-test="push-success"]')
    expect(success.text()).toContain('Push rejected · upstream left untouched')
    expect(success.classes()).toContain('success--muted')
  })

  it('honest banners: cap_hit, pairing_degraded and the multi-commit note', async () => {
    const wrapper = await mountTab('admin', 'LOW', [
      pendingFixture({
        cap_hit: true,
        total_files: 201,
        total_lines: 9000,
        pairing_degraded: true,
        commit_count: 4,
      }),
    ])
    await expandFirstRow(wrapper)

    const cap = wrapper.get('[data-test="push-cap"]')
    expect(cap.text()).toContain('201')
    expect(cap.text()).toContain('9000')
    expect(cap.text()).toContain('approval forwards the complete push')

    expect(wrapper.get('[data-test="push-pairing-degraded"]').text()).toContain(
      'review with extra care',
    )

    const multi = wrapper.get('[data-test="push-multi-commit"]')
    expect(multi.text()).toContain('4 commits')
    expect(multi.text()).toContain('intermediate commit states are not shown')
  })

  it('a clean single-commit aligned push renders NO banners', async () => {
    const wrapper = await mountTab('admin', 'LOW', [pendingFixture()])
    await expandFirstRow(wrapper)

    expect(wrapper.find('[data-test="push-cap"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="push-pairing-degraded"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="push-multi-commit"]').exists()).toBe(false)
  })

  it('a pre-commit_count row (commit_count 0) renders no multi-commit note', async () => {
    const wrapper = await mountTab('admin', 'LOW', [pendingFixture({ commit_count: 0 })])
    await expandFirstRow(wrapper)
    expect(wrapper.find('[data-test="push-multi-commit"]').exists()).toBe(false)
  })
})
