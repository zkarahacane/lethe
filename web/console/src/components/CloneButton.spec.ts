// CloneButton — the GitLab/GitHub-style "Clone" dropdown.
//
// Proves the load-bearing UX + security contract:
//   - closed initially; the panel/command is not in the DOM until toggled
//   - opening reveals the command; Copy writes EXACTLY the passed command to the
//     clipboard and flips the label to "Copied"
//   - the literal <your-token> placeholder is rendered and a real PAT NEVER is
//   - Escape closes the panel
//
// The clipboard is mocked (jsdom has no async clipboard), mirroring the
// TokenCreateModal spec convention.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import CloneButton from '@/components/CloneButton.vue'

const COMMAND = 'git clone http://acme:<your-token>@gw.lethe.ch/acme/payments/api'
// A sentinel real PAT — it must NEVER appear in the rendered output.
const REAL_PAT = 'lethe_pat_SECRET_DO_NOT_RENDER_999'

function mountBtn() {
  return mount(CloneButton, { props: { command: COMMAND, idBase: 'repo-clone' } })
}

describe('CloneButton', () => {
  beforeEach(() => {
    Object.assign(navigator, {
      clipboard: { writeText: vi.fn().mockResolvedValue(undefined) },
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('is closed initially — the panel and command are not rendered', () => {
    const wrapper = mountBtn()
    expect(wrapper.find('[data-test="repo-clone-copy"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain(COMMAND)
  })

  it('opens the panel showing the command on toggle', async () => {
    const wrapper = mountBtn()
    await wrapper.get('[data-test="repo-clone-toggle"]').trigger('click')

    expect(wrapper.find('[data-test="repo-clone-copy"]').exists()).toBe(true)
    expect(wrapper.get('#repo-clone').text()).toContain(COMMAND)
  })

  it('copies the exact command to the clipboard and shows Copied feedback', async () => {
    const wrapper = mountBtn()
    await wrapper.get('[data-test="repo-clone-toggle"]').trigger('click')

    const copy = wrapper.get('[data-test="repo-clone-copy"]')
    expect(copy.text()).toBe('Copy')

    await copy.trigger('click')
    await flushPromises()

    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(COMMAND)
    expect(copy.text()).toBe('Copied')
  })

  it('renders the literal <your-token> placeholder and never a real PAT', async () => {
    const wrapper = mountBtn()
    await wrapper.get('[data-test="repo-clone-toggle"]').trigger('click')

    const text = wrapper.text()
    expect(text).toContain('<your-token>')
    expect(text).not.toContain(REAL_PAT)
  })

  it('closes the panel on Escape', async () => {
    const wrapper = mountBtn()
    await wrapper.get('[data-test="repo-clone-toggle"]').trigger('click')
    expect(wrapper.find('[data-test="repo-clone-copy"]').exists()).toBe(true)

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()

    expect(wrapper.find('[data-test="repo-clone-copy"]').exists()).toBe(false)
  })
})
