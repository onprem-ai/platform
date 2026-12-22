import { afterEach, describe, expect, it } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h, ref } from 'vue'

import ControlPlaneApiKeyScopePicker from '@/components/ControlPlaneApiKeyScopePicker.vue'
import {
  allOfAccountScopeSelection,
  scopesOfSelection,
  type ControlPlaneApiKeyScopeChoices,
  type ControlPlaneApiKeyScopeSelection,
} from '@/utils/controlPlaneApiKeyForm'

// The scope picker the create dialog and the agent access confirm page share: what a
// new control plane API key may do. The lists are the control plane's; the picker
// holds the choice and the ticks and computes no permission of its own.

const CHOICES: ControlPlaneApiKeyScopeChoices = {
  permission_scope_choices: ['alerts:read', 'metrics:read', 'models:write'],
  privileged_scope_choices: [
    { permission: 'users:read', description: 'List the accounts and their roles' },
    { permission: 'users:write', description: 'Deactivate and reactivate accounts, and change their roles' },
  ],
  read_only_scope_choices: ['alerts:read', 'metrics:read'],
}

interface PickerOptions {
  choices?: ControlPlaneApiKeyScopeChoices | null
  choicesFailed?: boolean
  disabled?: boolean
  selection?: ControlPlaneApiKeyScopeSelection
}

/** The picker in a parent that holds its selection, as both pages do. */
function mountPicker(options: PickerOptions = {}) {
  const selection = ref<ControlPlaneApiKeyScopeSelection>(
    options.selection ?? allOfAccountScopeSelection(),
  )
  const choices = options.choices === undefined ? CHOICES : options.choices
  const Parent = defineComponent({
    setup() {
      return () =>
        h(ControlPlaneApiKeyScopePicker, {
          modelValue: selection.value,
          'onUpdate:modelValue': (next: ControlPlaneApiKeyScopeSelection) => {
            selection.value = next
          },
          choices,
          choicesFailed: options.choicesFailed ?? false,
          disabled: options.disabled ?? false,
        })
    },
  })
  // Attached to the document: the test window sends a clicked checkbox's or radio's
  // change event only for an element that is in the document, as the pages' are.
  const wrapper = mount(Parent, { attachTo: document.body })
  mounted.push(wrapper)
  return { wrapper, selection }
}

const mounted: VueWrapper[] = []

afterEach(() => {
  for (const wrapper of mounted.splice(0)) wrapper.unmount()
  document.body.innerHTML = ''
})

function input(wrapper: VueWrapper, testId: string): HTMLInputElement {
  return wrapper.get<HTMLInputElement>(`[data-testid="${testId}"]`).element
}

async function tick(wrapper: VueWrapper, testId: string): Promise<void> {
  input(wrapper, testId).click()
  await wrapper.vm.$nextTick()
}

