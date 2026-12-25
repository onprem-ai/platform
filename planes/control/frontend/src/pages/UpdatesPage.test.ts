import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import axios from 'axios'
import UpdatesPage from '@/pages/UpdatesPage.vue'
import type { InferenceNodeSoftwareView } from '@/utils/softwareComponents'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

const liveStats = reactive({
  inferenceNodeInventory: null as { generated_at: string } | null,
  softwareUpdateNotices: [] as Array<{ inference_node_id: string }>,
})
const subscribed: string[] = []
const historyOpened = { count: 0 }

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStatsStore: () => liveStats,
  useLiveStream: (channel: string) => { subscribed.push(channel) },
}))

/** The control plane card reads and renders its machines itself; its own tests cover it. */
const STUBS = {
  ControlPlaneSoftwareUpdateCard: {
    template: '<div data-testid="control-plane-software-update" />',
    methods: {
      openHistory: () => { historyOpened.count += 1 },
      refreshStatus: () => undefined,
      refreshAll: () => undefined,
    },
  },
  SoftwareUpdateChannelDialog: { name: 'SoftwareUpdateChannelDialog', props: ['open'], template: '<div />' },
  RouterLink: { props: ['to'], template: '<a :href="to"><slot /></a>' },
  SoftwareUpdateDialog: {
    name: 'SoftwareUpdateDialog',
    props: ['open', 'nodeName', 'inferenceNodeId', 'currentVersion', 'unavailableReason'],
    template: '<div />',
  },
}

function node(id: string, overrides: Partial<InferenceNodeSoftwareView> = {}): InferenceNodeSoftwareView {
  return {
    inference_node_id: id,
    name: `___probe___-${id}`,
    ip_address: '192.0.2.21',
    current_version: '3.2.1',
    update_available: '3.3.0',
    update_available_reason: null,
    status: null,
    status_message: null,
    update_unavailable_reason: null,
    connection_status: 'connected',
    operator_connection_status: {
      status: 'connected',
      label: 'Connected',
      message: '___probe___ connected',
      error_report_id: null,
    },
    update_required: false,
    update_required_reason: null,
    maintenance_for_update_reason: null,
    ...overrides,
  }
}

function answering(inferenceNodes: InferenceNodeSoftwareView[]): void {
  vi.mocked(axios.get).mockResolvedValue({ data: { inference_nodes: inferenceNodes } })
}

function mountPage() {
  return mount(UpdatesPage, { attachTo: document.body, global: { stubs: STUBS } })
}

async function openMenuItem(wrapper: ReturnType<typeof mountPage>, testId: string): Promise<void> {
  wrapper.get('[data-testid="updates-page-menu"]').element.dispatchEvent(
    new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }),
  )
  await flushPromises()
  document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)!.click()
  await flushPromises()
}

