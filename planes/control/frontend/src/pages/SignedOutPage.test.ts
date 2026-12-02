import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import SignedOutPage from '@/pages/SignedOutPage.vue'

afterEach(() => {
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('SignedOutPage', () => {
  it('never leaves by itself, and signs in again only when asked', async () => {
    const assign = vi.fn()
    vi.spyOn(globalThis, 'location', 'get').mockReturnValue({ assign } as unknown as Location)
    const wrapper = mount(SignedOutPage, { attachTo: document.body })
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(assign).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('You are signed out')
    document.body.querySelector<HTMLElement>('[data-testid="sign-in-again"]')!.click()
    expect(assign).toHaveBeenCalledWith('/login')
    wrapper.unmount()
  })
})
