import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { toastBody } from './toastBody'

// A toast closes only through its close button: the buttons in its row run
// their action and leave it open, which the library's own action and cancel
// buttons do not.
describe('the toast body', () => {
  it('shows the text with the buttons in a row below it, and a click only runs the button', async () => {
    const copy = vi.fn()
    const open = vi.fn()
    const options = toastBody('The message', [
      { label: 'Copy', onClick: copy },
      { label: 'Open error report', primary: true, onClick: open },
    ])
    const wrapper = mount(options.description, { props: options.componentProps })

    expect(wrapper.text()).toContain('The message')
    const buttons = wrapper.findAll('button')
    expect(buttons.map((button) => button.text())).toEqual(['Copy', 'Open error report'])
    expect(buttons[0].attributes()).not.toHaveProperty('data-primary')
    expect(buttons[1].attributes()).toHaveProperty('data-primary')
    // Drawn as links, not with the library's button look (its `data-button` rules
    // resize the button on hover).
    for (const button of buttons) {
      expect(button.attributes()).not.toHaveProperty('data-button')
      expect(button.classes()).toContain('toast-body-link')
    }

    await buttons[0].trigger('click')
    await buttons[1].trigger('click')
    expect(copy).toHaveBeenCalledOnce()
    expect(open).toHaveBeenCalledOnce()
    expect(wrapper.emitted()).not.toHaveProperty('closeToast')
  })

  it('draws a button that cannot be used now disabled, with the reason', () => {
    const options = toastBody('The message', [
      { label: 'Open error report', primary: true, onClick: vi.fn(), unavailableReason: '___probe___ not saved' },
    ])
    const wrapper = mount(options.description, { props: options.componentProps })
    const button = wrapper.find('button')
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.attributes('title')).toBe('___probe___ not saved')
  })
})
