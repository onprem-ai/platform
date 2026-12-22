import { afterEach, describe, expect, it, vi } from 'vitest'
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
// holds the choice and the ticks and computes no permission of its own. The filter and
// the two lists sit in a part that is closed until it is opened.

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

const ALL_ORDINARY = ['alerts:read', 'metrics:read', 'models:write']
const ALL_PRIVILEGED = ['users:read', 'users:write']

function byTestId(wrapper: VueWrapper, testId: string) {
  return wrapper.get(`[data-testid="${testId}"]`)
}

/** Whether the part with the filter and the lists is open: its own element is hidden
 * while it is closed, and the button says which it is. */
function permissionsAreOpen(wrapper: VueWrapper): boolean {
  const toggle = byTestId(wrapper, 'control-plane-api-key-scope-permissions-toggle')
  const region = byTestId(wrapper, 'control-plane-api-key-scope-permissions')
  const hidden = (region.element as HTMLElement).style.display === 'none'
  expect(toggle.attributes('aria-expanded')).toBe(hidden ? 'false' : 'true')
  return !hidden
}

async function openPermissions(wrapper: VueWrapper): Promise<void> {
  if (!permissionsAreOpen(wrapper)) {
    await tick(wrapper, 'control-plane-api-key-scope-permissions-toggle')
  }
}

/** The ticked boxes of both lists, as drawn. */
function drawnTicks(wrapper: VueWrapper): { ordinary: string[]; privileged: string[] } {
  return {
    ordinary: ALL_ORDINARY.filter(
      (permission) => input(wrapper, `control-plane-api-key-scope-${permission}`).checked,
    ),
    privileged: ALL_PRIVILEGED.filter(
      (permission) => input(wrapper, `control-plane-api-key-privileged-scope-${permission}`).checked,
    ),
  }
}

function summary(wrapper: VueWrapper): string {
  return byTestId(wrapper, 'control-plane-api-key-scope-summary').text().replace(/\s+/g, ' ')
}

