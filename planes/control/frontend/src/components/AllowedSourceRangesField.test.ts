import { describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent, h, ref } from 'vue'

import AllowedSourceRangesField from '@/components/AllowedSourceRangesField.vue'
import { allowedSourceRangesOfText } from '@/utils/controlPlaneApiKeyForm'

// The "Works from" field the create dialog and the agent access confirm page share.
// It holds the text the person types and checks nothing; the person's own address is
// the control plane's answer.

interface FieldOptions {
  text?: string
  requestSourceAddress?: string | null
  requestSourceAddressAnswered?: boolean
  disabled?: boolean
}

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
        })
    },
  })
  return { wrapper: mount(Parent), text }
}

const FIELD = '[data-testid="control-plane-api-key-allowed-source-ranges"]'
const USE_OWN_ADDRESS = '[data-testid="control-plane-api-key-use-own-address"]'
const REMOVE_LIMIT = '[data-testid="control-plane-api-key-remove-address-limit"]'
const MEANING = '[data-testid="control-plane-api-key-allowed-source-ranges-meaning"]'

describe('the Works from field', () => {
  it('is named by its label and described by its help and its meaning', () => {
    const { wrapper } = mountField()

    const field = wrapper.get(FIELD)
    expect(field.element.tagName).toBe('TEXTAREA')
    const id = field.attributes('id')!
    expect(wrapper.get(`label[for="${id}"]`).text()).toBe('Works from')
    const describedBy = field.attributes('aria-describedby')!.split(' ')
    expect(describedBy).toHaveLength(2)
    expect(wrapper.get(`[id="${describedBy[0]}"]`).text()).toContain('one per line or separated by commas')
    expect(wrapper.get(`[id="${describedBy[0]}"]`).text()).toContain('Empty: the key works from any address.')
    expect(wrapper.get(`[id="${describedBy[1]}"]`).element).toBe(wrapper.get(MEANING).element)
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

describe('the request value of a Works from text', () => {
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
