import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import axios from 'axios'
import InferenceNodeEndpointsCard from '@/components/InferenceNodeEndpointsCard.vue'
import { copyToClipboard } from '@/utils/clipboard'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn(() => Promise.resolve()) }))

const MACHINE_ID = '4cbf4a5d-0000-4000-8000-000000000001'
const OTHER_MACHINE_ID = '4cbf4a5d-0000-4000-8000-000000000002'

const AUTOMATIC_FROM_LAN_ENDPOINTS = {
  control_plane_node_id: MACHINE_ID,
  hostname: 'cp-1',
  lan_address_reported_at: '2026-10-20T09:40:00+00:00',
  control_plane_address_mode: 'automatic',
  control_plane_address: null,
  control_plane_address_detected: '192.168.0.245',
  control_plane_address_detection_unavailable_reason: null,
  control_plane_address_in_effect: '192.168.0.245',
  control_plane_endpoint: '192.168.0.245:443',
  address_change: null,
}

const AUTOMATIC_UNAVAILABLE_REASON =
  'This machine has no network address that inference nodes can reach. Set the address manually.'

const AUTOMATIC_UNAVAILABLE_ENDPOINTS = {
  ...AUTOMATIC_FROM_LAN_ENDPOINTS,
  control_plane_address_detected: null,
  control_plane_address_detection_unavailable_reason: AUTOMATIC_UNAVAILABLE_REASON,
  control_plane_address_in_effect: null,
  control_plane_endpoint: null,
  address_change: null,
}

const MANUAL_ENDPOINTS = {
  control_plane_node_id: MACHINE_ID,
  hostname: 'cp-1',
  lan_address_reported_at: '2026-10-20T09:40:00+00:00',
  control_plane_address_mode: 'manual',
  control_plane_address: 'cp.example.com',
  control_plane_address_detected: null,
  control_plane_address_detection_unavailable_reason: null,
  control_plane_address_in_effect: 'cp.example.com',
  control_plane_endpoint: 'cp.example.com:443',
  address_change: null,
}

const FAILED_NODE_ID = '7f3c2a10-0000-4000-8000-000000000001'
const NOT_CHECKED_NODE_ID = '7f3c2a10-0000-4000-8000-000000000002'
const OFFLINE_NODE_ID = '7f3c2a10-0000-4000-8000-000000000003'
const NEVER_CONNECTED_NODE_ID = '7f3c2a10-0000-4000-8000-000000000004'
const CERTIFICATE_REASON =
  'tls: failed to verify certificate: x509: certificate is valid for 192.168.0.245, not 192.168.0.246'
const CHECKED_AT = '2026-10-20T09:40:58+00:00'
const LAST_CONTACT_AT = '2026-10-12T17:03:40+00:00'

const ADDRESS_CHANGE_ENDPOINTS = {
  ...MANUAL_ENDPOINTS,
  control_plane_address: '192.168.0.246',
  control_plane_address_in_effect: '192.168.0.246',
  control_plane_endpoint: '192.168.0.246:443',
  address_change: {
    new_endpoint: '192.168.0.246:443',
    previous_endpoints: ['192.168.0.245:443'],
    started_at: '2026-10-20T09:30:00+00:00',
    waiting_for_inference_nodes: [
      {
        inference_node_id: FAILED_NODE_ID,
        display_name: 'gpu-a',
        connection_status: 'connected',
        last_contact_at: '2026-10-20T09:41:12+00:00',
        new_endpoint_check: { checked_at: CHECKED_AT, failure_reason: CERTIFICATE_REASON },
        reachable_endpoints: ['192.168.0.245:443'],
      },
      {
        inference_node_id: NOT_CHECKED_NODE_ID,
        display_name: 'gpu-b',
        connection_status: 'connected',
        last_contact_at: '2026-10-20T09:41:12+00:00',
        new_endpoint_check: null,
        reachable_endpoints: null,
      },
      {
        inference_node_id: OFFLINE_NODE_ID,
        display_name: 'gpu-c',
        connection_status: 'lost',
        last_contact_at: LAST_CONTACT_AT,
        new_endpoint_check: null,
        reachable_endpoints: ['192.168.0.245:443'],
      },
      {
        inference_node_id: NEVER_CONNECTED_NODE_ID,
        display_name: 'gpu-d',
        connection_status: 'lost',
        last_contact_at: null,
        new_endpoint_check: null,
        reachable_endpoints: null,
      },
    ],
  },
}

