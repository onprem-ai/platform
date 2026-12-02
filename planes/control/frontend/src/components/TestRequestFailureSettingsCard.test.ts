import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import axios from 'axios'
import TestRequestFailureSettingsCard from '@/components/TestRequestFailureSettingsCard.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const PATH = '/api/config/test-request-failures'

// Deliberately not the control plane's real defaults: the card must show what the
// answer says, never a number of its own.
const EMPTY_SETTINGS = {
  smoke_test_failure_retention_days: null,
  smoke_test_failure_error_message_max_characters: null,
  smoke_test_failure_max_count: null,
  smoke_test_failure_max_count_per_routing_model: null,
  default_retention_days: 31,
  default_error_message_max_characters: 10001,
  default_max_count: 1001,
  default_max_count_per_routing_model: 101,
}

const FIELDS = {
  retentionDays: '[data-testid="test-request-failure-retention-days"]',
  errorMessageMaxCharacters: '[data-testid="test-request-failure-error-message-max-characters"]',
  maxCount: '[data-testid="test-request-failure-max-count"]',
  maxCountPerRoutingModel: '[data-testid="test-request-failure-max-count-per-routing-model"]',
}
const SAVE = '[data-testid="save-test-request-failure-settings"]'
const ERROR = '[data-testid="test-request-failure-settings-error"]'

function mountCard() {
  return mount(TestRequestFailureSettingsCard, { attachTo: document.body })
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

beforeEach(() => {
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: EMPTY_SETTINGS })
  vi.mocked(axios.put).mockReset().mockResolvedValue({ data: EMPTY_SETTINGS })
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('TestRequestFailureSettingsCard', () => {
  it('names what the limits are for, in operator words', async () => {
    const wrapper = mountCard()
    await settle()
    expect(wrapper.text()).toContain('Test request failures')
    expect(wrapper.text()).toContain(
      'The status page keeps the error message of every failed test request, within these limits.',
    )
    expect(wrapper.text().toLowerCase()).not.toContain('smoke')
  })

  it('loads the settings and shows the control plane defaults as placeholders, not as values', async () => {
    const wrapper = mountCard()
    await settle()
    expect(axios.get).toHaveBeenCalledWith(PATH)
    const expected = {
      retentionDays: '31',
      errorMessageMaxCharacters: '10001',
      maxCount: '1001',
      maxCountPerRoutingModel: '101',
    }
    for (const [field, placeholder] of Object.entries(expected)) {
      const input = wrapper.get(FIELDS[field as keyof typeof FIELDS])
      expect(input.attributes('placeholder')).toBe(placeholder)
      expect((input.element as HTMLInputElement).value).toBe('')
    }
  })

  it('shows the stored values', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: {
        ...EMPTY_SETTINGS,
        smoke_test_failure_retention_days: 7,
        smoke_test_failure_max_count_per_routing_model: 20,
      },
    })
    const wrapper = mountCard()
    await settle()
    expect((wrapper.get(FIELDS.retentionDays).element as HTMLInputElement).value).toBe('7')
    expect(
      (wrapper.get(FIELDS.maxCountPerRoutingModel).element as HTMLInputElement).value,
    ).toBe('20')
    expect((wrapper.get(FIELDS.maxCount).element as HTMLInputElement).value).toBe('')
  })

  it('saves what the operator typed, and null for every empty field', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get(FIELDS.retentionDays).setValue('14')
    await wrapper.get(FIELDS.maxCount).setValue('500')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalledWith(PATH, {
      smoke_test_failure_retention_days: 14,
      smoke_test_failure_error_message_max_characters: null,
      smoke_test_failure_max_count: 500,
      smoke_test_failure_max_count_per_routing_model: null,
    })
  })

  it('sends null for a field the operator emptied, so the default comes back', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: { ...EMPTY_SETTINGS, smoke_test_failure_error_message_max_characters: 2000 },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get(FIELDS.errorMessageMaxCharacters).setValue('')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(vi.mocked(axios.put).mock.calls[0][1]).toMatchObject({
      smoke_test_failure_error_message_max_characters: null,
    })
  })

  it('shows what the control plane stored after a save', async () => {
    vi.mocked(axios.put).mockResolvedValue({
      data: { ...EMPTY_SETTINGS, smoke_test_failure_max_count: 750 },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get(FIELDS.maxCount).setValue('750')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect((wrapper.get(FIELDS.maxCount).element as HTMLInputElement).value).toBe('750')
  })

  it('refuses a value that is not a whole number, and says why', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get(FIELDS.retentionDays).setValue('2.5')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(axios.put).not.toHaveBeenCalled()
    expect(wrapper.get(ERROR).text()).toBe(
      'Each limit must be a whole number, or empty for the default.',
    )
  })

  it('leaves the range check to the control plane and renders its sentence inline', async () => {
    const sentence =
      'The number of test request failures kept per model (60) cannot be larger than the '
      + 'number kept in total (50). Under Configuration → Diagnostics → Test request failures, lower the '
      + 'per-model number or raise the total, then save again.'
    vi.mocked(axios.put).mockRejectedValue({
      response: { status: 422, data: { detail: sentence } },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get(FIELDS.maxCount).setValue('50')
    await wrapper.get(FIELDS.maxCountPerRoutingModel).setValue('60')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalled()
    expect(wrapper.get(ERROR).text()).toBe(sentence)
  })

  it('renders a field validation refusal as its sentence', async () => {
    vi.mocked(axios.put).mockRejectedValue({
      response: {
        status: 422,
        data: {
          detail: [
            {
              loc: ['body', 'smoke_test_failure_error_message_max_characters'],
              msg: 'Value error, The longest error message kept must be from 500 to 100000 characters',
              type: 'value_error',
            },
          ],
        },
      },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(wrapper.get(ERROR).text()).toContain('from 500 to 100000 characters')
  })

  it('disables Save and explains why when the settings failed to load, without discarding the reason', async () => {
    const detail = 'The control plane database is not reachable; retry in a minute'
    vi.mocked(axios.get).mockRejectedValue({
      response: { status: 503, data: { detail } },
    })
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get(ERROR).text()).toBe(detail)
    const saveButton = wrapper.get(SAVE)
    expect(saveButton.attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="test-request-failure-settings-blocked"]').text()).toContain(
      'could not be loaded, so saving is disabled to avoid overwriting them',
    )
    await saveButton.trigger('click')
    await settle()
    expect(axios.put).not.toHaveBeenCalled()
  })
})
