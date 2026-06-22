// SuggestionPanel — Inspect-engine mapping suggestion review (admin-only),
// reviewable at volume (SUGG-05) with PER-CANDIDATE approval toggles
// (quick-260612-hyz FIX 3).
//
// Proves the review contract:
//   (1) admin clicks "Suggest mapping" -> suggestMapping(repoId); grouped
//       candidate rows render with confidence badges; the row ToggleSwitch
//       reflects candidate-level state (candidate.checked ?? entity.checked)
//   (2) toggling ONE row OFF posts that candidate's checked=false while the
//       entity stays checked (other rows on); toggling the LAST row of an
//       entity OFF sets entity.checked=false; toggling a row ON sets
//       entity.checked=true
//   (3) the group master toggle sets entity.checked AND candidate.checked for
//       every row of the filtered group; groupAllChecked reads candidate state
//   (4) freezing is a two-step inline confirm posting the updated flags and
//       showing the "N mappings frozen" summary
//   (5) a member never sees the suggest control (whole panel admin-gated)
//   (6) a 409 from freeze surfaces a SANITIZED inline error (no raw value)
//
// The api client is mocked so suggestMapping/freezeMapping call shapes are
// asserted precisely (same idiom as MappingTab.spec.ts).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { MeDTO, Role, SuggestionProposal } from '@/api/types'

const suggestMappingMock = vi.fn()
const freezeMappingMock = vi.fn()

