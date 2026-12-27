import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import axios from 'axios'
import InferenceNodeEndpointsCard from '@/components/InferenceNodeEndpointsCard.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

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
  control_plane_address_warning: null,
}

const AUTOMATIC_UNAVAILABLE_REASON =
  'This machine has no network address that inference nodes can reach. Set NODE_CONNECT_ADDRESS.'

const AUTOMATIC_UNAVAILABLE_ENDPOINTS = {
  ...AUTOMATIC_FROM_LAN_ENDPOINTS,
  control_plane_address_detected: null,
  control_plane_address_detection_unavailable_reason: AUTOMATIC_UNAVAILABLE_REASON,
  control_plane_address_in_effect: null,
  control_plane_endpoint: null,
  address_change: null,
  control_plane_address_warning: null,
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
  control_plane_address_warning: null,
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

const ENDPOINT = '[data-testid="control-plane-endpoint"]'
const SOURCE = '[data-testid="control-plane-address-source"]'

function mountCard() {
  return mount(InferenceNodeEndpointsCard, {
    attachTo: document.body,
    global: { stubs: { RouterLink: { template: '<a><slot /></a>' } } },
  })
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

beforeEach(() => {
  vi.mocked(axios.get).mockReset().mockResolvedValue(view(AUTOMATIC_FROM_LAN_ENDPOINTS))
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

  it('shows the detected address and that the machine detected it', async () => {
    const wrapper = mountCard()
    await settle()
    expect(axios.get).toHaveBeenCalledWith('/api/config/inference-node-endpoints')
    expect(wrapper.get(ENDPOINT).text()).toBe('192.168.0.245:443')
    expect(wrapper.get(SOURCE).text()).toBe('Detected on this machine')
  })

  it('shows an address of the config file, and that it comes from there', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(MANUAL_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get(ENDPOINT).text()).toBe('cp.example.com:443')
    expect(wrapper.get(SOURCE).text()).toBe('NODE_CONNECT_ADDRESS in the config file')
  })

  it('lists every machine with its own address and port', async () => {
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
    expect(first.get(ENDPOINT).text()).toBe('192.168.0.245:443')
    expect(second.text()).toContain('cp-2')
    expect(second.get(ENDPOINT).text()).toBe('192.168.0.250:8443')
  })

  it('draws the absence marker with the reason while there is no address', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(AUTOMATIC_UNAVAILABLE_ENDPOINTS))
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get(ENDPOINT).text()).toBe('N/A')
    expect(wrapper.get('[data-testid="control-plane-endpoint-why"]').attributes('aria-label')).toBe(
      AUTOMATIC_UNAVAILABLE_REASON,
    )
  })

  it('shows the control plane\'s warning about an address no other machine reaches', async () => {
    const warning = '127.0.0.1 is this machine\'s own loopback address.'
    vi.mocked(axios.get).mockResolvedValue(
      view({ ...MANUAL_ENDPOINTS, control_plane_address_warning: warning }),
    )
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="control-plane-address-warning"]').text()).toBe(warning)
  })

  it('names the setting, the file and the command that change the address', async () => {
    const wrapper = mountCard()
    await settle()
    expect(wrapper.text()).toContain('set NODE_CONNECT_ADDRESS or NODE_CONNECT_HTTPS_PORT')
    expect(wrapper.text()).toContain('/etc/onprem-ai/control-plane/config.env')
    expect(wrapper.get('[data-testid="inference-node-endpoints-change-command"]').text()).toBe(
      'sudo onprem-ai-ctl config apply',
    )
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
      'Inference nodes are moving to 192.168.0.246:443. The previous address and port 192.168.0.245:443 '
        + 'stay in use until every inference node can reach the new ones. Keep them reachable '
        + 'until this list is empty; the control plane stops using them then.',
    )
    expect(textOf(FAILED_NODE_ID)).toBe(
      `gpu-a cannot reach it: ${CERTIFICATE_REASON} (checked ${new Date(CHECKED_AT).toLocaleString()})`,
    )
    expect(textOf(NOT_CHECKED_NODE_ID)).toBe('gpu-b has not checked it yet')
    expect(textOf(OFFLINE_NODE_ID)).toBe(
      `gpu-c offline since ${new Date(LAST_CONTACT_AT).toLocaleString()}; `
        + 'it moves when it connects through the previous one. If it does not come back, '
        + 'finish the change without it, or remove it on the Servers page.',
    )
    // A node that never connected has no time: the absence marker, with its reason.
    expect(textOf(NEVER_CONNECTED_NODE_ID)).toBe(
      'gpu-d offline since N/A; it moves when it connects through the previous one. '
        + 'If it does not come back, finish the change without it, or remove it on the Servers page.',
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
      'Every inference node can reach the new address and port.',
    )
    expect(
      wrapper.get('[data-testid="control-plane-address-change-finish"]').attributes('disabled'),
    ).toBeDefined()
    expect(wrapper.find('[data-testid="control-plane-address-change-waiting"]').exists()).toBe(false)
  })

  it('finishes the change without the waiting nodes only after a confirmation that names them', async () => {
    vi.mocked(axios.get)
      .mockResolvedValueOnce(view(ADDRESS_CHANGE_ENDPOINTS))
      .mockResolvedValue(view({ ...ADDRESS_CHANGE_ENDPOINTS, address_change: null }))
    const command = 'sudo onprem-ai-node connect --control-plane-addresses 192.168.0.246'
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        control_plane_endpoint: '192.168.0.246:443',
        retired_endpoints: ['192.168.0.245:443'],
        inference_nodes_left_behind: ADDRESS_CHANGE_ENDPOINTS.address_change.waiting_for_inference_nodes,
        reconnect_command: command,
      },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="control-plane-address-change-finish"]').trigger('click')
    await settle()
    const dialog = () => document.querySelector('[role="dialog"]')?.textContent ?? ''
    for (const name of ['gpu-a', 'gpu-b', 'gpu-c', 'gpu-d']) expect(dialog()).toContain(name)
    expect(axios.post).not.toHaveBeenCalled()

    document.querySelector<HTMLElement>('[data-testid="finish-endpoint-change-confirm"]')?.click()
    await settle()

    expect(axios.post).toHaveBeenCalledWith('/api/config/inference-node-endpoints/finish-change', {
      control_plane_node_id: MACHINE_ID,
      leave_behind_inference_node_ids: [
        FAILED_NODE_ID, NOT_CHECKED_NODE_ID, OFFLINE_NODE_ID, NEVER_CONNECTED_NODE_ID,
      ],
    })
    // The command for the nodes left behind stays on screen until the dialog is closed.
    expect(dialog()).toContain(command)
    expect(wrapper.find('[data-testid="control-plane-address-change"]').exists()).toBe(false)
  })

  it('shows why the control plane refused to finish the change', async () => {
    vi.mocked(axios.get).mockResolvedValue(view(ADDRESS_CHANGE_ENDPOINTS))
    const detail = 'The change still waits for inference nodes that were not named: gpu-e'
    vi.mocked(axios.post).mockRejectedValue({ response: { status: 409, data: { detail } } })
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="control-plane-address-change-finish"]').trigger('click')
    await settle()
    document.querySelector<HTMLElement>('[data-testid="finish-endpoint-change-confirm"]')?.click()
    await settle()
    expect(document.querySelector('[data-testid="finish-endpoint-change-error"]')?.textContent).toContain(detail)
  })

  it('follows a change by itself, also while the control plane restarts', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
    try {
      vi.mocked(axios.get).mockResolvedValue(view(ADDRESS_CHANGE_ENDPOINTS))
      const wrapper = mountCard()
      await vi.advanceTimersByTimeAsync(0)
      const change = () => wrapper.find('[data-testid="control-plane-address-change"]').exists()
      const failure = () => wrapper.find('[data-testid="inference-node-endpoints-error"]').exists()
      expect(change()).toBe(true)

      vi.mocked(axios.get).mockRejectedValue(new Error('Network Error'))
      await vi.advanceTimersByTimeAsync(60_000)
      expect([change(), failure()]).toEqual([true, false])
      await vi.advanceTimersByTimeAsync(120_000)
      expect(failure()).toBe(true)

      vi.mocked(axios.get).mockResolvedValue(view({ ...ADDRESS_CHANGE_ENDPOINTS, address_change: null }))
      await vi.advanceTimersByTimeAsync(5000)
      expect([change(), failure()]).toEqual([false, false])
      wrapper.unmount()
    } finally {
      vi.useRealTimers()
    }
  })

  it('shows the reason when the endpoints failed to load', async () => {
    const detail = 'the control plane database is not readable'
    vi.mocked(axios.get).mockRejectedValue({
      response: { status: 500, data: { detail } },
    })
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="inference-node-endpoints-error"]').text()).toContain(detail)
  })
})
