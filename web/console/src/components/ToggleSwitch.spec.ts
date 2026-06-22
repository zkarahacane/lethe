// ToggleSwitch primitive (FLAG-1, approved) — locked-token on/off switch.
//
// Proves the a11y + interaction contract:
//   - renders role="switch" with aria-checked reflecting modelValue
//   - a click emits update:modelValue with the NEGATED value
//   - disabled blocks the emit (no toggle for a member/read-only context)
//   - no raw hex/rgb color literal appears in the component markup (tokens only)
//
// Tokens-only styling is asserted against the rendered markup; the actual color
// binding (border off / green on) lives in scoped CSS referencing custom props.

import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import ToggleSwitch from '@/components/ToggleSwitch.vue'

describe('ToggleSwitch — locked-token on/off switch (FLAG-1)', () => {
  it('renders role="switch" with aria-checked reflecting modelValue', () => {
    const on = mount(ToggleSwitch, { props: { modelValue: true, label: 'fqdn' } })
    const onBtn = on.get('[role="switch"]')
    expect(onBtn.attributes('aria-checked')).toBe('true')

    const off = mount(ToggleSwitch, { props: { modelValue: false, label: 'ipv4' } })
    const offBtn = off.get('[role="switch"]')
    expect(offBtn.attributes('aria-checked')).toBe('false')
  })

  it('a click emits update:modelValue with the negated value', async () => {
    const wrapper = mount(ToggleSwitch, { props: { modelValue: false } })
    await wrapper.get('[role="switch"]').trigger('click')
    expect(wrapper.emitted('update:modelValue')).toBeTruthy()
    expect(wrapper.emitted('update:modelValue')![0]).toEqual([true])

    const onWrapper = mount(ToggleSwitch, { props: { modelValue: true } })
    await onWrapper.get('[role="switch"]').trigger('click')
    expect(onWrapper.emitted('update:modelValue')![0]).toEqual([false])
  })

  it('disabled blocks the emit (member/read-only context)', async () => {
    const wrapper = mount(ToggleSwitch, { props: { modelValue: false, disabled: true } })
    const btn = wrapper.get('[role="switch"]')
    expect(btn.attributes('disabled')).toBeDefined()
    await btn.trigger('click')
    expect(wrapper.emitted('update:modelValue')).toBeFalsy()
  })

  it('exposes an accessible name when a label is provided', () => {
    const wrapper = mount(ToggleSwitch, { props: { modelValue: true, label: 'namespace' } })
    const btn = wrapper.get('[role="switch"]')
    // The label is conveyed via aria-label so screen readers announce the pattern.
    expect(btn.attributes('aria-label')).toContain('namespace')
  })

  it('has no raw hex/rgb color literal in the rendered markup (tokens only)', () => {
    const wrapper = mount(ToggleSwitch, { props: { modelValue: true } })
    const html = wrapper.html()
    expect(/#[0-9a-fA-F]{3,8}\b/.test(html)).toBe(false)
    expect(/rg(b|ba)\(/.test(html)).toBe(false)
  })
})
