// AddMappingForm — manual mapping creation on the repo Mapping tab (admin-only).
//
// Proves the form contract (quick-260612-jxb):
//   (1) admin render: original (required) + category select (the five engine
//       categories, default "term") + fake ("Auto-generated if empty"), submit
//       disabled while original is blank
//   (2) supplied fake: freezeMapping is called with the EXACT synthetic
//       inspect.v1 proposal; success shows the fake verbatim; emits "frozen";
//       the form resets
//   (3) empty fake: suggestion.fake is "" in the posted proposal; the minted
//       fake is resolved via a before/after id-diff of GET .../mappings
//   (4) refusal {refused:1}: inline role="alert" naming the ecosystem guard;
//       never a silent no-op; no "frozen" emit
//   (5) idempotent no-op {skipped:1}: "Already mapped" inline notice
//   (6) 409 ApiResponseError: err.message inline with role="alert"
//   (7) a member renders NOTHING (self-gates on isAdmin)
//
// The api client is mocked so the freezeMapping payload shape is asserted
// precisely (same idiom as LetheignoreEditor.spec.ts / SuggestionPanel.spec.ts).

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { useAuthStore } from '@/stores/auth'
import type { FreezeResult, MappingEntryDTO, MeDTO, Role, SuggestionProposal } from '@/api/types'

const freezeMappingMock = vi.fn()
const getMock = vi.fn()

vi.mock('@/api/client', () => ({
  freezeMapping: (repoId: string, proposal: unknown) => freezeMappingMock(repoId, proposal),
  get: (path: string) => getMock(path),
  NetworkError: class NetworkError extends Error {},
  ApiResponseError: class ApiResponseError extends Error {
    status: number
    constructor(status: number, message: string) {
      super(message)
      this.status = status
    }
  },
}))

import AddMappingForm from '@/components/AddMappingForm.vue'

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

function mountForm(role: Role) {
  setActivePinia(createPinia())
  useAuthStore().user = meWithRole(role)
  return mount(AddMappingForm, { props: { repoId: 'repo_1' } })
}

/** The LOCKED synthetic inspect.v1 proposal shape the form must post. */
function expectedProposal(value: string, category: string, fake: string): SuggestionProposal {
  return {
    version: 'inspect.v1',
    repo: '',
    entities: [
      {
        id: 'manual',
        fake_root: '',
        confidence: 'high',
        why: 'manual',
        checked: true,
        candidates: [
          {
            value,
            category,
            frequency: 1,
            file_spread: 1,
            suggestion: { fake, confidence: 'high', why: 'manual' },
          },
        ],
      },
    ],
  }
}

function freezeResult(frozen: number, skipped: number, refused: number): FreezeResult {
  return { frozen, skipped, refused, version: 'inspect.v1' }
}

function entry(id: string, fake: string): MappingEntryDTO {
  return { id, category: 'term', fake, masked: '••••••••' }
}

async function fillAndSubmit(
  wrapper: ReturnType<typeof mountForm>,
  original: string,
  fake = '',
): Promise<void> {
  await wrapper.get('[data-test="addmapping-original"]').setValue(original)
  if (fake !== '') {
    await wrapper.get('[data-test="addmapping-fake"]').setValue(fake)
  }
  await wrapper.get('form').trigger('submit')
  await flushPromises()
}