describe('the scope picker', () => {
  it('starts with everything the roles allow, the ordinary permissions drawn but disabled', () => {
    const { wrapper, selection } = mountPicker()

    expect(input(wrapper, 'control-plane-api-key-scope-all').checked).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scope-read-only').checked).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-scope-chosen').checked).toBe(false)
    for (const permission of CHOICES.permission_scope_choices) {
      expect(input(wrapper, `control-plane-api-key-scope-${permission}`).disabled).toBe(true)
    }
    // Privileged permissions are offered apart, each with what it opens, and are
    // ticked one by one beside every choice.
    expect(wrapper.find('[data-testid="control-plane-api-key-scope-users:write"]').exists()).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-privileged-scope-users:write').disabled).toBe(false)
    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes"]').text()).toContain(
      'Deactivate and reactivate accounts',
    )
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account'])
  })

  it('groups its controls for a screen reader: a legend for each list, one radio group', () => {
    const { wrapper } = mountPicker()

    expect(wrapper.get('[data-testid="control-plane-api-key-scopes"]').element.tagName).toBe('FIELDSET')
    expect(wrapper.get('[data-testid="control-plane-api-key-scopes"] legend').text()).toBe('May do')
    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes"] legend').text()).toBe(
      'Also allow (privileged)',
    )
    const radios = wrapper.findAll('input[type="radio"]')
    expect(radios).toHaveLength(3)
    expect(new Set(radios.map((radio) => radio.attributes('name'))).size).toBe(1)
    // Every radio and every checkbox sits in a label that names it.
    for (const control of wrapper.findAll('input[type="radio"], input[type="checkbox"]')) {
      expect(control.element.closest('label')?.textContent?.trim()).not.toBe('')
    }
    expect(wrapper.get('[data-testid="control-plane-api-key-scope-read-only"]').element.closest('label')!.textContent).toContain(
      'Read only',
    )
  })

  it('"Read only" ticks exactly the permissions the control plane names, and no privileged one', async () => {
    const { wrapper, selection } = mountPicker({
      selection: {
        choice: 'chosen',
        chosenPermissions: ['models:write'],
        chosenPrivilegedPermissions: ['users:write'],
      },
    })

    await tick(wrapper, 'control-plane-api-key-scope-read-only')

    expect(selection.value).toEqual({
      choice: 'read-only',
      chosenPermissions: ['alerts:read', 'metrics:read'],
      chosenPrivilegedPermissions: [],
    })
    expect(input(wrapper, 'control-plane-api-key-scope-read-only').checked).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scope-alerts:read').checked).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scope-metrics:read').checked).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scope-models:write').checked).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-privileged-scope-users:write').checked).toBe(false)
    expect(scopesOfSelection(selection.value)).toEqual(['alerts:read', 'metrics:read'])
  })

  it('keeps the read-only ticks editable: a changed tick makes it the chosen permissions', async () => {
    const { wrapper, selection } = mountPicker()
    await tick(wrapper, 'control-plane-api-key-scope-read-only')
    expect(input(wrapper, 'control-plane-api-key-scope-alerts:read').disabled).toBe(false)

    await tick(wrapper, 'control-plane-api-key-scope-alerts:read')
    expect(selection.value.choice).toBe('chosen')
    expect(input(wrapper, 'control-plane-api-key-scope-chosen').checked).toBe(true)
    expect(scopesOfSelection(selection.value)).toEqual(['metrics:read'])

    await tick(wrapper, 'control-plane-api-key-scope-models:write')
    expect(scopesOfSelection(selection.value)).toEqual(['metrics:read', 'models:write'])
  })

  it('a privileged permission ticked after "Read only" is added and makes it the chosen permissions', async () => {
    const { wrapper, selection } = mountPicker()
    await tick(wrapper, 'control-plane-api-key-scope-read-only')
    await tick(wrapper, 'control-plane-api-key-privileged-scope-users:read')

    expect(selection.value.choice).toBe('chosen')
    expect(scopesOfSelection(selection.value)).toEqual(['alerts:read', 'metrics:read', 'users:read'])
  })

  it('adds a privileged permission beside everything the roles allow, and takes it away again', async () => {
    const { wrapper, selection } = mountPicker()

    await tick(wrapper, 'control-plane-api-key-privileged-scope-users:write')
    expect(selection.value.choice).toBe('all-of-account')
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account', 'users:write'])

    await tick(wrapper, 'control-plane-api-key-privileged-scope-users:write')
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account'])
  })

  it('sends only the ticked permissions once "Only the permissions chosen below" is chosen, and keeps them when going back', async () => {
    const { wrapper, selection } = mountPicker()

    await tick(wrapper, 'control-plane-api-key-scope-chosen')
    await tick(wrapper, 'control-plane-api-key-scope-metrics:read')
    expect(scopesOfSelection(selection.value)).toEqual(['metrics:read'])

    await tick(wrapper, 'control-plane-api-key-scope-all')
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account'])
    // The tick is kept, drawn disabled, for when the person chooses again.
    expect(input(wrapper, 'control-plane-api-key-scope-metrics:read').checked).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scope-metrics:read').disabled).toBe(true)
  })

  it('filters both lists by one text and counts the ticks it hides', async () => {
    const { wrapper } = mountPicker({
      selection: {
        choice: 'chosen',
        chosenPermissions: ['alerts:read'],
        chosenPrivilegedPermissions: [],
      },
    })
    const filter = wrapper.get('[data-testid="control-plane-api-key-scope-filter"]')

    await filter.setValue('METRICS')
    expect(wrapper.find('[data-testid="control-plane-api-key-scope-metrics:read"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="control-plane-api-key-scope-alerts:read"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes-no-match"]').text()).toContain('"METRICS"')
    expect(wrapper.get('[data-testid="control-plane-api-key-scope-filter-hidden-chosen"]').text()).toContain(
      '1 ticked permission is',
    )

    // A privileged permission is found by its description too.
    await filter.setValue('roles')
    expect(wrapper.find('[data-testid="control-plane-api-key-privileged-scope-users:write"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="control-plane-api-key-scopes-no-match"]').text()).toContain('"roles"')
  })

  it('"Select all" and "Unselect all" tick and clear a whole list, each list by itself', async () => {
    const { wrapper, selection } = mountPicker({
      selection: { choice: 'chosen', chosenPermissions: [], chosenPrivilegedPermissions: [] },
    })
    // Nothing is ticked: only "Select all" has something to do.
    expect(input(wrapper, 'control-plane-api-key-scopes-select-all').disabled).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-scopes-unselect-all').disabled).toBe(true)

    await tick(wrapper, 'control-plane-api-key-scopes-select-all')
    expect(selection.value.chosenPermissions).toEqual(['alerts:read', 'metrics:read', 'models:write'])
    expect(selection.value.chosenPrivilegedPermissions).toEqual([])
    expect(input(wrapper, 'control-plane-api-key-scopes-select-all').disabled).toBe(true)

    await tick(wrapper, 'control-plane-api-key-privileged-scopes-select-all')
    expect(selection.value.chosenPrivilegedPermissions).toEqual(['users:read', 'users:write'])
    expect(scopesOfSelection(selection.value)).toEqual([
      'alerts:read', 'metrics:read', 'models:write', 'users:read', 'users:write',
    ])

    await tick(wrapper, 'control-plane-api-key-scopes-unselect-all')
    expect(selection.value.chosenPermissions).toEqual([])
    expect(selection.value.chosenPrivilegedPermissions).toEqual(['users:read', 'users:write'])

    await tick(wrapper, 'control-plane-api-key-privileged-scopes-unselect-all')
    expect(selection.value.chosenPrivilegedPermissions).toEqual([])
  })

  it('with a filter, the two buttons act on the shown permissions only and say so', async () => {
    const { wrapper, selection } = mountPicker({
      selection: { choice: 'chosen', chosenPermissions: ['models:write'], chosenPrivilegedPermissions: [] },
    })
    await wrapper.get('[data-testid="control-plane-api-key-scope-filter"]').setValue('read')

    const selectAll = wrapper.get('[data-testid="control-plane-api-key-scopes-select-all"]')
    expect(selectAll.text()).toBe('Select all shown')
    expect(selectAll.attributes('aria-label')).toBe('Select all shown permissions')
    expect(
      wrapper.get('[data-testid="control-plane-api-key-privileged-scopes-unselect-all"]').attributes('aria-label'),
    ).toBe('Unselect all shown privileged permissions')

    await tick(wrapper, 'control-plane-api-key-scopes-select-all')
    expect(selection.value.chosenPermissions).toEqual(['models:write', 'alerts:read', 'metrics:read'])
    await tick(wrapper, 'control-plane-api-key-privileged-scopes-select-all')
    expect(selection.value.chosenPrivilegedPermissions).toEqual(['users:read'])

    // The hidden tick stays when the shown ones are cleared.
    await tick(wrapper, 'control-plane-api-key-scopes-unselect-all')
    expect(selection.value.chosenPermissions).toEqual(['models:write'])
  })

  it('"Select all" after "Read only" makes it the chosen permissions, and the list buttons wait while the key may do everything', async () => {
    const { wrapper, selection } = mountPicker()
    // Everything the roles allow: the ordinary list is not sent, so its buttons are disabled.
    expect(input(wrapper, 'control-plane-api-key-scopes-select-all').disabled).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scopes-unselect-all').disabled).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-privileged-scopes-select-all').disabled).toBe(false)

    await tick(wrapper, 'control-plane-api-key-scope-read-only')
    await tick(wrapper, 'control-plane-api-key-scopes-select-all')
    expect(selection.value.choice).toBe('chosen')
    expect(selection.value.chosenPermissions).toEqual(['alerts:read', 'metrics:read', 'models:write'])
  })

  it('says so when the roles hold no privileged permission', () => {
    const { wrapper } = mountPicker({ choices: { ...CHOICES, privileged_scope_choices: [] } })

    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes-none"]').text()).toContain(
      'no privileged permission',
    )
  })

  it('shows a spinner in each list, and no absence marker, until the control plane answered', () => {
    const { wrapper } = mountPicker({ choices: null })

    for (const region of [
      'control-plane-api-key-scopes-loading',
      'control-plane-api-key-privileged-scopes-loading',
    ]) {
      const loading = wrapper.get(`[data-testid="${region}"]`)
      expect(loading.find('svg').exists()).toBe(true)
      expect(loading.find('svg').attributes('aria-label')).toBe('Loading')
      expect(loading.text()).toBe('')
    }
    expect(wrapper.find('[data-testid="control-plane-api-key-privileged-scopes-none"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="control-plane-api-key-scopes-no-match"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('N/A')
    // "Read only" cannot tick a list that has not arrived.
    expect(input(wrapper, 'control-plane-api-key-scope-read-only').disabled).toBe(true)
  })

  it('shows the absence marker with the reason when the read failed', () => {
    const { wrapper } = mountPicker({ choices: null, choicesFailed: true })

    const notAnswered = wrapper.get('[data-testid="control-plane-api-key-scopes-not-answered"]')
    expect(notAnswered.text()).toBe('N/A')
    expect(notAnswered.attributes('title')).toContain('did not answer')
    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes-not-answered"]').text()).toBe('N/A')
    expect(wrapper.find('[data-testid="control-plane-api-key-scopes-loading"]').exists()).toBe(false)
  })

  it('draws every control disabled when the parent says so', () => {
    const { wrapper } = mountPicker({
      disabled: true,
      selection: { choice: 'chosen', chosenPermissions: [], chosenPrivilegedPermissions: [] },
    })

    for (const control of wrapper.findAll('input')) {
      expect((control.element as HTMLInputElement).disabled, control.attributes('data-testid')).toBe(true)
    }
  })
})