/** The control plane's answer: every machine, here the one given. */
const view = (...machines: object[]) => ({ data: { control_plane_machines: machines } })

const ADDRESS_INPUT = '[data-testid="control-plane-address"]'
const DETECT_CHECKBOX = '[data-testid="control-plane-address-detect-automatically"]'
const SAVE_BUTTON = '[data-testid="save-inference-node-endpoints"]'

function mountCard() {
  return mount(InferenceNodeEndpointsCard, {
    attachTo: document.body,
    global: { stubs: { RouterLink: { template: '<a><slot /></a>' } } },
  })
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

beforeEach(() => {
  vi.mocked(axios.get).mockReset().mockResolvedValue(view(AUTOMATIC_FROM_LAN_ENDPOINTS))
  vi.mocked(axios.put).mockReset().mockResolvedValue(view(AUTOMATIC_FROM_LAN_ENDPOINTS))
  vi.mocked(copyToClipboard).mockReset().mockResolvedValue(undefined)
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('InferenceNodeEndpointsCard', () => {
  it('shows a spinner and no value until the control plane answers', async () => {
    let answer: (value: unknown) => void = () => {}
    vi.mocked(axios.get).mockReturnValue(new Promise((resolve) => { answer = resolve }) as never)
    const wrapper = mountCard()
    await settle()
    expect(wrapper.find('[data-testid="inference-node-endpoints-loading"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('N/A')
    answer(view(AUTOMATIC_FROM_LAN_ENDPOINTS))
    await settle()
    expect(wrapper.find('[data-testid="inference-node-endpoints-loading"]').exists()).toBe(false)
  })

  it('in automatic mode shows the detected address and that it is the machine network address', async () => {
    const wrapper = mountCard()
    await settle()
    expect(axios.get).toHaveBeenCalledWith('/api/config/inference-node-endpoints')
    expect((wrapper.get(DETECT_CHECKBOX).element as HTMLInputElement).checked).toBe(true)
    expect(wrapper.get('[data-testid="control-plane-address-detected"]').text()).toBe(
      '192.168.0.245',
    )
    expect(wrapper.find(ADDRESS_INPUT).exists()).toBe(false)
  })

  it('lists every machine with its own address, each saved on its own', async () => {
    vi.mocked(axios.get).mockResolvedValue(
      view(AUTOMATIC_FROM_LAN_ENDPOINTS, {
        ...MANUAL_ENDPOINTS,
        control_plane_node_id: OTHER_MACHINE_ID,
        hostname: 'cp-2',
        control_plane_address: '192.168.0.250',
        control_plane_address_in_effect: '192.168.0.250',
        control_plane_endpoint: '192.168.0.250:8443',
      }),
    )
    const wrapper = mountCard()
    await settle()
    const first = wrapper.get(`[data-testid="control-plane-machine-${MACHINE_ID}"]`)
    const second = wrapper.get(`[data-testid="control-plane-machine-${OTHER_MACHINE_ID}"]`)
    expect(first.text()).toContain('cp-1')
    expect(first.get('[data-testid="control-plane-endpoint"]').text()).toBe('192.168.0.245:443')
    expect(second.text()).toContain('cp-2')
    expect(second.get('[data-testid="control-plane-endpoint"]').text()).toBe('192.168.0.250:8443')
    await second.get(SAVE_BUTTON).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalledWith('/api/config/inference-node-endpoints', {
      control_plane_node_id: OTHER_MACHINE_ID,
      control_plane_address_mode: 'manual',
      control_plane_address: '192.168.0.250',
    })
  })

  it('copies the detected address', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="copy-control-plane-address-detected"]').trigger('click')
    expect(copyToClipboard).toHaveBeenCalledWith('192.168.0.245', 'Address copied')
  })

  it('in automatic mode shows the reason when no address could be detected', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(AUTOMATIC_UNAVAILABLE_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    expect(
      wrapper.get('[data-testid="control-plane-address-detection-unavailable"]').text(),
    ).toBe(AUTOMATIC_UNAVAILABLE_REASON)
    expect(wrapper.find('[data-testid="control-plane-address-detected"]').exists()).toBe(false)
  })

  it('shows the input when the operator switches to manual, and the stored manual address', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get(DETECT_CHECKBOX).setValue(false)
    expect(wrapper.find(ADDRESS_INPUT).exists()).toBe(true)
    expect(wrapper.find('[data-testid="control-plane-address-detected"]').exists()).toBe(false)

    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    const manual = mountCard()
    await settle()
    expect((manual.get(DETECT_CHECKBOX).element as HTMLInputElement).checked).toBe(false)
    expect((manual.get(ADDRESS_INPUT).element as HTMLInputElement).value).toBe('cp.example.com')
  })

  it('never mentions the address this page is opened on, and offers no proposal', async () => {
    for (const machine of [
      AUTOMATIC_FROM_LAN_ENDPOINTS,
      AUTOMATIC_UNAVAILABLE_ENDPOINTS,
      MANUAL_ENDPOINTS,
    ]) {
      vi.mocked(axios.get).mockResolvedValue(view(machine))
      const wrapper = mountCard()
      await settle()
      expect(wrapper.text()).not.toMatch(/opened on|this page|proposed/i)
      expect(wrapper.find('[data-testid="use-proposed-management-address"]').exists()).toBe(false)
      wrapper.unmount()
    }
  })

  it('always draws the control plane endpoint, with an absence marker while there is no address', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(AUTOMATIC_UNAVAILABLE_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    const endpoint = wrapper.get('[data-testid="control-plane-endpoint"]')
    expect(endpoint.text()).toBe('N/A')
    expect(endpoint.attributes('title')).toContain('no address for inference nodes')
  })

  it('shows the control plane endpoint exactly as the control plane sent it', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="control-plane-endpoint"]').text()).toBe('cp.example.com:443')
  })

  it('draws no address change box while only the address in effect is used', async () => {
    const wrapper = mountCard()
    await settle()
    expect(wrapper.find('[data-testid="control-plane-address-change"]').exists()).toBe(false)
  })

  it('names the new and previous address and why each inference node holds the change', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(ADDRESS_CHANGE_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    const textOf = (id: string) =>
      wrapper.get(`[data-testid="control-plane-address-change-node-${id}"]`).text().replace(/\s+/g, ' ')
    expect(
      wrapper.get('[data-testid="control-plane-address-change-summary"]').text().replace(/\s+/g, ' '),
    ).toBe(
      'Changing the address to 192.168.0.246:443. The previous address 192.168.0.245:443 '
        + 'stays in use until every inference node can reach the new one. Keep it reachable '
        + 'until this list is empty; the control plane stops using it then.',
    )
    expect(textOf(FAILED_NODE_ID)).toBe(
      `gpu-a cannot reach it: ${CERTIFICATE_REASON} (checked ${new Date(CHECKED_AT).toLocaleString()})`,
    )
    expect(textOf(NOT_CHECKED_NODE_ID)).toBe('gpu-b has not checked it yet')
    expect(textOf(OFFLINE_NODE_ID)).toBe(
      `gpu-c offline since ${new Date(LAST_CONTACT_AT).toLocaleString()}; `
        + 'it learns the new address when it connects through the previous one. '
        + 'Removing the node on the Servers page ends the wait; it must then join again.',
    )
    // A node that never connected has no time: the absence marker, with its reason.
    expect(textOf(NEVER_CONNECTED_NODE_ID)).toBe(
      'gpu-d offline since N/A; it learns the new address when it connects through the previous one. '
        + 'Removing the node on the Servers page ends the wait; it must then join again.',
    )
    expect(wrapper.find('[data-testid="control-plane-address-change-waiting-none"]').exists()).toBe(false)
  })

  it('says every inference node reaches the new address when none is left to wait for', async () => {
    vi.mocked(axios.get).mockResolvedValue(
      view({
        ...ADDRESS_CHANGE_ENDPOINTS,
        address_change: { ...ADDRESS_CHANGE_ENDPOINTS.address_change, waiting_for_inference_nodes: [] },
      }),
    )
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="control-plane-address-change-waiting-none"]').text()).toContain(
      'Every inference node can reach the new address.',
    )
    expect(wrapper.find('[data-testid="control-plane-address-change-waiting"]').exists()).toBe(false)
  })

  it('shows the address change the save answers', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    vi.mocked(axios.put).mockResolvedValue(view(ADDRESS_CHANGE_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    expect(wrapper.find('[data-testid="control-plane-address-change"]').exists()).toBe(false)
    await wrapper.get(ADDRESS_INPUT).setValue('192.168.0.246')
    await wrapper.get(SAVE_BUTTON).trigger('click')
    await settle()
    expect(wrapper.get('[data-testid="control-plane-address-change"]').text()).toContain('gpu-a')
  })

  it('in automatic mode saves only the mode', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    await wrapper.get(DETECT_CHECKBOX).setValue(true)
    await wrapper.get(SAVE_BUTTON).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalledWith('/api/config/inference-node-endpoints', {
      control_plane_node_id: MACHINE_ID,
      control_plane_address_mode: 'automatic',
    })
    expect(wrapper.get('[data-testid="control-plane-address-detected"]').text()).toBe(
      '192.168.0.245',
    )
  })

  it('in manual mode saves the mode and the typed address, trimmed, empty as null', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    vi.mocked(axios.put).mockResolvedValue(view(MANUAL_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    await wrapper.get(ADDRESS_INPUT).setValue(' 10.1.2.3 ')
    await wrapper.get(SAVE_BUTTON).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalledWith('/api/config/inference-node-endpoints', {
      control_plane_node_id: MACHINE_ID,
      control_plane_address_mode: 'manual',
      control_plane_address: '10.1.2.3',
    })
    await wrapper.get(ADDRESS_INPUT).setValue('  ')
    await wrapper.get(SAVE_BUTTON).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenLastCalledWith('/api/config/inference-node-endpoints', {
      control_plane_node_id: MACHINE_ID,
      control_plane_address_mode: 'manual',
      control_plane_address: null,
    })
  })

  it('warns when a loopback address is entered, without rewriting it', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    expect(wrapper.find('[data-testid="loopback-note"]').exists()).toBe(false)
    await wrapper.get(ADDRESS_INPUT).setValue('127.0.0.1')
    expect(wrapper.get('[data-testid="loopback-note"]').text()).toContain(
      'only when the inference nodes run on this same machine',
    )
    expect((wrapper.get(ADDRESS_INPUT).element as HTMLInputElement).value).toBe('127.0.0.1')
  })

  it('renders the control plane refusal inline when the save is refused', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    vi.mocked(axios.put).mockRejectedValue({
      response: {
        status: 422,
        data: {
          detail:
            'The control-plane address for inference nodes must be a hostname or IP address without a port',
        },
      },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get(ADDRESS_INPUT).setValue('h')
    await wrapper.get(SAVE_BUTTON).trigger('click')
    await settle()
    expect(wrapper.get('[data-testid="inference-node-endpoints-error"]').text()).toContain(
      'must be a hostname or IP address without a port',
    )
  })

  it('shows the reason and offers no save when the endpoints failed to load', async () => {
    const detail = 'the control plane database is not readable'
    vi.mocked(axios.get).mockRejectedValue({
      response: { status: 500, data: { detail } },
    })
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="inference-node-endpoints-error"]').text()).toContain(detail)
    expect(wrapper.find(SAVE_BUTTON).exists()).toBe(false)
    expect(axios.put).not.toHaveBeenCalled()
  })
})
