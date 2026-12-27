import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import ApiAddressesCard from '@/components/ApiAddressesCard.vue'
import { resetApiGatewayEndpointsForTests } from '@/composables/useApiGatewayEndpoints'
import { copyToClipboard } from '@/utils/clipboard'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))
vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn(() => Promise.resolve()) }))

const FIRST = '4cbf4a5d-0000-4000-8000-000000000001'
const SECOND = '4cbf4a5d-0000-4000-8000-000000000002'
const NO_LAN_REASON = 'This machine has no network address that other machines can reach.'

const ANSWER = {
  control_plane_machines: [
    {
      control_plane_node_id: FIRST,
      hostname: 'cp-1',
      api_url: 'https://ai.example.com',
      lan_api_urls: ['https://192.168.0.245', 'https://10.0.0.245'],
      lan_api_urls_unavailable_reason: null,
      plain_http_api_urls: ['http://ai.example.com:8080', 'http://192.168.0.245:8080'],
    },
    {
      control_plane_node_id: SECOND,
      hostname: 'cp-2',
      api_url: null,
      lan_api_urls: [],
      lan_api_urls_unavailable_reason: NO_LAN_REASON,
      plain_http_api_urls: [],
    },
  ],
  api_url_for_examples: 'https://ai.example.com',
  api_gateway_not_running_reason: null,
}

beforeEach(() => {
  resetApiGatewayEndpointsForTests()
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: ANSWER })
  vi.mocked(copyToClipboard).mockReset().mockResolvedValue(undefined)
})

let mounted: VueWrapper | null = null

function mountCard(): VueWrapper {
  mounted = mount(ApiAddressesCard, { attachTo: document.body })
  return mounted
}

// The composable's state is shared: a card left mounted would redraw in the next test.
afterEach(() => {
  mounted?.unmount()
  mounted = null
  document.body.innerHTML = ''
})

describe('ApiAddressesCard', () => {
  it('shows a spinner and no value until the control plane answers', async () => {
    vi.mocked(axios.get).mockReturnValue(new Promise(() => {}) as never)
    const wrapper = mountCard()
    await flushPromises()
    expect(wrapper.find('[data-testid="api-addresses-loading"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('N/A')
  })

  it('shows every machine with its API address and all its LAN addresses', async () => {
    const wrapper = mountCard()
    await flushPromises()
    const first = wrapper.get(`[data-testid="api-addresses-${FIRST}"]`)
    expect(first.text()).toContain('cp-1')
    expect(first.get('[data-testid="api-address"]').text()).toBe('https://ai.example.com')
    expect(first.get('[data-testid="lan-addresses"]').findAll('code').map((code) => code.text()))
      .toEqual(['https://192.168.0.245', 'https://10.0.0.245'])

    // No value is the absence marker, and its reason is one step away.
    const second = wrapper.get(`[data-testid="api-addresses-${SECOND}"]`)
    expect(second.get('[data-testid="api-address"]').text()).toBe('N/A')
    expect(second.get('[data-testid="lan-addresses"]').text()).toBe('N/A')
    expect(second.get('[data-testid="lan-addresses"] button').attributes('aria-label')).toBe(NO_LAN_REASON)
  })

  it('shows the plain HTTP addresses as not encrypted, and how to switch them on', async () => {
    const wrapper = mountCard()
    await flushPromises()
    const first = wrapper.get(`[data-testid="api-addresses-${FIRST}"]`)
    expect(first.text()).toContain('Plain HTTP (not encrypted)')
    expect(first.get('[data-testid="plain-http-addresses"]').findAll('code').map((code) => code.text()))
      .toEqual(['http://ai.example.com:8080', 'http://192.168.0.245:8080'])

    const second = wrapper.get(`[data-testid="api-addresses-${SECOND}"]`)
    expect(second.get('[data-testid="plain-http-addresses"]').text()).toBe('N/A')
    const reason = second.get('[data-testid="plain-http-addresses"] button').attributes('aria-label')
    expect(reason).toContain('API_TLS_MODE=allow-http')
    expect(reason).toContain('without encryption')
    expect(reason).toContain('sudo onprem-ai-ctl config apply')
  })

  it('copies an address', async () => {
    const wrapper = mountCard()
    await flushPromises()
    await wrapper.get('[aria-label="Copy LAN address https://10.0.0.245"]').trigger('click')
    expect(copyToClipboard).toHaveBeenCalledWith('https://10.0.0.245', 'LAN address copied')
  })

  it('names the settings, the file and the command that change them', async () => {
    const wrapper = mountCard()
    await flushPromises()
    expect(wrapper.text()).toContain('API_ADDRESS')
    expect(wrapper.text()).toContain('/etc/onprem-ai/control-plane/config.env')
    expect(wrapper.get('[data-testid="api-addresses-change-command"]').text()).toBe(
      'sudo onprem-ai-ctl config apply',
    )
  })

  it('shows the reason when the addresses could not be read', async () => {
    vi.mocked(axios.get).mockRejectedValue(new Error('the control plane database is not readable'))
    const wrapper = mountCard()
    await flushPromises()
    expect(wrapper.get('[data-testid="api-addresses-error"]').text()).toContain(
      'the control plane database is not readable',
    )
  })
})