vi.mock('@/api/client', () => ({
  suggestMapping: (repoId: string, opts?: { include_low?: boolean }) =>
    suggestMappingMock(repoId, opts),
  freezeMapping: (repoId: string, proposal: SuggestionProposal) =>
    freezeMappingMock(repoId, proposal),
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import SuggestionPanel from '@/components/SuggestionPanel.vue'

// Fixture mirroring the server contract: a checked high-confidence entity whose
// candidates carry explicit checked:true (the Stage-7b server propagation), and
// an unchecked low-confidence entity whose candidate flag is ABSENT (the server
// leaves nil for unchecked entities — undefined inherits the entity decision).
function proposal(): SuggestionProposal {
  return {
    version: 'inspect.v1',
    repo: 'team/app',
    entities: [
      {
        id: 'ent-1',
        fake_root: 'river',
        confidence: 'high',
        why: 'High frequency across many files.',
        checked: true,
        candidates: [
          {
            value: 'payment-service-prod',
            category: 'namespace',
            frequency: 12,
            file_spread: 4,
            suggestion: { fake: 'river-cascade-x', confidence: 'high', why: 'plausible namespace' },
            checked: true,
          },
          {
            value: 'payment-cache-prod',
            category: 'namespace',
            frequency: 6,
            file_spread: 2,
            suggestion: { fake: 'river-cache-x', confidence: 'high', why: 'plausible namespace' },
            checked: true,
          },
        ],
      },
      {
        id: 'ent-2',
        fake_root: 'maple',
        confidence: 'low',
        why: 'Rare token; low confidence.',
        checked: false,
        candidates: [
          {
            value: 'worker-node-03.dc2',
            category: 'hostname',
            frequency: 2,
            file_spread: 1,
            suggestion: { fake: 'maple-leaf-07', confidence: 'low', why: 'maybe a hostname' },
            // checked deliberately ABSENT: inherits entity.checked === false.
          },
        ],
      },
    ],
  }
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

function mountPanel(role: Role) {
  setActivePinia(createPinia())
  useAuthStore().user = meWithRole(role)
  return mount(SuggestionPanel, { props: { repoId: 'repo_1' } })
}

// Runs the analyze step with the standard fixture and returns the wrapper.
async function analyzed() {
  const wrapper = mountPanel('admin')
  suggestMappingMock.mockResolvedValueOnce(proposal())
  await wrapper.get('[data-test="suggest-analyze"]').trigger('click')
  await flushPromises()
  return wrapper
}

// Two-step inline-confirm freeze (suggest-freeze arms, suggest-freeze-confirm fires).
async function freezeViaConfirm(wrapper: Awaited<ReturnType<typeof analyzed>>) {
  await wrapper.get('[data-test="suggest-freeze"]').trigger('click')
  await flushPromises()
  await wrapper.get('[data-test="suggest-freeze-confirm"]').trigger('click')
  await flushPromises()
}

describe('SuggestionPanel — mapping suggestion review (admin-only)', () => {
  beforeEach(() => {
    suggestMappingMock.mockReset()
    freezeMappingMock.mockReset()
  })
  afterEach(() => vi.clearAllMocks())

  it('analyzes the repo and renders grouped rows whose toggles reflect candidate-level state', async () => {
    const wrapper = await analyzed()

    expect(suggestMappingMock).toHaveBeenCalledTimes(1)
    // The panel calls suggestMapping(repoId) with no opts; the include_low
    // default lives in the real client wrapper (mocked away here).
    expect(suggestMappingMock).toHaveBeenCalledWith('repo_1', undefined)

    // Three candidate rows render, grouped (namespace group first, then hostname).
    const rows = wrapper.findAll('[data-test="suggest-candidate"]')
    expect(rows).toHaveLength(3)
    const values = wrapper.findAll('[data-test="suggest-candidate-value"]').map((n) => n.text())
    expect(values).toEqual(['payment-service-prod', 'payment-cache-prod', 'worker-node-03.dc2'])
    const fakes = wrapper.findAll('[data-test="suggest-candidate-fake"]').map((n) => n.text())
    expect(fakes).toEqual(['river-cascade-x', 'river-cache-x', 'maple-leaf-07'])

    // Confidence badges use the display labels (high → Confident, low → Unclear).
    const badges = wrapper.findAll('[data-test="suggest-entity-confidence"]').map((n) => n.text())
    expect(badges).toEqual(['Confident', 'Confident', 'Unclear'])

    // Row toggles reflect candidate.checked ?? entity.checked:
    // rows 0/1 carry explicit checked:true; row 2 inherits entity.checked=false.
    const toggles = wrapper.findAll('[data-test="suggest-entity-toggle"]')
    expect(toggles).toHaveLength(3)
    expect(toggles[0].attributes('role')).toBe('switch')
    expect(toggles[0].attributes('aria-checked')).toBe('true')
    expect(toggles[1].attributes('aria-checked')).toBe('true')
    expect(toggles[2].attributes('aria-checked')).toBe('false')

    // Low-signal line for the unchecked low entity.
    expect(wrapper.get('[data-test="suggest-lowsignal"]').text()).toContain('1 low-signal')
  })

  it('toggling ONE row off posts that candidate checked=false while the entity stays checked', async () => {
    const wrapper = await analyzed()

    // Uncheck row 0 (payment-service-prod) — its sibling row 1 stays on.
    const toggles = wrapper.findAll('[data-test="suggest-entity-toggle"]')
    await toggles[0].trigger('click')
    await flushPromises()
    expect(toggles[0].attributes('aria-checked')).toBe('false')
    expect(toggles[1].attributes('aria-checked')).toBe('true')

    freezeMappingMock.mockResolvedValueOnce({ frozen: 1, skipped: 0, refused: 0, version: 'inspect.v1' })
    await freezeViaConfirm(wrapper)

    expect(freezeMappingMock).toHaveBeenCalledTimes(1)
    const [repoId, posted] = freezeMappingMock.mock.calls[0]
    expect(repoId).toBe('repo_1')
    const p = posted as SuggestionProposal
    // The entity stays checked (one row still approved); only the toggled
    // candidate carries checked=false.
    expect(p.entities[0].checked).toBe(true)
    expect(p.entities[0].candidates[0].checked).toBe(false)
    expect(p.entities[0].candidates[1].checked).toBe(true)

    // The frozen summary renders.
    expect(wrapper.get('[data-test="suggest-freeze-summary"]').text()).toContain('1 mappings frozen')
  })

  it('unchecking the LAST row of an entity unchecks the entity; re-checking a row re-checks it', async () => {
    const wrapper = await analyzed()
    const toggles = wrapper.findAll('[data-test="suggest-entity-toggle"]')

    // Uncheck both rows of ent-1 → the entity flag drops.
    await toggles[0].trigger('click')
    await toggles[1].trigger('click')
    await flushPromises()

    // Check the low-confidence row (ent-2) → its entity flag rises.
    await toggles[2].trigger('click')
    await flushPromises()

    freezeMappingMock.mockResolvedValueOnce({ frozen: 1, skipped: 0, refused: 0, version: 'inspect.v1' })
    await freezeViaConfirm(wrapper)

    const [, posted] = freezeMappingMock.mock.calls[0]
    const p = posted as SuggestionProposal
    expect(p.entities[0].checked).toBe(false)
    expect(p.entities[0].candidates[0].checked).toBe(false)
    expect(p.entities[0].candidates[1].checked).toBe(false)
    expect(p.entities[1].checked).toBe(true)
    expect(p.entities[1].candidates[0].checked).toBe(true)
  })

  it('the group master toggle sets entity AND candidate flags; it reads candidate-level state', async () => {
    const wrapper = await analyzed()

    // The namespace group select-all reflects every row checked.
    const groupToggle = wrapper.get('[data-test="suggest-group-selectall-namespace"]')
    expect(groupToggle.attributes('aria-checked')).toBe('true')

    // Unchecking ONE row flips the master off (candidate-level read).
    const toggles = wrapper.findAll('[data-test="suggest-entity-toggle"]')
    await toggles[0].trigger('click')
    await flushPromises()
    expect(groupToggle.attributes('aria-checked')).toBe('false')

    // Master ON: every namespace row + its entity re-checked.
    await groupToggle.trigger('click')
    await flushPromises()
    expect(toggles[0].attributes('aria-checked')).toBe('true')
    expect(toggles[1].attributes('aria-checked')).toBe('true')

    // Master OFF: every namespace row unchecked AND ent-1 (all rows now off) drops.
    await groupToggle.trigger('click')
    await flushPromises()

    freezeMappingMock.mockResolvedValueOnce({ frozen: 0, skipped: 0, refused: 0, version: 'inspect.v1' })
    // ent-2 row on so the freeze button is enabled.
    await toggles[2].trigger('click')
    await flushPromises()
    await freezeViaConfirm(wrapper)

    const [, posted] = freezeMappingMock.mock.calls[0]
    const p = posted as SuggestionProposal
    expect(p.entities[0].checked).toBe(false)
    expect(p.entities[0].candidates[0].checked).toBe(false)
    expect(p.entities[0].candidates[1].checked).toBe(false)
  })

  it('emits `frozen` after a successful freeze so the masked list can refresh', async () => {
    const wrapper = await analyzed()

    freezeMappingMock.mockResolvedValueOnce({ frozen: 1, skipped: 1, refused: 0, version: 'inspect.v1' })
    await freezeViaConfirm(wrapper)

    expect(wrapper.emitted('frozen')).toHaveLength(1)
  })

  it('does NOT render the suggest control for a member (whole panel is admin-gated)', () => {
    const wrapper = mountPanel('member')
    expect(wrapper.find('[data-test="suggest-panel"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="suggest-analyze"]').exists()).toBe(false)
    // A member never even has the suggest client method reachable from here.
    expect(suggestMappingMock).not.toHaveBeenCalled()
  })

  it('surfaces a SANITIZED inline error on a 409 conflict from freeze', async () => {
    const wrapper = await analyzed()

    const { ApiResponseError } = await import('@/api/client')
    // The raw server message must NOT be surfaced verbatim for a 409.
    freezeMappingMock.mockRejectedValueOnce(
      new ApiResponseError(409, 'value payment-service-prod already mapped to lake-x'),
    )
    await freezeViaConfirm(wrapper)

    const err = wrapper.get('[data-test="suggest-freeze-error"]').text()
    expect(err).toContain('already mapped to a different fake')
    // Sanitized: no raw value / raw upstream message leaks through.
    expect(err).not.toContain('payment-service-prod')
    expect(err).not.toContain('lake-x')
    // No frozen summary on a failed freeze.
    expect(wrapper.find('[data-test="suggest-freeze-summary"]').exists()).toBe(false)
  })

  it('renders an EmptyState when the proposal has no entities', async () => {
    const wrapper = mountPanel('admin')
    suggestMappingMock.mockResolvedValueOnce({ version: 'inspect.v1', repo: 'team/app', entities: [] })
    await wrapper.get('[data-test="suggest-analyze"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-test="suggest-empty"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="suggest-freeze"]').exists()).toBe(false)
  })

  it('renders the shared 502 ErrorState when suggest hits an unavailable upstream', async () => {
    const wrapper = mountPanel('admin')
    const { ApiResponseError } = await import('@/api/client')
    suggestMappingMock.mockRejectedValueOnce(new ApiResponseError(502, 'upstream down'))
    await wrapper.get('[data-test="suggest-analyze"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-test="suggest-upstream"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('Upstream unavailable')
  })
})
