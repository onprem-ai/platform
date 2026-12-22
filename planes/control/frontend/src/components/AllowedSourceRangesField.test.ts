import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h, ref } from 'vue'

import AllowedSourceRangesField from '@/components/AllowedSourceRangesField.vue'
import { allowedSourceRangesOfText } from '@/utils/controlPlaneApiKeyForm'

// The "Allowed IPs" field the create dialog and the agent access confirm page share.
// It holds the text the person types and checks nothing; the person's own address is
// the control plane's answer.

interface FieldOptions {
  text?: string
  requestSourceAddress?: string | null
  requestSourceAddressAnswered?: boolean
  disabled?: boolean
  additionalExplanation?: string
}

const mounted: VueWrapper[] = []

afterEach(() => {
  for (const wrapper of mounted.splice(0)) wrapper.unmount()
  document.body.innerHTML = ''
})

/** The field in a parent that holds its text, as both pages do. */
function mountField(options: FieldOptions = {}) {
  const text = ref(options.text ?? '')
  const requestSourceAddress =
    options.requestSourceAddress === undefined ? '203.0.113.7' : options.requestSourceAddress
  const Parent = defineComponent({
    setup() {
      return () =>
        h(AllowedSourceRangesField, {
          modelValue: text.value,
          'onUpdate:modelValue': (next: string) => {
            text.value = next
          },
          requestSourceAddress,
          requestSourceAddressAnswered: options.requestSourceAddressAnswered ?? true,
          disabled: options.disabled ?? false,
          ...(options.additionalExplanation === undefined
            ? {}
            : { additionalExplanation: options.additionalExplanation }),
        })
    },
  })
  // Attached to the document, so the info icon's explanation can open.
  const wrapper = mount(Parent, { attachTo: document.body })
  mounted.push(wrapper)
  return { wrapper, text }
}

const FIELD = '[data-testid="control-plane-api-key-allowed-source-ranges"]'
const USE_OWN_ADDRESS = '[data-testid="control-plane-api-key-use-own-address"]'
const REMOVE_LIMIT = '[data-testid="control-plane-api-key-remove-address-limit"]'
const INFO = '[data-testid="control-plane-api-key-allowed-source-ranges-info"]'
const MEANING = '[data-testid="control-plane-api-key-allowed-source-ranges-meaning"]'

describe('the Allowed IPs field', () => {
  it('is named by its label and described by the one line under it, its meaning', () => {
    const { wrapper } = mountField()

    const field = wrapper.get(FIELD)
    expect(field.element.tagName).toBe('TEXTAREA')
    const id = field.attributes('id')!
    expect(wrapper.get(`label[for="${id}"]`).text()).toBe('Allowed IPs:')
    const describedBy = field.attributes('aria-describedby')!.split(' ')
    expect(describedBy).toHaveLength(1)
    expect(wrapper.get(`[id="${describedBy[0]}"]`).element).toBe(wrapper.get(MEANING).element)
  })

  it('keeps how to fill it in one click away, on an info icon beside the label', async () => {
    const { wrapper } = mountField({
      additionalExplanation: '___probe___ a rule of the form about this field.',
    })
    const SENTENCES = [
      'Network addresses or ranges, one per line or separated by commas.',
      'A request from any other address is refused.',
      'Empty: it works from any address.',
      '___probe___ a rule of the form about this field.',
    ]
    for (const sentence of SENTENCES) expect(wrapper.text()).not.toContain(sentence)

    const icon = wrapper.get(INFO)
    expect(icon.element.tagName).toBe('BUTTON')
    expect(icon.attributes('aria-label')).toBe('About Allowed IPs')
    await icon.trigger('click')
    await vi.waitFor(() => {
      for (const sentence of SENTENCES) expect(document.body.textContent).toContain(sentence)
    })
  })

  it('draws the info icon also when the field is disabled', () => {
    const { wrapper } = mountField({ disabled: true })

    expect(wrapper.get(INFO).attributes('disabled')).toBeUndefined()
  })

  it('says in words what the text means: no limit when empty, limited otherwise', async () => {
    const { wrapper, text } = mountField()
    expect(wrapper.get(MEANING).text()).toBe('No limit: works from any address.')

    await wrapper.get(FIELD).setValue('10.20.0.0/16')
    await flushPromises()
    expect(text.value).toBe('10.20.0.0/16')
    expect(wrapper.get(MEANING).text()).toBe('Limited: works only from the addresses above.')
  })

  it('fills in the address the control plane answered, and removes the limit', async () => {
    const { wrapper, text } = mountField()

    expect(wrapper.get('[data-testid="control-plane-api-key-own-address"]').text()).toBe('203.0.113.7')
    await wrapper.get(USE_OWN_ADDRESS).trigger('click')
    await flushPromises()
    expect(text.value).toBe('203.0.113.7')
    expect((wrapper.get(FIELD).element as HTMLTextAreaElement).value).toBe('203.0.113.7')

    await wrapper.get(REMOVE_LIMIT).trigger('click')
    await flushPromises()
    expect(text.value).toBe('')
    expect((wrapper.get(FIELD).element as HTMLTextAreaElement).value).toBe('')
  })

  it('draws the own-address control disabled with a spinner until the control plane answered', () => {
    const { wrapper } = mountField({ requestSourceAddress: null, requestSourceAddressAnswered: false })

    const button = wrapper.get(USE_OWN_ADDRESS)
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.find('svg').exists()).toBe(true)
    // Loading is not an answer: no reason is given yet.
    expect(wrapper.find('[data-testid="control-plane-api-key-own-address-not-known"]').exists()).toBe(false)
  })

  it('keeps the own-address control drawn, disabled with the reason, when the control plane cannot tell', () => {
    const { wrapper } = mountField({ requestSourceAddress: null })

    const button = wrapper.get(USE_OWN_ADDRESS)
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.find('svg').exists()).toBe(false)
    expect(
      wrapper.get('[data-testid="control-plane-api-key-own-address-not-known"]').attributes('aria-label'),
    ).toContain('could not tell')
  })

  it('draws every control disabled when the parent says so', () => {
    const { wrapper } = mountField({ disabled: true, text: '203.0.113.7' })

    expect(wrapper.get(FIELD).attributes('disabled')).toBeDefined()
    expect(wrapper.get(USE_OWN_ADDRESS).attributes('disabled')).toBeDefined()
    expect(wrapper.get(REMOVE_LIMIT).attributes('disabled')).toBeDefined()
  })
})

describe('the request value of a Allowed IPs text', () => {
  it('is null for an empty text: any address', () => {
    expect(allowedSourceRangesOfText('')).toBeNull()
    expect(allowedSourceRangesOfText('  \n , \n')).toBeNull()
  })

  it('takes one entry per line or separated by commas, as typed', () => {
    expect(allowedSourceRangesOfText('203.0.113.7')).toEqual(['203.0.113.7'])
    expect(allowedSourceRangesOfText('203.0.113.7, 2001:db8::7\n10.20.0.0/16\n')).toEqual([
      '203.0.113.7',
      '2001:db8::7',
      '10.20.0.0/16',
    ])
  })

  it('checks nothing: an entry the control plane will refuse is sent as typed', () => {
    expect(allowedSourceRangesOfText('0.0.0.0/0, not-an-address')).toEqual(['0.0.0.0/0', 'not-an-address'])
  })
})
