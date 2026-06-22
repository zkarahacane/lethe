// Proves the shared full-page ErrorState component (UI-13, D-04/D-05):
//   - status=404 renders the LOCKED cross-tenant-safe copy and NO Retry button
//     (T-18-03-IE — no existence oracle)
//   - status=403 renders a forbidden message + a RouterLink to /account ("Back to
//     My Account"), no Retry button
//   - status=502 renders the sanitized "upstream unavailable" copy + a Retry button
//     that invokes the onRetry callback exactly once when clicked
//   - status=502 with NO onRetry mounts without throwing (Retry hidden/inert)
//
// RouterLink is stubbed to a plain anchor so we can assert the `to="/account"`
// affordance without booting a real router.

import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import ErrorState from '@/components/ErrorState.vue'

// A minimal RouterLink stub: renders an <a :href="to"> so `to="/account"` is
// assertable, with the default slot content (the label).
const RouterLinkStub = {
  props: ['to'],
  template: '<a class="router-link" :href="to"><slot /></a>',
}

function mountState(props: { status: 403 | 404 | 502; onRetry?: () => void }) {
  return mount(ErrorState, {
    props,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
}

describe('ErrorState — full-page 403/404/502', () => {
  it('status=404: renders the cross-tenant-safe copy and NO Retry button', () => {
    const wrapper = mountState({ status: 404 })
    // The locked cross-tenant-safe wording — no existence oracle (T-18-03-IE).
    expect(wrapper.text()).toContain('does not exist in your Organization')
    // No Retry affordance on the 404 path.
    expect(wrapper.find('[data-test="error-retry"]').exists()).toBe(false)
  })

  it('status=403: renders a forbidden message and a RouterLink to /account', () => {
    const wrapper = mountState({ status: 403 })
    expect(wrapper.text().toLowerCase()).toContain('forbidden')
    const link = wrapper.find('a.router-link')
    expect(link.exists()).toBe(true)
    expect(link.attributes('href')).toBe('/account')
    expect(link.text()).toContain('Back to My Account')
    // No Retry on the 403 path.
    expect(wrapper.find('[data-test="error-retry"]').exists()).toBe(false)
  })

  it('status=502: renders the sanitized copy + a Retry button that calls onRetry once', async () => {
    const onRetry = vi.fn()
    const wrapper = mountState({ status: 502, onRetry })
    expect(wrapper.text().toLowerCase()).toContain('upstream')
    const retry = wrapper.find('[data-test="error-retry"]')
    expect(retry.exists()).toBe(true)
    await retry.trigger('click')
    expect(onRetry).toHaveBeenCalledOnce()
  })

  it('status=502 with NO onRetry: mounts without throwing (Retry hidden or inert)', () => {
    expect(() => mountState({ status: 502 })).not.toThrow()
    const wrapper = mountState({ status: 502 })
    // When no handler is supplied the Retry control must not be present/active.
    expect(wrapper.find('[data-test="error-retry"]').exists()).toBe(false)
  })
})
