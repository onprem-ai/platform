import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import axios from 'axios'
import ApiGatewayRetrySettingsCard from '@/components/ApiGatewayRetrySettingsCard.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const PATH = '/api/config/api-gateway-retries'
// Deliberately not the real defaults: the card shows what the answer says.
const UNSET = {
  api_gateway_retries_enabled: null,
  api_gateway_retry_max_attempts: null,
  api_gateway_retry_backoff_milliseconds: null,
  default_api_gateway_retries_enabled: true,
  default_api_gateway_retry_max_attempts: 3,
  maximum_api_gateway_retry_max_attempts: 7,
  default_api_gateway_retry_backoff_milliseconds: 11,
  maximum_api_gateway_retry_backoff_milliseconds: 4999,
  api_gateway_retries_enabled_read_by_api_gateway: true,
  api_gateway_retry_max_attempts_read_by_api_gateway: 3,
  api_gateway_retry_backoff_milliseconds_read_by_api_gateway: 11,
}
const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountCard() {
  return mount(ApiGatewayRetrySettingsCard, {
    attachTo: document.body,
    global: {
      stubs: {
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span><slot /></span>' },
      },
    },
  })
}

beforeEach(() => {
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: UNSET })
  vi.mocked(axios.put).mockReset().mockResolvedValue({ data: UNSET })
})
afterEach(() => {
  document.body.innerHTML = ''
})

describe('ApiGatewayRetrySettingsCard', () => {
  it('shows a spinner and no value until the control plane answered', () => {
    vi.mocked(axios.get).mockReturnValue(new Promise(() => {}))
    const wrapper = mountCard()
    expect(wrapper.find('[data-testid="api-gateway-retries-loading"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="api-gateway-retries-in-effect"]').text()).not.toContain('N/A')
    expect(wrapper.get('[data-testid="save-api-gateway-retries"]').attributes('disabled')).toBeDefined()
    expect(wrapper.text()).not.toContain('Loading')
  })

  it('shows the defaults as placeholders and what the gateway reads', async () => {
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="api-gateway-retry-max-attempts"]').attributes('placeholder')).toBe('3')
    expect(wrapper.get('[data-testid="api-gateway-retry-backoff-milliseconds"]').attributes('placeholder')).toBe('11')
    expect(wrapper.get('[data-testid="api-gateway-retries-in-effect"]').text()).toContain('on, 3 attempt(s) in total, 11 ms')
  })

  it('saves every field, empty numbers as null', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="api-gateway-retries-enabled"]').setValue(false)
    await wrapper.get('[data-testid="api-gateway-retry-max-attempts"]').setValue('4')
    await wrapper.get('[data-testid="save-api-gateway-retries"]').trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalledWith(PATH, {
      api_gateway_retries_enabled: false,
      api_gateway_retry_max_attempts: 4,
      api_gateway_retry_backoff_milliseconds: null,
    })
  })

  it('keeps saving disabled with its reason when the settings could not be read', async () => {
    vi.mocked(axios.get).mockRejectedValue(new Error('network down'))
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="save-api-gateway-retries"]').attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="api-gateway-retries-save-disabled-reason"]').exists()).toBe(true)
  })
})
