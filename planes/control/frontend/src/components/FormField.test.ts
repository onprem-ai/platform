import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'

import FormField from './FormField.vue'

describe('FormField', () => {
  it('ties its label to the input and keeps the explanation behind an info icon', () => {
    const wrapper = mount(FormField, {
      props: { label: 'Subdirectory (optional)', hint: '___probe___ Empty for the whole repository.' },
      slots: { default: `<template #default="{ inputId }"><input :id="inputId" data-testid="field" /></template>` },
      attachTo: document.body,
    })
    const label = wrapper.get('label')
    expect(label.text()).toBe('Subdirectory (optional)')
    expect(label.attributes('for')).toBe(wrapper.get('[data-testid="field"]').attributes('id'))
    // The explanation is not printed under the input; the icon names it for screen readers.
    expect(wrapper.text()).not.toContain('Empty for the whole repository')
    expect(wrapper.html()).toContain('___probe___ Empty for the whole repository.')
    wrapper.unmount()
  })

  it('draws no info icon for a field without an explanation', () => {
    const wrapper = mount(FormField, {
      props: { label: 'Revisions to keep' },
      slots: { default: `<template #default="{ inputId }"><input :id="inputId" /></template>` },
    })
    expect(wrapper.find('button').exists()).toBe(false)
  })
})
