import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'

import InfoHint from './InfoHint.vue'

describe('InfoHint', () => {
  it('opens its text on a click, at once', async () => {
    const wrapper = mount(InfoHint, {
      props: { text: '___probe___ why this is disabled' },
      attrs: { 'data-testid': 'hint' },
      attachTo: document.body,
    })
    const trigger = wrapper.get('[data-testid="hint"]')
    expect(trigger.attributes('aria-expanded')).toBe('false')
    await trigger.trigger('click')
    // The popover's own state lands after one tick, as for every popover in these
    // tests (ErrorReportsPage.test.ts); a hover title would take the browser's delay.
    await vi.waitFor(() =>
      expect(wrapper.get('[data-testid="hint"]').attributes('aria-expanded')).toBe('true'),
    )
    expect(document.body.textContent).toContain('___probe___ why this is disabled')
    wrapper.unmount()
  })

  it('names its text for screen readers without opening', () => {
    const wrapper = mount(InfoHint, { props: { text: '___probe___ reason' }, attrs: { 'data-testid': 'hint' } })
    expect(wrapper.get('[data-testid="hint"]').attributes('aria-label')).toBe('___probe___ reason')
    wrapper.unmount()
  })

  it('draws its tone as the icon and its colour', () => {
    for (const tone of ['info', 'alert'] as const) {
      const wrapper = mount(InfoHint, { props: { text: '___probe___', tone }, attrs: { 'data-testid': 'hint' } })
      expect(wrapper.get('[data-testid="hint"]').attributes('data-tone')).toBe(tone)
      wrapper.unmount()
    }
  })

  it('with a title, opens its text in a dialog with that heading', async () => {
    const wrapper = mount(InfoHint, {
      props: { text: '___probe___ the whole failure message', tone: 'alert', title: '___probe___ heading' },
      attrs: { 'data-testid': 'hint' },
      attachTo: document.body,
    })
    expect(document.body.textContent).not.toContain('___probe___ the whole failure message')
    await wrapper.get('[data-testid="hint"]').trigger('click')
    await vi.waitFor(() => expect(document.querySelector('[role="dialog"]')).not.toBeNull())
    const dialog = document.querySelector('[role="dialog"]')!
    expect(dialog.textContent).toContain('___probe___ heading')
    expect(dialog.textContent).toContain('___probe___ the whole failure message')
    wrapper.unmount()
  })

  it('with a body in its slot, shows that body in the dialog in place of the text', async () => {
    const wrapper = mount(InfoHint, {
      props: { text: '___probe___ summary', tone: 'alert', title: '___probe___ heading' },
      slots: { default: '<p data-testid="hint-body">___probe___ structured body</p>' },
      attrs: { 'data-testid': 'hint' },
      attachTo: document.body,
    })
    await wrapper.get('[data-testid="hint"]').trigger('click')
    await vi.waitFor(() => expect(document.querySelector('[data-testid="hint-body"]')).not.toBeNull())
    expect(document.querySelector('[role="dialog"]')!.textContent).toContain('___probe___ structured body')
    // The summary stays for screen readers only.
    expect(wrapper.get('[data-testid="hint"]').attributes('aria-label')).toBe('___probe___ summary')
    wrapper.unmount()
  })

  it('with a label, is named by what it explains and keeps the lines of its text', async () => {
    const wrapper = mount(InfoHint, {
      props: { text: '___probe___ first line\n___probe___ second line', label: 'About ___probe___' },
      attrs: { 'data-testid': 'hint' },
      attachTo: document.body,
    })
    const trigger = wrapper.get('[data-testid="hint"]')
    expect(trigger.attributes('aria-label')).toBe('About ___probe___')
    expect(document.body.textContent).not.toContain('___probe___ second line')
    await trigger.trigger('click')
    await vi.waitFor(() => expect(document.body.textContent).toContain('___probe___ second line'))
    const shown = [...document.body.querySelectorAll('*')].find(
      (each) => each.children.length === 0 && each.textContent!.includes('___probe___ second line'),
    )!
    expect(shown.textContent).toContain('___probe___ first line\n___probe___ second line')
    expect(shown.className).toContain('whitespace-pre-line')
    wrapper.unmount()
  })

  it('with a label and a title, names the dialog\'s icon by the label', () => {
    const wrapper = mount(InfoHint, {
      props: { text: '___probe___ long text', title: '___probe___ heading', label: 'About ___probe___' },
      attrs: { 'data-testid': 'hint' },
    })
    expect(wrapper.get('[data-testid="hint"]').attributes('aria-label')).toBe('About ___probe___')
    wrapper.unmount()
  })
})