describe('AddMappingForm — manual mapping creation (admin-only)', () => {
  beforeEach(() => {
    freezeMappingMock.mockReset()
    getMock.mockReset()
  })
  afterEach(() => vi.clearAllMocks())

  it('renders the admin form: five categories defaulting to term, fake auto-generated hint, submit disabled while original is blank', async () => {
    const wrapper = mountForm('admin')
    await flushPromises()

    expect(wrapper.find('[data-test="addmapping-panel"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="addmapping-original"]').exists()).toBe(true)

    const options = wrapper
      .get('[data-test="addmapping-category"]')
      .findAll('option')
      .map((o) => o.attributes('value'))
    expect(options).toEqual(['fqdn', 'ipv4', 'namespace', 'hostname', 'term'])
    const select = wrapper.get('[data-test="addmapping-category"]').element as HTMLSelectElement
    expect(select.value).toBe('term')

    expect(wrapper.get('[data-test="addmapping-fake"]').attributes('placeholder')).toBe(
      'Auto-generated if empty',
    )

    // Blank original → submit disabled.
    expect(wrapper.get('[data-test="addmapping-submit"]').attributes('disabled')).toBeDefined()

    // Typing an original enables it.
    await wrapper.get('[data-test="addmapping-original"]').setValue('orgcorp')
    expect(wrapper.get('[data-test="addmapping-submit"]').attributes('disabled')).toBeUndefined()
  })

  it('posts the EXACT synthetic inspect.v1 proposal for a supplied fake, shows it verbatim, emits frozen and resets', async () => {
    freezeMappingMock.mockResolvedValueOnce(freezeResult(1, 0, 0))
    const wrapper = mountForm('admin')
    await flushPromises()

    await fillAndSubmit(wrapper, 'orgcorp-billing', 'skyhaven-billing')

    expect(freezeMappingMock).toHaveBeenCalledTimes(1)
    expect(freezeMappingMock).toHaveBeenCalledWith(
      'repo_1',
      expectedProposal('orgcorp-billing', 'term', 'skyhaven-billing'),
    )

    // Success line shows the supplied fake verbatim; the component emits frozen.
    expect(wrapper.get('[data-test="addmapping-success"]').text()).toContain('skyhaven-billing')
    expect(wrapper.emitted('frozen')).toBeTruthy()

    // The form resets.
    const originalInput = wrapper.get('[data-test="addmapping-original"]')
      .element as HTMLInputElement
    const fakeInput = wrapper.get('[data-test="addmapping-fake"]').element as HTMLInputElement
    expect(originalInput.value).toBe('')
    expect(fakeInput.value).toBe('')
  })

  it('posts an empty suggestion.fake and resolves the minted fake via the before/after id-diff', async () => {
    // Snapshot before submit, re-fetch after success: exactly one new id.
    getMock
      .mockResolvedValueOnce([entry('a', 'existing-fake')])
      .mockResolvedValueOnce([entry('a', 'existing-fake'), entry('b', 'minted-fake')])
    freezeMappingMock.mockResolvedValueOnce(freezeResult(1, 0, 0))
    const wrapper = mountForm('admin')
    await flushPromises()

    await fillAndSubmit(wrapper, 'orgcorp')

    expect(freezeMappingMock).toHaveBeenCalledWith(
      'repo_1',
      expectedProposal('orgcorp', 'term', ''),
    )
    expect(getMock).toHaveBeenCalledTimes(2)
    expect(getMock).toHaveBeenCalledWith('/api/v1/repos/repo_1/mappings')

    expect(wrapper.get('[data-test="addmapping-success"]').text()).toContain('minted-fake')
    expect(wrapper.emitted('frozen')).toBeTruthy()
  })

  it('falls back to the generic success line when the id-diff is not exactly one row', async () => {
    // Two new rows (e.g. a concurrent freeze) → honest generic line.
    getMock
      .mockResolvedValueOnce([entry('a', 'existing-fake')])
      .mockResolvedValueOnce([entry('a', 'existing-fake'), entry('b', 'x'), entry('c', 'y')])
    freezeMappingMock.mockResolvedValueOnce(freezeResult(1, 0, 0))
    const wrapper = mountForm('admin')
    await flushPromises()

    await fillAndSubmit(wrapper, 'orgcorp')

    expect(wrapper.get('[data-test="addmapping-success"]').text()).toContain(
      'Mapping frozen — see Mapping entries.',
    )
    expect(wrapper.emitted('frozen')).toBeTruthy()
  })

  it('renders the ecosystem-guard refusal inline (role=alert), never a silent no-op, and does not emit frozen', async () => {
    getMock.mockResolvedValue([])
    freezeMappingMock.mockResolvedValueOnce(freezeResult(0, 0, 1))
    const wrapper = mountForm('admin')
    await flushPromises()

    await fillAndSubmit(wrapper, 'django')

    const alert = wrapper.get('[data-test="addmapping-error"]')
    expect(alert.attributes('role')).toBe('alert')
    expect(alert.text()).toContain('Refused by the ecosystem guard')
    expect(alert.text()).toContain('Nothing was added.')
    expect(wrapper.emitted('frozen')).toBeFalsy()
  })

  it('renders the already-mapped notice on an idempotent no-op', async () => {
    getMock.mockResolvedValue([])
    freezeMappingMock.mockResolvedValueOnce(freezeResult(0, 1, 0))
    const wrapper = mountForm('admin')
    await flushPromises()

    await fillAndSubmit(wrapper, 'orgcorp')

    expect(wrapper.get('[data-test="addmapping-notice"]').text()).toContain(
      'Already mapped — an identical mapping exists.',
    )
    expect(wrapper.emitted('frozen')).toBeFalsy()
  })

  it('surfaces a 409 ApiResponseError message inline with role=alert', async () => {
    const { ApiResponseError } = await import('@/api/client')
    getMock.mockResolvedValue([])
    freezeMappingMock.mockRejectedValueOnce(
      new ApiResponseError(409, 'inspect: freeze conflict (ref=XYZ): value already mapped differently'),
    )
    const wrapper = mountForm('admin')
    await flushPromises()

    await fillAndSubmit(wrapper, 'orgcorp')

    const alert = wrapper.get('[data-test="addmapping-error"]')
    expect(alert.attributes('role')).toBe('alert')
    expect(alert.text()).toContain('value already mapped differently')
    expect(wrapper.emitted('frozen')).toBeFalsy()
  })

  it('renders NOTHING for a member (self-gates on isAdmin)', async () => {
    const wrapper = mountForm('member')
    await flushPromises()

    expect(wrapper.find('[data-test="addmapping-panel"]').exists()).toBe(false)
    expect(wrapper.find('form').exists()).toBe(false)
    expect(freezeMappingMock).not.toHaveBeenCalled()
    expect(getMock).not.toHaveBeenCalled()
  })
})
