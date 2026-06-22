// Proves the type-to-confirm gate of the DestructiveConfirm primitive (D-13, UI-12):
//   - the confirm button is DISABLED initially when requireTypeToConfirm is set
//   - it becomes enabled ONLY when the typed value EXACTLY matches resourceName
//   - the `confirm` event does NOT fire while the button is disabled
//   - the LOCKED copy "This can't be undone." is rendered verbatim
//
// Modal teleports to <body>; the spec stubs Teleport so the dialog renders inline
// and is queryable from the wrapper.

import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import DestructiveConfirm from '@/components/DestructiveConfirm.vue'

function mountConfirm(props: Record<string, unknown>) {
  return mount(DestructiveConfirm, {
    props: {
      open: true,
      resourceName: 'payment-service',
      blastRadius: 'Deletes the repository and revokes 3 active grants.',
      requireTypeToConfirm: true,
      ...props,
    },
    global: {
      stubs: {
        // Render teleported dialog content inline so the wrapper can query it.
        teleport: true,
      },
    },
  })
}

describe('DestructiveConfirm — type-to-confirm gate', () => {
  it('renders the locked "This can\'t be undone." copy verbatim', () => {
    const wrapper = mountConfirm({})
    expect(wrapper.text()).toContain("This can't be undone.")
  })

  it('states the blast radius from props', () => {
    const wrapper = mountConfirm({})
    expect(wrapper.text()).toContain('Deletes the repository and revokes 3 active grants.')
  })

  it('disables the confirm button initially when requireTypeToConfirm is set', () => {
    const wrapper = mountConfirm({})
    const confirmBtn = wrapper.find('[data-test="confirm"]')
    expect(confirmBtn.attributes('disabled')).toBeDefined()
  })

  it('does NOT emit confirm while the button is disabled (name not yet matched)', async () => {
    const wrapper = mountConfirm({})
    await wrapper.find('[data-test="confirm-input"]').setValue('wrong-name')
    await wrapper.find('[data-test="confirm"]').trigger('click')
    expect(wrapper.emitted('confirm')).toBeUndefined()
  })

  it('enables the confirm button ONLY when the typed value exactly matches the resource name', async () => {
    const wrapper = mountConfirm({})
    const input = wrapper.find('[data-test="confirm-input"]')

    await input.setValue('payment-servic') // off by one
    expect(wrapper.find('[data-test="confirm"]').attributes('disabled')).toBeDefined()

    await input.setValue('payment-service') // exact match
    expect(wrapper.find('[data-test="confirm"]').attributes('disabled')).toBeUndefined()
  })

  it('emits confirm when enabled (typed name matches) and the button is clicked', async () => {
    const wrapper = mountConfirm({})
    await wrapper.find('[data-test="confirm-input"]').setValue('payment-service')
    await wrapper.find('[data-test="confirm"]').trigger('click')
    expect(wrapper.emitted('confirm')).toHaveLength(1)
  })

  it('emits cancel when the cancel button is clicked', async () => {
    const wrapper = mountConfirm({})
    await wrapper.find('[data-test="cancel"]').trigger('click')
    expect(wrapper.emitted('cancel')).toHaveLength(1)
  })

  it('without requireTypeToConfirm the confirm button is enabled immediately', () => {
    const wrapper = mountConfirm({ requireTypeToConfirm: false })
    expect(wrapper.find('[data-test="confirm"]').attributes('disabled')).toBeUndefined()
  })
})