describe('the scope picker', () => {
  it('starts with the same scope as the account without privileged permissions', () => {
    const { wrapper, selection } = mountPicker()

    expect(input(wrapper, 'control-plane-api-key-scope-same-as-user').checked).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-scope-all').checked).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scope-read-only').checked).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-scope-chosen').checked).toBe(false)
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account'])
    // The ticks show it, though the selection was made before the lists arrived.
    expect(drawnTicks(wrapper)).toEqual({ ordinary: ALL_ORDINARY, privileged: [] })
    expect(summary(wrapper)).toBe('3 of 3 permissions, 0 of 2 privileged')
  })

  it('offers the four choices in order, as one radio group with a legend', () => {
    const { wrapper } = mountPicker()

    const group = byTestId(wrapper, 'control-plane-api-key-scope-choices')
    expect(group.element.tagName).toBe('FIELDSET')
    expect(group.get('legend').text()).toBe('Permission scope:')
    const radios = group.findAll('input[type="radio"]')
    expect(radios.map((radio) => radio.attributes('value'))).toEqual([
      'same-as-user', 'all-of-account', 'read-only', 'chosen',
    ])
    expect(new Set(radios.map((radio) => radio.attributes('name'))).size).toBe(1)
    // The labels alone: no help line under any choice.
    const labels = radios.map((radio) => radio.element.closest('label')!.textContent!.replace(/\s+/g, ' ').trim())
    expect(labels).toEqual([
      'Same scope as you',
      'Same scope as you, without privileged permissions',
      'Read only',
      'Custom scope',
    ])
  })

  it('keeps every explanation one click away, on an info icon named by what it explains', async () => {
    const { wrapper } = mountPicker()
    const EXPLANATIONS: [string, string, string[]][] = [
      [
        'control-plane-api-key-scope-choices-info',
        'About Permission scope',
        [
          'Same scope as you: everything your roles allow, and the privileged permissions you hold (creating keys, showing stored secrets, managing accounts).',
          'Same scope as you, without privileged permissions: everything your roles allow, nothing privileged.',
          'Read only: every permission that only reads, nothing privileged.',
          'Custom scope: only the permissions you tick under Show permissions.',
          'A key never does more than your roles allow.',
        ],
      ],
      [
        'control-plane-api-key-scopes-info',
        'About Permissions',
        ['A key for a program that only reads is safer with only the reads it needs.'],
      ],
      [
        'control-plane-api-key-privileged-scopes-info',
        'About Privileged permissions',
        ['A key that leaks with them can create keys, show stored secrets or change accounts'],
      ],
    ]
    // None of it is drawn in the picker itself.
    for (const [, , sentences] of EXPLANATIONS) {
      for (const sentence of sentences) expect(wrapper.text()).not.toContain(sentence)
    }

    for (const [testId, name, sentences] of EXPLANATIONS) {
      const icon = byTestId(wrapper, testId)
      expect(icon.element.tagName).toBe('BUTTON')
      expect(icon.attributes('aria-label')).toBe(name)
      await icon.trigger('click')
      await vi.waitFor(() => {
        for (const sentence of sentences) expect(document.body.textContent).toContain(sentence)
      })
    }
  })

  it('groups each list for a screen reader and names every box', async () => {
    const { wrapper } = mountPicker()
    await openPermissions(wrapper)

    expect(byTestId(wrapper, 'control-plane-api-key-scopes').element.tagName).toBe('FIELDSET')
    expect(wrapper.get('[data-testid="control-plane-api-key-scopes"] legend').text()).toBe('Permissions')
    expect(byTestId(wrapper, 'control-plane-api-key-privileged-scopes').element.tagName).toBe('FIELDSET')
    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes"] legend').text()).toBe(
      'Privileged permissions',
    )
    for (const control of wrapper.findAll('input[type="radio"], input[type="checkbox"]')) {
      expect(control.element.closest('label')?.textContent?.trim()).not.toBe('')
    }
    // Privileged permissions are offered apart, each with what it opens.
    expect(wrapper.find('[data-testid="control-plane-api-key-scope-users:write"]').exists()).toBe(false)
    expect(byTestId(wrapper, 'control-plane-api-key-privileged-scopes').text()).toContain(
      'Deactivate and reactivate accounts',
    )
  })

  it('keeps the permissions closed at first, and the button opens and closes them', async () => {
    const { wrapper } = mountPicker()
    const toggle = byTestId(wrapper, 'control-plane-api-key-scope-permissions-toggle')

    expect(permissionsAreOpen(wrapper)).toBe(false)
    expect(toggle.element.tagName).toBe('BUTTON')
    expect(toggle.text()).toBe('Show permissions')
    expect(toggle.attributes('aria-controls')).toBe(
      byTestId(wrapper, 'control-plane-api-key-scope-permissions').attributes('id'),
    )
    // The summary is drawn while they are closed.
    expect(summary(wrapper)).toBe('3 of 3 permissions, 0 of 2 privileged')

    await tick(wrapper, 'control-plane-api-key-scope-permissions-toggle')
    expect(permissionsAreOpen(wrapper)).toBe(true)
    expect(toggle.text()).toBe('Hide permissions')

    await tick(wrapper, 'control-plane-api-key-scope-permissions-toggle')
    expect(permissionsAreOpen(wrapper)).toBe(false)
  })

  it('"Custom scope" opens the permissions and keeps the ticks that were shown', async () => {
    const { wrapper, selection } = mountPicker()

    await tick(wrapper, 'control-plane-api-key-scope-chosen')

    expect(permissionsAreOpen(wrapper)).toBe(true)
    expect(selection.value).toEqual({
      choice: 'chosen',
      chosenPermissions: ALL_ORDINARY,
      chosenPrivilegedPermissions: [],
    })
    expect(drawnTicks(wrapper)).toEqual({ ordinary: ALL_ORDINARY, privileged: [] })
    expect(scopesOfSelection(selection.value)).toEqual(ALL_ORDINARY)
  })

  it('draws the permissions open for a selection that starts as "Custom scope"', () => {
    const { wrapper } = mountPicker({
      selection: { choice: 'chosen', chosenPermissions: ['metrics:read'], chosenPrivilegedPermissions: [] },
    })

    expect(permissionsAreOpen(wrapper)).toBe(true)
    expect(drawnTicks(wrapper)).toEqual({ ordinary: ['metrics:read'], privileged: [] })
  })

  it('"Same scope as you" ticks every box of both lists and sends every privileged permission', async () => {
    const { wrapper, selection } = mountPicker()

    await tick(wrapper, 'control-plane-api-key-scope-same-as-user')

    expect(input(wrapper, 'control-plane-api-key-scope-same-as-user').checked).toBe(true)
    expect(drawnTicks(wrapper)).toEqual({ ordinary: ALL_ORDINARY, privileged: ALL_PRIVILEGED })
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account', 'users:read', 'users:write'])
    expect(summary(wrapper)).toBe('3 of 3 permissions, 2 of 2 privileged')
    // A preset does not open the permissions.
    expect(permissionsAreOpen(wrapper)).toBe(false)
  })

  it('going back to "without privileged permissions" clears the privileged ticks', async () => {
    const { wrapper, selection } = mountPicker()
    await tick(wrapper, 'control-plane-api-key-scope-same-as-user')

    await tick(wrapper, 'control-plane-api-key-scope-all')

    expect(drawnTicks(wrapper)).toEqual({ ordinary: ALL_ORDINARY, privileged: [] })
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account'])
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
    expect(drawnTicks(wrapper)).toEqual({ ordinary: ['alerts:read', 'metrics:read'], privileged: [] })
    expect(scopesOfSelection(selection.value)).toEqual(['alerts:read', 'metrics:read'])
    expect(summary(wrapper)).toBe('2 of 3 permissions, 0 of 2 privileged')
  })

  it('a tick removed under "without privileged permissions" makes it custom with all the others', async () => {
    const { wrapper, selection } = mountPicker()
    await openPermissions(wrapper)
    expect(input(wrapper, 'control-plane-api-key-scope-metrics:read').disabled).toBe(false)

    await tick(wrapper, 'control-plane-api-key-scope-metrics:read')

    expect(selection.value.choice).toBe('chosen')
    expect(input(wrapper, 'control-plane-api-key-scope-chosen').checked).toBe(true)
    expect(scopesOfSelection(selection.value)).toEqual(['alerts:read', 'models:write'])
    expect(drawnTicks(wrapper)).toEqual({ ordinary: ['alerts:read', 'models:write'], privileged: [] })
  })

  it('a privileged tick added under "without privileged permissions" makes it custom with every ordinary one', async () => {
    const { wrapper, selection } = mountPicker()
    await openPermissions(wrapper)

    await tick(wrapper, 'control-plane-api-key-privileged-scope-users:write')

    expect(selection.value.choice).toBe('chosen')
    expect(scopesOfSelection(selection.value)).toEqual([...ALL_ORDINARY, 'users:write'])
  })

  it('a tick removed under "Same scope as you" makes it custom with everything else', async () => {
    const { wrapper, selection } = mountPicker()
    await tick(wrapper, 'control-plane-api-key-scope-same-as-user')
    await openPermissions(wrapper)

    await tick(wrapper, 'control-plane-api-key-privileged-scope-users:read')

    expect(selection.value.choice).toBe('chosen')
    expect(scopesOfSelection(selection.value)).toEqual([...ALL_ORDINARY, 'users:write'])
    expect(drawnTicks(wrapper)).toEqual({ ordinary: ALL_ORDINARY, privileged: ['users:write'] })
  })

  it('a changed tick under "Read only" makes it custom, starting from the read-only ticks', async () => {
    const { wrapper, selection } = mountPicker()
    await tick(wrapper, 'control-plane-api-key-scope-read-only')
    await openPermissions(wrapper)

    await tick(wrapper, 'control-plane-api-key-scope-alerts:read')
    expect(selection.value.choice).toBe('chosen')
    expect(scopesOfSelection(selection.value)).toEqual(['metrics:read'])

    await tick(wrapper, 'control-plane-api-key-scope-models:write')
    await tick(wrapper, 'control-plane-api-key-privileged-scope-users:read')
    expect(scopesOfSelection(selection.value)).toEqual(['metrics:read', 'models:write', 'users:read'])
  })

  it('"Select all" and "Unselect all" under a preset make it custom from the ticks shown', async () => {
    const { wrapper, selection } = mountPicker()
    await openPermissions(wrapper)
    // Every ordinary permission is ticked, no privileged one.
    expect(input(wrapper, 'control-plane-api-key-scopes-select-all').disabled).toBe(true)
    expect(input(wrapper, 'control-plane-api-key-scopes-unselect-all').disabled).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-privileged-scopes-select-all').disabled).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-privileged-scopes-unselect-all').disabled).toBe(true)

    await tick(wrapper, 'control-plane-api-key-privileged-scopes-select-all')
    expect(selection.value).toEqual({
      choice: 'chosen',
      chosenPermissions: ALL_ORDINARY,
      chosenPrivilegedPermissions: ALL_PRIVILEGED,
    })

    await tick(wrapper, 'control-plane-api-key-scope-read-only')
    await tick(wrapper, 'control-plane-api-key-scopes-select-all')
    expect(selection.value.choice).toBe('chosen')
    expect(selection.value.chosenPermissions).toEqual(ALL_ORDINARY)
    expect(selection.value.chosenPrivilegedPermissions).toEqual([])
  })

  it('"Select all" and "Unselect all" tick and clear a whole list, each list by itself', async () => {
    const { wrapper, selection } = mountPicker({
      selection: { choice: 'chosen', chosenPermissions: [], chosenPrivilegedPermissions: [] },
    })
    // Nothing is ticked: only "Select all" has something to do.
    expect(input(wrapper, 'control-plane-api-key-scopes-select-all').disabled).toBe(false)
    expect(input(wrapper, 'control-plane-api-key-scopes-unselect-all').disabled).toBe(true)

    await tick(wrapper, 'control-plane-api-key-scopes-select-all')
    expect(selection.value.chosenPermissions).toEqual(ALL_ORDINARY)
    expect(selection.value.chosenPrivilegedPermissions).toEqual([])
    expect(input(wrapper, 'control-plane-api-key-scopes-select-all').disabled).toBe(true)

    await tick(wrapper, 'control-plane-api-key-privileged-scopes-select-all')
    expect(selection.value.chosenPrivilegedPermissions).toEqual(ALL_PRIVILEGED)
    expect(scopesOfSelection(selection.value)).toEqual([...ALL_ORDINARY, ...ALL_PRIVILEGED])
    expect(summary(wrapper)).toBe('3 of 3 permissions, 2 of 2 privileged')

    await tick(wrapper, 'control-plane-api-key-scopes-unselect-all')
    expect(selection.value.chosenPermissions).toEqual([])
    expect(selection.value.chosenPrivilegedPermissions).toEqual(ALL_PRIVILEGED)

    await tick(wrapper, 'control-plane-api-key-privileged-scopes-unselect-all')
    expect(selection.value.chosenPrivilegedPermissions).toEqual([])
    expect(summary(wrapper)).toBe('0 of 3 permissions, 0 of 2 privileged')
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
    // The summary counts every tick, also the hidden one.
    expect(summary(wrapper)).toBe('1 of 3 permissions, 0 of 2 privileged')

    // A privileged permission is found by its description too.
    await filter.setValue('roles')
    expect(wrapper.find('[data-testid="control-plane-api-key-privileged-scope-users:write"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="control-plane-api-key-scopes-no-match"]').text()).toContain('"roles"')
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

  it('says so when the roles hold no privileged permission', () => {
    const { wrapper } = mountPicker({ choices: { ...CHOICES, privileged_scope_choices: [] } })

    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes-none"]').text()).toContain(
      'no privileged permission',
    )
    expect(summary(wrapper)).toBe('3 of 3 permissions, 0 of 0 privileged')
  })

  it('shows a spinner in the summary and in each list, and no absence marker, until the control plane answered', () => {
    const { wrapper, selection } = mountPicker({ choices: null })

    for (const region of [
      'control-plane-api-key-scope-summary',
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
    // The default needs no list; the three choices that read the lists wait for them.
    expect(input(wrapper, 'control-plane-api-key-scope-all').disabled).toBe(false)
    expect(scopesOfSelection(selection.value)).toEqual(['all-of-account'])
    for (const choice of ['same-as-user', 'read-only', 'chosen']) {
      expect(input(wrapper, `control-plane-api-key-scope-${choice}`).disabled, choice).toBe(true)
    }
  })

  it('shows the absence marker with the reason when the read failed', () => {
    const { wrapper } = mountPicker({ choices: null, choicesFailed: true })

    const notAnswered = wrapper.get('[data-testid="control-plane-api-key-scopes-not-answered"]')
    expect(notAnswered.text()).toBe('N/A')
    expect(notAnswered.attributes('title')).toContain('did not answer')
    expect(wrapper.get('[data-testid="control-plane-api-key-privileged-scopes-not-answered"]').text()).toBe('N/A')
    expect(wrapper.find('[data-testid="control-plane-api-key-scopes-loading"]').exists()).toBe(false)
    const summaryLine = byTestId(wrapper, 'control-plane-api-key-scope-summary')
    expect(summaryLine.text()).toBe('N/A')
    expect(summaryLine.find('svg').exists()).toBe(false)
    expect(summaryLine.get('span').attributes('title')).toContain('did not answer')
  })

  it('draws every choice, box, list button and the filter disabled when the parent says so', () => {
    const { wrapper } = mountPicker({
      disabled: true,
      selection: { choice: 'chosen', chosenPermissions: [], chosenPrivilegedPermissions: [] },
    })

    for (const control of wrapper.findAll('input')) {
      expect((control.element as HTMLInputElement).disabled, control.attributes('data-testid')).toBe(true)
    }
    // The explanations stay reachable.
    expect(input(wrapper, 'control-plane-api-key-scope-choices-info').disabled).toBe(false)
    for (const button of [
      'control-plane-api-key-scopes-select-all',
      'control-plane-api-key-scopes-unselect-all',
      'control-plane-api-key-privileged-scopes-select-all',
      'control-plane-api-key-privileged-scopes-unselect-all',
    ]) {
      expect(input(wrapper, button).disabled, button).toBe(true)
    }
    // Looking stays possible.
    expect(input(wrapper, 'control-plane-api-key-scope-permissions-toggle').disabled).toBe(false)
  })
})
