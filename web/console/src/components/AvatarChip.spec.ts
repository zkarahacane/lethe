// Proves AvatarChip initial-derivation (BL-01):
//   - an email derives two initials from the local-part (domain ignored)
//   - a "first last" display name derives one initial from each token
//   - a single-token input falls back to the first two letters
//   - empty / non-alpha input renders the "?" placeholder
//   - the chip is decorative (aria-hidden) so the adjacent label stays the a11y name

import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import AvatarChip from '@/components/AvatarChip.vue'

function initialsFor(label: string): string {
  return mount(AvatarChip, { props: { label } }).text()
}

describe('AvatarChip — initial derivation', () => {
  it('derives two initials from an email local-part, ignoring the domain', () => {
    expect(initialsFor('ada.lovelace@acme.example')).toBe('AL')
    expect(initialsFor('grace_hopper@navy.mil')).toBe('GH')
    expect(initialsFor('alan-turing@bletchley.uk')).toBe('AT')
  })

  it('derives one initial per token from a display name', () => {
    expect(initialsFor('Ada Lovelace')).toBe('AL')
  })

  it('falls back to the first two letters for a single-token input', () => {
    expect(initialsFor('root@x')).toBe('RO')
    expect(initialsFor('neo')).toBe('NE')
  })

  it('renders a "?" placeholder for empty or non-alpha input', () => {
    expect(initialsFor('')).toBe('?')
    expect(initialsFor('   ')).toBe('?')
    expect(initialsFor('@@@')).toBe('?')
  })

  it('is decorative (aria-hidden) so the adjacent label is the accessible name', () => {
    const wrapper = mount(AvatarChip, { props: { label: 'ada@acme.example' } })
    expect(wrapper.attributes('aria-hidden')).toBe('true')
  })
})