beforeEach(() => {
  vi.mocked(axios.get).mockReset()
  liveStats.inferenceNodeInventory = null
  liveStats.softwareUpdateNotices = []
  subscribed.length = 0
  historyOpened.count = 0
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('UpdatesPage', () => {
  it('reads the inference nodes on their own, beside the control plane card', async () => {
    answering([])
    const wrapper = mountPage()
    await flushPromises()
    expect(axios.get).toHaveBeenCalledWith('/api/v1/software-updates/inference-nodes')
    expect(wrapper.find('[data-testid="control-plane-software-update"]').exists()).toBe(true)
    expect(subscribed).toEqual(
      expect.arrayContaining(['inference_node_inventory', 'inference_node_software_updates']),
    )
    expect(wrapper.get('[data-testid="inference-node-software-empty"]').text())
      .toBe('No inference node is registered.')
    wrapper.unmount()
  })

  it('draws a spinner row until the inference nodes answered, with no text and no absence markers', async () => {
    let answer!: (value: { data: { inference_nodes: InferenceNodeSoftwareView[] } }) => void
    vi.mocked(axios.get).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mountPage()
    await flushPromises()
    const loading = wrapper.get('[data-testid="inference-node-software-loading"]')
    expect(loading.find('svg').exists()).toBe(true)
    expect(loading.text()).toBe('')
    expect(wrapper.find('[data-testid="inference-node-software-empty"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('N/A')

    answer({ data: { inference_nodes: [node('node-a')] } })
    await flushPromises()
    expect(wrapper.find('[data-testid="inference-node-software-loading"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="inference-node-software-row-node-a"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('lists every inference node with the shared columns and its connection', async () => {
    answering([
      node('node-a'),
      node('node-b', {
        connection_status: 'disconnected',
        operator_connection_status: {
          status: 'disconnected',
          label: 'Disconnected',
          message: '___probe___ disconnected',
          error_report_id: null,
        },
        update_unavailable_reason: '___probe___ not connected',
      }),
    ])
    const wrapper = mountPage()
    await flushPromises()
    const heads = wrapper.findAll('[data-testid="inference-node-software"] th').map((th) => th.text())
    expect(heads).toEqual([
      'Name', 'IP address', 'Current version', 'Update available', 'Status', 'Connection', 'Update',
    ])
    const rowA = wrapper.get('[data-testid="inference-node-software-row-node-a"]')
    expect(rowA.text()).toContain('192.0.2.21')
    expect(rowA.text()).toContain('3.3.0')
    expect(wrapper.get('[data-testid="inference-node-software-connection-node-b"]').text())
      .toBe('Disconnected')
    expect(wrapper.get('[data-testid="inference-node-software-update-node-b"]').attributes('disabled'))
      .toBeDefined()
    expect(wrapper.get('[data-testid="inference-node-software-update-unavailable-node-b"]').attributes('aria-label'))
      .toBe('___probe___ not connected')
    wrapper.unmount()
  })

  it('says that an update needs maintenance, beside the release', async () => {
    answering([
      node('node-a', {
        update_available: '5.4.0',
        maintenance_for_update_reason: null,
      }),
      node('node-b', {
        update_available: '5.5.0',
        maintenance_for_update_reason: '___probe___ puts it into maintenance',
      }),
      node('node-c', { update_available: null, update_available_reason: 'Up to date' }),
    ])
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="inference-node-software-row-node-a"]').text()).toContain('5.4.0')
    expect(wrapper.find('[data-testid="inference-node-software-update-step-node-a"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="inference-node-software-update-available-node-a"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="inference-node-software-update-maintenance-node-b"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="inference-node-software-update-available-node-b"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="inference-node-software-update-available-node-c"]').text()).toBe('Up to date')
    wrapper.unmount()
  })

  it('says a node needs an update, with the same sentence its Servers card shows', async () => {
    answering([
      node('node-a', {
        current_version: '4.4.0',
        update_available: '5.2.0',
        update_required: true,
        update_required_reason:
          '___probe___ Update required: too old for this control plane (5.2.0). Update it from Servers: open the node\'s menu and choose Software update to 5.2.0.',
      }),
      node('node-b'),
    ])
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="inference-node-software-update-required-node-a"]').text())
      .toBe('Update required')
    // The sentence is behind the alert icon, never a paragraph in the table cell.
    expect(wrapper.text()).not.toContain('choose Software update to 5.2.0')
    const reason = wrapper.get('[data-testid="inference-node-software-update-required-reason-node-a"]')
    expect(reason.attributes('aria-label')).toContain('choose Software update to 5.2.0')
    await reason.trigger('click')
    await flushPromises()
    expect(document.body.querySelector('[role="dialog"]')!.textContent)
      .toContain('choose Software update to 5.2.0')
    expect(wrapper.find('[data-testid="inference-node-software-update-required-node-b"]').exists())
      .toBe(false)
    wrapper.unmount()
  })

  it('shows the connection the control plane derived while an update restarts the node', async () => {
    answering([
      node('node-a', {
        connection_status: 'disconnected',
        operator_connection_status: {
          status: 'updating',
          label: 'Updating',
          message: '___probe___ restarting into the release you requested',
          error_report_id: null,
        },
      }),
    ])
    const wrapper = mountPage()
    await flushPromises()
    const cell = wrapper.get('[data-testid="inference-node-software-connection-node-a"]')
    // The raw status says disconnected; the page shows the control plane's answer.
    expect(cell.text()).toBe('Updating')
    expect(cell.text()).not.toContain('Disconnected')
    expect(cell.attributes('title')).toBe('___probe___ restarting into the release you requested')
  })

  it('names the error report of an update that failed, and N/A when it wrote none', async () => {
    answering([
      node('node-a', {
        connection_status: 'disconnected',
        operator_connection_status: {
          status: 'update_failed',
          label: 'Update failed',
          message: '___probe___ update failed',
          error_report_id: '___probe___-report',
        },
      }),
      node('node-b', {
        connection_status: 'lost',
        operator_connection_status: {
          status: 'update_failed',
          label: 'Update failed',
          message: '___probe___ update failed',
          error_report_id: null,
        },
      }),
    ])
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="inference-node-software-connection-node-a"]').text())
      .toContain('Update failed')
    const reportA = wrapper.get('[data-testid="inference-node-software-connection-report-node-a"]')
    expect(reportA.text()).toContain('___probe___-report')
    expect(reportA.get('a').attributes('href')).toBe('/error-reports/___probe___-report')
    expect(wrapper.get('[data-testid="inference-node-software-connection-report-node-b"]').text())
      .toBe('Error report ID: N/A')
  })

  it('opens the update dialog for one node with what the control plane said', async () => {
    answering([node('node-a')])
    const wrapper = mountPage()
    await flushPromises()
    await wrapper.get('[data-testid="inference-node-software-update-node-a"]').trigger('click')
    const dialog = wrapper.getComponent({ name: 'SoftwareUpdateDialog' })
    expect(dialog.props('open')).toBe(true)
    expect(dialog.props('inferenceNodeId')).toBe('node-a')
    expect(dialog.props('nodeName')).toBe('___probe___-node-a')
    expect(dialog.props('currentVersion')).toBe('3.2.1')
    wrapper.unmount()
  })

  it('reads the inference nodes again when one reports an update phase', async () => {
    answering([node('node-a')])
    const wrapper = mountPage()
    await flushPromises()
    const reads = vi.mocked(axios.get).mock.calls.length
    liveStats.softwareUpdateNotices = [{ inference_node_id: 'node-a' }]
    await flushPromises()
    expect(vi.mocked(axios.get).mock.calls.length).toBeGreaterThan(reads)
    wrapper.unmount()
  })

  it('reads them again for every notice, also when the store holds its most', async () => {
    answering([node('node-a')])
    liveStats.softwareUpdateNotices = Array.from({ length: 100 }, () => ({ inference_node_id: 'node-a' }))
    const wrapper = mountPage()
    await flushPromises()
    const reads = vi.mocked(axios.get).mock.calls.length
    liveStats.softwareUpdateNotices = [...liveStats.softwareUpdateNotices.slice(-99), { inference_node_id: 'node-a' }]
    await flushPromises()
    expect(vi.mocked(axios.get).mock.calls.length).toBeGreaterThan(reads)
    wrapper.unmount()
  })

  it('explains an update that did not finish beside its status', async () => {
    answering([node('node-a', { status: 'Not finished', status_message: '___probe___ made no progress' })])
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="inference-node-software-row-node-a"]').text()).toContain('Not finished')
    expect(wrapper.get('[data-testid="inference-node-software-status-message-node-a"]').attributes('aria-label'))
      .toBe('___probe___ made no progress')
    wrapper.unmount()
  })

  it('says why when the inference nodes cannot be read', async () => {
    vi.mocked(axios.get).mockRejectedValue({ response: { status: 503, data: { detail: '___probe___ starting' } } })
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="inference-node-software-error"]').text()).toContain('___probe___ starting')
    wrapper.unmount()
  })

  it('opens the update channel and the control plane update history from the page menu', async () => {
    answering([])
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.find('[data-testid="software-update-channel-select"]').exists()).toBe(false)
    const channel = wrapper.getComponent({ name: 'SoftwareUpdateChannelDialog' })
    expect(channel.props('open')).toBe(false)
    await openMenuItem(wrapper, 'updates-channel')
    expect(channel.props('open')).toBe(true)
    await openMenuItem(wrapper, 'updates-history')
    expect(historyOpened.count).toBe(1)
    wrapper.unmount()
  })
})
