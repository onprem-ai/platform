import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'
import { createPinia } from 'pinia'
import axios from 'axios'
import NodeCards from '@/components/NodeCards.vue'
import AddInferenceNodeDialog from '@/components/AddInferenceNodeDialog.vue'
import {
  computeDeviceFixture,
  driverFailedNvidiaDetectionFixture,
  fullyCapableNvidiaDetectionFixture,
  inferenceEngineDetectionsFixture,
  hardwareFingerprintProposalFixture,
  inferenceNodeInventoryEntryFixture,
  notPresentAmdDetectionFixture,
  notPresentIntelDetectionFixture,
  partiallyCapableAppleMetalDetectionFixture,
  unusableAppleMetalDetectionFixture,
} from '@/testing/inferenceNodeInventoryFixture'
import {
  GPU_UUID_A,
  GPU_UUID_B,
  inferenceNodeReplicaInventoryFixture,
  inferenceServiceInventoryFixture,
} from '@/testing/inferenceServiceInventoryFixture'
import { modelArtifactInventoryFixture } from '@/testing/modelArtifactInventoryFixture'
import { RouteNames } from '@/router/route-names'
import type { RemovedInferenceNode } from '@/utils/inferenceNodeApiCommands'
import type { ModelArtifactInventorySnapshot } from '@/stores/liveStats'
import type {
  InferenceNodeInventoryEntry,
  InferenceNodeOverview,
  InferenceNodeUsageHistorySnapshot,
} from '@/stores/liveStats'

// The test window (happy-dom) has no confirm(): each test that reaches a
// confirmation stubs it, and the stub is undone after the test
// (unstubGlobals in vitest.config.ts).
function stubConfirm() {
  const confirm = vi.fn<(message?: string) => boolean>()
  vi.stubGlobal('confirm', confirm)
  return confirm
}

// The version an operator is running is the first thing asked about a node, so it
// belongs on the card and not only one dialog deep. These tests pin it there and
// keep it read from the version the inference node itself reported.
// Everything the card reads out of the store, and nothing else: it renders what
// the `inference_node_inventory` channel pushed and never subscribes itself.
const liveStats = reactive({
  inferenceNodeInventory: null as unknown,
  inferenceServiceInventory: null as unknown,
  modelArtifactInventory: null as ModelArtifactInventorySnapshot | null,
  inferenceNodeUsageHistory: null as InferenceNodeUsageHistorySnapshot | null,
  softwareUpdateNotices: [] as Array<{
    inference_node_id: string
    phase: string
    message: string
    occurred_at: string
  }>,
})

// The card reads the store directly: subscription ownership lives in the page
// that owns the route, so a card must never subscribe or unsubscribe itself.
vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStatsStore: () => liveStats,
  useLiveStream: () => liveStats,
}))
vi.mock('@/stores/auth', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/auth')>()),
  useAuthStore: () => ({ can: () => true, currentUser: null }),
}))
vi.mock('@/router', () => ({ useRouter: () => ({ push: vi.fn() }) }))
const routerPush = vi.fn()
const routerReplace = vi.fn()
// The page's address: the tab and the name search are read from it and written back.
const currentRoute = reactive<{ name: string, params: Record<string, string>, query: Record<string, string> }>(
  { name: 'servers', params: {}, query: {} },
)
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRouter: () => ({ push: routerPush, replace: routerReplace }),
  useRoute: () => currentRoute,
}))
vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

function withInferenceNodes(...entries: InferenceNodeInventoryEntry[]): void {
  liveStats.inferenceNodeInventory = {
    generated_at: '2026-09-07T09:00:00Z',
    inference_nodes_by_id: Object.fromEntries(
      entries.map((entry) => [entry.inference_node_id, entry]),
    ),
  }
}

/** Every wrapper this file mounts, unmounted after each test while the DOM
 * still exists. The card schedules component updates from async flows (the
 * deploy-profile fetch, inventory watchers); a wrapper left mounted until
 * environment teardown lets one of those updates run after happy-dom has
 * started nulling the document, which surfaces as Vue's "Cannot read
 * properties of null (reading 'nextSibling')" teardown TypeError and fails
 * the whole run on an otherwise green suite. */
type MountedCards = VueWrapper<InstanceType<typeof NodeCards>>

const mountedWrappers: MountedCards[] = []

function mountCards(
  usage: { windowMinutes: number | null; choices: number[] | null } = { windowMinutes: 5, choices: [3, 5, 10, 15] },
): MountedCards {
  const wrapper = mount(NodeCards, {
    props: {
      active: true,
      usageWindowMinutes: usage.windowMinutes,
      usageWindowMinutesChoices: usage.choices,
    },
    attachTo: document.body,
    global: {
      plugins: [createPinia()],
      stubs: {
        RouterLink: { props: ['to'], template: '<a><slot /></a>' },
        ModelArtifactsPanel: { props: ['inferenceNodeId'], template: '<div />' },
        InferenceServiceReplicaList: { props: ['inferenceNodeId'], template: '<div />' },
        // A `true` stub would inherit the DOM element's own read-only `nodeName`,
        // which both dialogs legitimately pass as a prop.
        HardwareInventoryDialog: { props: ['open', 'nodeName'], template: '<div />' },
        AddInferenceNodeDialog: { props: ['open', 'addBackNodeName'], template: '<div />' },
        // The charts draw with unovis, which needs a real layout engine; the
        // card's job is to hand them the right series, which the props pin.
        Sparkline: {
          name: 'Sparkline',
          props: ['data', 'secondaryData', 'xDomain', 'dataStep', 'label', 'secondaryLabel'],
          // The actions slot is the chart's header menu (the time window).
          template: '<div data-testid="sparkline-stub"><slot name="actions" /></div>',
        },
        GpuUsageChart: {
          name: 'GpuUsageChart',
          props: ['powerData', 'gpus', 'powerYMax', 'xDomain', 'dataStep', 'windowMinutes', 'windowMinutesChoices', 'testId'],
          template: '<div data-testid="gpu-usage-chart-stub" />',
        },
        // The app's TooltipProvider lives in App.vue, outside this component.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
      },
    },
  })
  mountedWrappers.push(wrapper)
  return wrapper
}

afterEach(() => {
  while (mountedWrappers.length > 0) {
    mountedWrappers.pop()?.unmount()
  }
  document.body.innerHTML = ''
})

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

/** Click a problem line's alert icon (the shared InfoHint) and return the dialog
 * that opens with the control plane's complete sentence. */
async function openProblemDialog(wrapper: { get: (selector: string) => { trigger: (event: string) => Promise<void> } }, openTestId: string): Promise<HTMLElement> {
  await wrapper.get(`[data-testid="${openTestId}"]`).trigger('click')
  await settle()
  const dialog = document.body.querySelector<HTMLElement>('[role="dialog"]')
  expect(dialog).not.toBeNull()
  return dialog!
}

/** What the Removed list's request answers in the current test. */
let removedNodes: RemovedInferenceNode[] = []

async function mountCardsWithSettle(
  usage?: { windowMinutes: number | null; choices: number[] | null },
) {
  const wrapper = mountCards(usage)
  await settle()
  return wrapper
}

beforeEach(() => {
  // The card's one GET is the shared deploy-profile list (the logos). The default
  // answer must be the real response shape -- an empty `deploy_profiles` array with
  // the catalog statuses and the filter options -- because a broken answer makes the
  // list's read fail and the cards show that failure.
  vi.mocked(axios.get).mockReset().mockImplementation(async (url: string) =>
    // The Removed list reads the inference node list; everything else here is the
    // deploy-profile list.
    url === '/api/v1/inference-nodes/list'
      ? { data: { inference_nodes: removedNodes } }
      : { data: { deploy_profiles: [], errors: [], catalogs: [], filter_options: {} } },
  )
  removedNodes = []
  withInferenceNodes(inferenceNodeInventoryEntryFixture())
  liveStats.inferenceNodeUsageHistory = null
  liveStats.modelArtifactInventory = null
  routerPush.mockReset()
  routerReplace.mockReset()
  currentRoute.params = {}
  currentRoute.query = {}
  localStorage.clear()
})

function usageHistorySnapshot(
  overrides: Partial<InferenceNodeUsageHistorySnapshot> = {},
): InferenceNodeUsageHistorySnapshot {
  return {
    generated_at: '2026-09-07T09:00:00Z',
    window_minutes: 15,
    window_minutes_choices: [3, 5, 10, 15],
    default_window_minutes: 5,
    window_start_timestamp: 1000,
    window_end_timestamp: 1900,
    step_seconds: 5,
    inference_nodes_by_id: {
      'node-1': {
        inference_node_id: 'node-1',
        cpu_utilization_percent: [{ timestamp: 1895, value: 12 }],
        memory_utilization_percent: [{ timestamp: 1895, value: 40 }],
        gpu_power_usage_watts: [{ timestamp: 1895, value: 612 }],
        gpu_power_axis_maximum_watts: 700,
        gpus: [
          {
            gpu_uuid: 'GPU-a',
            gpu_label: 'GPU 0',
            temperature_celsius: [{ timestamp: 1895, value: 34 }],
            utilization_percent: [{ timestamp: 1895, value: 77 }],
            sm_utilization_percent: [],
            memory_bandwidth_utilization_percent: [],
          },
        ],
        replica_gpus: [],
        containers: [],
      },
    },
    error: null,
    ...overrides,
  }
}

describe('the inference node usage charts', () => {
  it('live in the Load tab, right after Work', async () => {
    const wrapper = await mountCardsWithSettle()

    const strip = wrapper.get('[data-testid="servers-detail-tabs"]').element
    const tabNames = [...(strip?.querySelectorAll('[role="tab"]') ?? [])]
      .map(tab => tab.textContent?.trim())
    expect(tabNames).toEqual(['Work', 'Load', 'Machine', 'Config'])
    const panel = wrapper.get('[data-testid="tab-panel-load-node-1"]')
    expect(panel.find('[data-testid="node-usage-charts-node-1"]').exists()).toBe(true)
    // Closed by default: the page opens on Work.
    expect((panel.element as HTMLElement).hidden).toBe(true)

    await wrapper.get('[data-testid="tab-load"]').trigger('mousedown', { button: 0 })
    await settle()
    expect((wrapper.get('[data-testid="tab-panel-load-node-1"]').element as HTMLElement).hidden)
      .toBe(false)
  })

  it('hand each chart the node\'s own series and the window the control plane stated', async () => {
    liveStats.inferenceNodeUsageHistory = usageHistorySnapshot()
    const wrapper = await mountCardsWithSettle()

    const hostChart = wrapper.getComponent({ name: 'Sparkline' })
    expect(hostChart.props('data')).toEqual([{ timestamp: 1895, value: 40 }])
    expect(hostChart.props('secondaryData')).toEqual([{ timestamp: 1895, value: 12 }])
    expect(hostChart.props('label')).toBe('RAM')
    expect(hostChart.props('secondaryLabel')).toBe('CPU')
    expect(hostChart.props('xDomain')).toEqual([1000, 1900])
    expect(hostChart.props('dataStep')).toBe(5)

    const gpuChart = wrapper.getComponent({ name: 'GpuUsageChart' })
    expect(gpuChart.props('powerData')).toEqual([{ timestamp: 1895, value: 612 }])
    expect(gpuChart.props('powerYMax')).toBe(700)
    expect(gpuChart.props('gpus')).toHaveLength(1)
    expect(gpuChart.props('xDomain')).toEqual([1000, 1900])
  })

  it('are drawn empty for a node with nothing measured, never hidden', async () => {
    liveStats.inferenceNodeUsageHistory = usageHistorySnapshot({ inference_nodes_by_id: {} })
    const wrapper = await mountCardsWithSettle()

    expect(wrapper.getComponent({ name: 'Sparkline' }).props('data')).toEqual([])
    expect(wrapper.getComponent({ name: 'GpuUsageChart' }).props('powerData')).toEqual([])
  })

  it('offer the windows the page was handed in the chart menu and ask for the one picked', async () => {
    const wrapper = await mountCardsWithSettle({ windowMinutes: 5, choices: [3, 5, 10, 15] })

    // No row of window buttons above the cards: the choice is in the chart's menu.
    expect(wrapper.find('[data-testid="usage-chart-window"]').exists()).toBe(false)
    const trigger = wrapper.get('[data-testid="usage-chart-window-node-1"]')
    expect(trigger.attributes('disabled')).toBeUndefined()
    trigger.element.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await flushPromises()

    const items = ['3', '5', '10', '15'].map(
      minutes => document.body.querySelector<HTMLElement>(`[data-testid="usage-chart-window-node-1-${minutes}"]`)!,
    )
    expect(items.map(item => item.textContent?.trim())).toEqual(['3 min', '5 min', '10 min', '15 min'])
    expect(items[1]!.getAttribute('data-state')).toBe('checked')

    items[2]!.click()
    await flushPromises()
    expect(wrapper.emitted('select-usage-window')).toEqual([[10]])
  })

  it('draw the window menu disabled with the reason before the first snapshot', async () => {
    const wrapper = await mountCardsWithSettle({ windowMinutes: null, choices: null })

    const trigger = wrapper.get('[data-testid="usage-chart-window-node-1"]')
    expect(trigger.attributes('disabled')).toBeDefined()
    expect(trigger.attributes('aria-label')).toBe('The usage charts are still loading.')
  })

  it('show the reason when the metrics store could not be read', async () => {
    liveStats.inferenceNodeUsageHistory = usageHistorySnapshot({
      inference_nodes_by_id: {},
      error: {
        code: 'metrics-store-unavailable',
        message: 'The usage charts could not be updated because the metrics store did not answer (ConnectError): connection refused.',
        retryable: true,
        context: {},
      },
    })
    const wrapper = await mountCardsWithSettle()

    expect(wrapper.get('[data-testid="node-usage-charts-error-node-1"]').text())
      .toContain('connection refused')
  })
})

describe('the inference node card', () => {
  it('shows the API gateway connection and its complete failure reason', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.inference_gateway_connection = {
      kind: 'CONNECTION_KIND_INFERENCE_GATEWAY',
      phase: 'CONNECTION_PHASE_FAILED',
      endpoint: 'grpcs://gateway.example:8452',
      changed_at: '2026-09-08T12:00:00Z',
      error: {
        code: 'inference-gateway-connection-failed',
        message: 'Connection refused by gateway.example:8452',
        retryable: true,
        context: {},
      },
    }
    withInferenceNodes(entry)
    const wrapper = mountCards()
    await settle()
    // The connectivity box's mark: the cross of a failed connection, with no
    // address of its own (the box shows the one control-plane address once).
    const row = wrapper.get('[data-testid="connection-api-gateway-node-1"]')
    expect(row.text()).toContain('✗')
    expect(row.text()).not.toContain('grpcs://gateway.example:8452')
    // The mark's tooltip carries the phase in words and the complete reason.
    expect(row.attributes('title')).toContain('Connection refused by gateway.example:8452')
    // The identity row names the failure; its complete reason is one click away.
    expect(wrapper.get('[data-testid="node-reported-error-api-gateway-node-1"]').text())
      .toBe('API gateway connection failed')
    const dialog = await openProblemDialog(wrapper, 'node-reported-error-api-gateway-open-node-1')
    expect(dialog.textContent).toContain('Connection refused by gateway.example:8452')
  })

  it('shows the one control-plane address once and a status mark per connection', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.management_connection = {
      kind: 'CONNECTION_KIND_MANAGEMENT',
      phase: 'CONNECTION_PHASE_CONNECTED',
      endpoint: 'grpcs://control-plane.internal:443',
      changed_at: '2026-09-08T12:00:00Z',
    }
    entry.overview.inference_gateway_connection = {
      kind: 'CONNECTION_KIND_INFERENCE_GATEWAY',
      phase: 'CONNECTION_PHASE_CONNECTED',
      endpoint: 'grpcs://control-plane.internal:443',
      changed_at: '2026-09-08T12:00:00Z',
    }
    entry.overview.victoria_metrics_connection = {
      kind: 'CONNECTION_KIND_VICTORIA_METRICS',
      phase: 'CONNECTION_PHASE_FAILED',
      endpoint: 'https://control-plane.internal:443/inference-node/v1/connect/metrics',
      changed_at: '2026-09-08T12:00:00Z',
      error: {
        code: 'vmagent-process-failed',
        message: 'vmagent exited with status 1',
        retryable: true,
        context: {},
      },
    }
    entry.overview.file_transfers_connection = {
      kind: 'CONNECTION_KIND_FILE_TRANSFERS',
      phase: 'CONNECTION_PHASE_CONNECTED',
      endpoint: 'control-plane.internal:443',
      changed_at: '2026-09-08T12:00:00Z',
    }
    withInferenceNodes(entry)
    const wrapper = mountCards()
    await settle()

    const machinePanel = wrapper.get('[data-testid="tab-panel-machine-node-1"]').text()
    expect(machinePanel).toContain('Connectivity:')

    // Every connection dials the same control-plane address: one line shows it.
    const connectivity = wrapper.get('[data-testid="node-connectivity-node-1"]').text()
    expect(wrapper.get('[data-testid="control-plane-address-node-1"]').text())
      .toContain('grpcs://control-plane.internal:443')
    expect(connectivity.split('control-plane.internal').length - 1).toBe(1)
    expect(connectivity).not.toContain('/connect/metrics')

    // Each connection keeps its own mark, because each can fail on its own.
    // The Control-plane mark is the control plane's own session view.
    expect(wrapper.get('[data-testid="connection-control-plane-node-1"]').text()).toContain('✓')
    expect(wrapper.get('[data-testid="connection-api-gateway-node-1"]').text()).toContain('✓')
    expect(wrapper.get('[data-testid="connection-file-transfers-node-1"]').text()).toContain('✓')
    const metrics = wrapper.get('[data-testid="connection-metrics-node-1"]')
    expect(metrics.text()).toContain('✗')
    expect(metrics.attributes('title')).toContain('vmagent exited with status 1')
  })

  it('keeps GPU health monitoring out of the connectivity box', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.gpu_health_monitoring_state = 'running'
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const connectivity = wrapper.get('[data-testid="node-connectivity-node-1"]')
    expect(connectivity.text()).not.toContain('GPU health monitoring')
    expect(connectivity.find('[data-testid="gpu-health-monitoring-node-1"]').exists()).toBe(false)
  })

  it('always draws the fallback address line, with the control plane sentence or the absence marker', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    withInferenceNodes(entry)
    let wrapper = mountCards()
    await settle()
    expect(wrapper.get('[data-testid="control-plane-address-fallback-node-1"]').text()).toContain('N/A')
    wrapper.unmount()

    const sentence = 'Connected through 192.168.0.10:443, an address it used before, because the announced '
      + 'control-plane address 203.0.113.7:443 has not been reachable since 2026-10-08 09:30 UTC. '
      + 'Check the control-plane address for inference nodes under Configuration.'
    entry.overview.control_plane_address_fallback = sentence
    withInferenceNodes(entry)
    wrapper = mountCards()
    await settle()
    expect(wrapper.get('[data-testid="control-plane-address-fallback-node-1"]').text()).toContain(sentence)
  })

  it('shows the observed LAN and public addresses, and says when there is none', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    withInferenceNodes(entry)
    let wrapper = mountCards()
    await settle()
    expect(wrapper.get('[data-testid="observed-lan-address-node-1"]').text()).toContain('Not connected')
    expect(wrapper.get('[data-testid="observed-public-address-node-1"]').text()).toContain('Not observed')
    wrapper.unmount()

    entry.overview.observed_lan_address = '192.168.0.147'
    entry.overview.observed_public_address = {
      address: '198.51.100.20',
      observed_at: '2026-09-26T10:00:00Z',
    }
    withInferenceNodes(entry)
    wrapper = mountCards()
    await settle()
    expect(wrapper.get('[data-testid="observed-lan-address-node-1"]').text()).toContain('192.168.0.147')
    const publicAddress = wrapper.get('[data-testid="observed-public-address-node-1"]').text()
    expect(publicAddress).toContain('198.51.100.20')
    expect(publicAddress).toContain('observed')
  })

  it.each([
    ['downloading', 'Updating'],
    ['verifying', 'Updating'],
    ['installing', 'Updating'],
    ['switching', 'Restarting'],
    ['healthy', 'Updated'],
    ['rolled-back', 'Rolled back'],
    ['failed', 'Update failed'],
  ])('shows the %s phase as %s beside the node version', async (phase, label) => {
    liveStats.softwareUpdateNotices = [{
      inference_node_id: 'node-1', phase, message: 'Update progress', occurred_at: new Date().toISOString(),
    }]
    try {
      const wrapper = await mountCardsWithSettle()
      expect(wrapper.get('[data-testid="software-update-phase-node-1"]').text()).toBe(label)
    } finally {
      liveStats.softwareUpdateNotices = []
    }
  })

  it('shows the version the inference node reported, labelled, in the Software section', async () => {
    const wrapper = mountCards()
    await settle()

    const card = wrapper.get('[data-testid="inference-node-version-node-1"]').text()
    expect(card).toContain('Inference node version')
    expect(card).toContain('v1.4.2')
    // The version card sits at the top of the Software section, beside the
    // operating system card — the header keeps identity only.
    const runtime = wrapper.get('[data-testid="inference-engines-node-1"]').text()
    expect(runtime).toContain('Inference node version')
  })

  it('names the node by the hostname it reports, not by its id', async () => {
    const wrapper = mountCards()
    await settle()

    expect(wrapper.text()).toContain('gpu-host-01')
    expect(wrapper.text()).not.toContain('node-1')
  })

  it('names the node by the name the control plane derives, never by a stale hostname', async () => {
    // A nickname wins over the hostname; the control plane says so in display_name, and
    // the card shows exactly that.
    const first = inferenceNodeInventoryEntryFixture()
    first.overview = {
      ...first.overview,
      display_name: 'lab-host',
      nickname: 'lab-host',
      hostname: 'host-a',
    }
    withInferenceNodes(first)
    const wrapper = mountCards()
    await settle()

    const identity = wrapper.get('[data-testid="node-identity-node-1"]').text()
    expect(identity).toContain('lab-host')
    expect(identity).not.toContain('host-a')
  })

  it('carries the operating system\'s logo beside the hostname, and none when the node reported no operating system', async () => {
    const second = inferenceNodeInventoryEntryFixture()
    second.inference_node_id = 'node-2'
    second.overview = {
      ...second.overview,
      inference_node_id: 'node-2',
      display_name: 'gpu-host-02',
      hostname: 'gpu-host-02',
      hardware_inventory: {
        ...second.overview.hardware_inventory!,
        // Every field null: the node reported an inventory but no operating
        // system, so there is no logo to show for it.
        operating_system: {
          id: null,
          name: null,
          version: null,
          build_id: null,
          architecture: null,
          description: null,
          kernel_name: null,
          kernel_version: null,
          libc_name: null,
          libc_version: null,
          machine_id: null,
        },
      },
    }
    withInferenceNodes(inferenceNodeInventoryEntryFixture(), second)

    const wrapper = mountCards()
    await settle()

    expect(wrapper.find('img[alt="Ubuntu logo"]').exists()).toBe(true)
    // A node that reported no operating system renders no logo at all — the
    // reported node carries it beside its hostname and in its operating
    // system card, and the unreported one neither.
    const logos = wrapper.findAll('img[alt$=" logo"]')
    expect(logos.length).toBe(2)
  })

  it('shows one tab strip above the cards; with /servers/none no tab is selected', async () => {
    currentRoute.params = { tab: 'none' }
    const wrapper = mountCards()
    await settle()

    // The identity row is the card: hostname, logo, status. The tab strip
    // sits above every card, outside them; with /servers/none (collapsed)
    // no tab is selected and the fleet reads as a scannable list of rows.
    expect(wrapper.text()).toContain('gpu-host-01')
    const strip = wrapper.get('[data-testid="servers-detail-tabs"]').element
    const identity = wrapper.get('[data-testid="node-identity-node-1"]').element
    expect(identity.contains(strip)).toBe(false)
    for (const tab of ['load', 'work', 'machine'] as const) {
      expect(wrapper.get(`[data-testid="tab-${tab}"]`).attributes('data-state'))
        .toBe('inactive')
      expect(wrapper.find<HTMLElement>(`[data-testid="tab-panel-${tab}-node-1"]`).element.hidden).toBe(true)
    }
    // No tab selected: the arrow points down, to open the details.
    expect(wrapper.find('[data-testid="servers-detail-toggle-down"]').exists()).toBe(true)
  })

  it('opens on the Work tab the first time, and keeps the tab in the address', async () => {
    const wrapper = mountCards()
    await settle()
    expect(wrapper.get('[data-testid="tab-work"]').attributes('data-state')).toBe('active')
    expect(wrapper.find<HTMLElement>('[data-testid="tab-panel-work-node-1"]').element.hidden).toBe(false)
    // Opening changes nothing in the address.
    expect(routerReplace).not.toHaveBeenCalled()

    await wrapper.get('[data-testid="tab-load"]').trigger('mousedown', { button: 0 })
    await settle()
    expect(routerReplace).toHaveBeenLastCalledWith({ name: 'servers', params: { tab: 'load' }, query: {} })

    await wrapper.get('[data-testid="servers-detail-toggle"]').trigger('click')
    await settle()
    expect(routerReplace).toHaveBeenLastCalledWith({ name: 'servers', params: { tab: 'none' }, query: {} })
  })

  it('opens on the tab chosen last when the address names none', async () => {
    const first = mountCards()
    await settle()
    await first.get('[data-testid="tab-config"]').trigger('mousedown', { button: 0 })
    await settle()
    first.unmount()

    // Back on the page from another one: no tab in the path.
    currentRoute.params = {}
    const second = mountCards()
    await settle()
    expect(second.get('[data-testid="tab-config"]').attributes('data-state')).toBe('active')

    // Collapsed is remembered too: the next visit opens with no tab.
    await second.get('[data-testid="servers-detail-toggle"]').trigger('click')
    await settle()
    second.unmount()
    const third = mountCards()
    await settle()
    for (const tab of ['work', 'load', 'machine', 'config'] as const) {
      expect(third.get(`[data-testid="tab-${tab}"]`).attributes('data-state')).toBe('inactive')
    }
  })

  it('lets the address win over the tab chosen last', async () => {
    localStorage.setItem('servers-detail-tab', 'config')
    currentRoute.params = { tab: 'load' }
    const wrapper = mountCards()
    await settle()
    expect(wrapper.get('[data-testid="tab-load"]').attributes('data-state')).toBe('active')
  })

  it('opens the tab the address names, and the default for one it does not know', async () => {
    currentRoute.params = { tab: 'config' }
    const wrapper = mountCards()
    await settle()
    expect(wrapper.get('[data-testid="tab-config"]').attributes('data-state')).toBe('active')

    currentRoute.params = { tab: 'no-such-tab' }
    await settle()
    expect(wrapper.get('[data-testid="tab-work"]').attributes('data-state')).toBe('active')
  })

  it('filters the servers by name, keeps the search in the address, and says when none matches', async () => {
    const second = inferenceNodeInventoryEntryFixture()
    second.inference_node_id = 'node-2'
    second.overview = {
      ...second.overview,
      inference_node_id: 'node-2',
      display_name: 'lab-box',
      nickname: 'lab-box',
      hostname: 'gpu-host-02',
    }
    withInferenceNodes(inferenceNodeInventoryEntryFixture(), second)
    currentRoute.query = { search: 'LAB' }
    const wrapper = mountCards()
    await settle()

    // The search reads the address, ignores case, and matches the nickname.
    expect((wrapper.get('[data-testid="servers-search"]').element as HTMLInputElement).value).toBe('LAB')
    expect(wrapper.find('[data-testid="node-identity-node-2"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="node-identity-node-1"]').exists()).toBe(false)

    // The hostname matches too.
    await wrapper.get('[data-testid="servers-search"]').setValue('gpu-host-02')
    await settle()
    expect(routerReplace).toHaveBeenLastCalledWith({ name: 'servers', params: { tab: 'work' }, query: { search: 'gpu-host-02' } })
    expect(wrapper.find('[data-testid="node-identity-node-2"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="node-identity-node-1"]').exists()).toBe(false)

    await wrapper.get('[data-testid="servers-search"]').setValue('nothing-like-this')
    await settle()
    expect(wrapper.get('[data-testid="servers-search-no-match"]').text()).toContain('nothing-like-this')

    // Cleared: every server again, and the parameter leaves the address.
    await wrapper.get('[data-testid="servers-search"]').setValue('')
    await settle()
    expect(routerReplace).toHaveBeenLastCalledWith({ name: 'servers', params: { tab: 'work' }, query: {} })
    expect(wrapper.find('[data-testid="node-identity-node-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="node-identity-node-2"]').exists()).toBe(true)
  })

  it('selecting a tab shows its panel; the other stays mounted and hidden', async () => {
    const wrapper = mountCards()
    await settle()

    // The tabs activate on mousedown (the first half of a real click).
    await wrapper.get('[data-testid="tab-work"]').trigger('mousedown')
    await settle()

    expect(wrapper.get('[data-testid="tab-work"]').attributes('data-state')).toBe('active')
    expect(wrapper.find<HTMLElement>('[data-testid="tab-panel-work-node-1"]').element.hidden).toBe(false)
    // Both panels stay mounted with the unselected one hidden, so the
    // whole card is one DOM regardless of the selected tab.
    expect(wrapper.find<HTMLElement>('[data-testid="tab-panel-machine-node-1"]').element.hidden).toBe(true)

    // The Work tab carries deployments and storage side by side.
    const modelsPanel = wrapper.get('[data-testid="tab-panel-work-node-1"]').text()
    expect(modelsPanel).toContain('Deployed models:')
    // Storage lives in ModelArtifactsPanel (stubbed here, with its own
    // headings); the card adds no link below it.
    expect(modelsPanel).not.toContain('All downloads')
  })

  it('lays the Machine tab out as Hardware on the left and Software on the right', async () => {
    const wrapper = mountCards()
    await settle()
    await wrapper.get('[data-testid="tab-machine"]').trigger('mousedown')
    await settle()
    const [left, right] = wrapper.get('[data-testid="tab-panel-machine-node-1"] .grid').element.children
    // Left: the machine itself, its load, its GPUs.
    expect(left.getAttribute('data-testid')).toBe('machine-hardware-node-1')
    expect(left.textContent).toMatch(/^\s*Hardware:/)
    expect(left.textContent).toContain('CPU')
    expect(left.textContent).toContain('RAM')
    for (const software of ['Software:', 'Operating system', 'Inference node version', 'Connectivity:', 'Container runtime']) {
      expect(left.textContent).not.toContain(software)
    }
    // Right: what runs on it and what it reaches.
    expect(right.getAttribute('data-testid')).toBe('machine-software-node-1')
    expect(right.textContent).toMatch(/^\s*Software:/)
    for (const software of ['Operating system', 'Inference node version', 'Connectivity:', 'Container runtime']) {
      expect(right.textContent).toContain(software)
    }
    expect(right.textContent).not.toContain('Hardware:')
    expect(right.textContent).not.toContain('RAM')
  })

  it('shows each filesystem in a Storage box beside CPU and RAM, with its details behind the info icon', async () => {
    const wrapper = await mountCardsWithSettle()
    const storage = wrapper.get('[data-testid="storage-node-1"]')
    // Beside CPU and RAM, in the Hardware column.
    expect(wrapper.get('[data-testid="machine-hardware-node-1"]').find('[data-testid="storage-node-1"]').exists()).toBe(true)
    expect(storage.text()).toMatch(/^Storage/)

    // One line per filesystem, by the mount point it is read by.
    const data = wrapper.get('[data-testid="storage-filesystem-node-1-/persistent"]')
    expect(data.text()).toContain('/persistent')
    expect(data.text()).toContain('68% · 556 GB of 824 GB')
    expect(wrapper.get('[data-testid="storage-filesystem-node-1-/"]').text()).toContain('41%')
    expect(storage.findAll('li')).toHaveLength(3)

    // The rest behind the info icon: device, type, disk, and the other
    // mount points of the same filesystem.
    const details = data.get('[data-testid="tooltip-content"]').text()
    expect(details).toContain('Device: /dev/mapper/vg-data')
    expect(details).toContain('Filesystem: xfs')
    expect(details).toContain('Disk: nvme0n1 (WD_BLACK SN7100 1TB), 1.0 TB, NVME')
    expect(details).toContain('268 GB available')
    expect(details).toContain('/var/lib/kubelet/pods/abc/volumes/x')
  })

  it('says a filesystem was not measured, with the reason, never 0%', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.stats!.host.filesystem_usage[2] = {
      device: '/dev/mapper/vg-data', total_bytes: 0, used_bytes: 0, available_bytes: 0, used_percent: 0,
      error: {
        code: 'inference-node-filesystem-usage-unreadable',
        message: 'could not measure the filesystem on /dev/mapper/vg-data: /persistent: permission denied',
        retryable: true,
        context: {},
      },
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const data = wrapper.get('[data-testid="storage-filesystem-node-1-/persistent"]')
    expect(data.text()).toContain('not measured')
    expect(data.text()).not.toContain('0%')
    // Grey like the rest of the box, not a warning colour.
    const notMeasured = data.findAll('span').find((span) => span.text() === 'not measured')!
    expect(notMeasured.classes().some((name) => name.startsWith('text-amber'))).toBe(false)
    expect(data.get('[data-testid="tooltip-content"]').text()).toContain('/persistent: permission denied')
  })

  it('names a Kubernetes volume shortly, with its pod path behind the info icon', async () => {
    const podPath = '/var/lib/kubelet/pods/d93f448d-28ed-4ac8-9ada-cae2bb758a53/volumes/kubernetes.io~csi/pvc-46be18c8-3a1c-4618-99ea-4759252cb3d9/mount'
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.hardware_inventory!.filesystems.push({
      device: '/dev/dm-9', type: 'ext4', mount_point: podPath, other_mount_points: [],
      read_only: false, disk_name: 'nvme0n1', kubernetes_volume_name: 'pvc-46be18c8-3a1c-4618-99ea-4759252cb3d9',
    })
    entry.stats!.host.filesystem_usage.push({
      device: '/dev/dm-9', total_bytes: 0, used_bytes: 0, available_bytes: 0, used_percent: 0,
      error: {
        code: 'inference-node-filesystem-usage-unreadable',
        message: `could not measure the filesystem on /dev/dm-9: ${podPath}: permission denied`,
        retryable: true,
        context: {},
      },
    })
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const line = wrapper.get(`[data-testid="storage-filesystem-node-1-${podPath}"]`)
    const [visible, details] = [line.find('.font-mono').text(), line.get('[data-testid="tooltip-content"]').text()]
    expect(visible).toBe('Kubernetes volume pvc-46be18c8')
    expect(line.text()).toContain('not measured')
    expect(details).toContain(`Mounted at: ${podPath}`)
  })

  it('draws a GPU\'s memory with the values bright and the words muted', async () => {
    const wrapper = await mountCardsWithSettle()
    const memory = wrapper.get(`[data-testid="gpu-memory-${GPU_UUID_A}"]`)
    expect(memory.classes()).toContain('text-muted-foreground')
    const values = memory.findAll('.text-foreground').map((value) => value.text())
    expect(values).toHaveLength(3)
    expect(values[2]).toBe('96 GiB')
    // The words stay in the muted line, outside the bright values.
    expect(values.some((value) => /used|allocated|total/.test(value))).toBe(false)
    expect(memory.text()).toMatch(/used \/ .* allocated \/ 96 GiB total$/)
  })

  it('shows a dependency that was not detected in a few grey words, its reason behind the info icon', async () => {
    withInferenceNodes(inferenceNodeInventoryEntryFixture(undefined, undefined, [fullyCapableNvidiaDetectionFixture()]))
    const wrapper = await mountCardsWithSettle()
    const state = wrapper.get('[data-testid="hardware-dependency-state-cuda-toolkit-node-1"]')
    expect(state.find('.truncate').text()).toBe('not detected')
    expect(state.classes()).toContain('text-muted-foreground')
    expect(state.classes().some((name) => name.startsWith('text-amber'))).toBe(false)
    expect(state.find('[data-testid="hardware-dependency-reason-cuda-toolkit-node-1"]').exists()).toBe(true)
    expect(state.get('[data-testid="tooltip-content"]').text().length).toBeGreaterThan(0)
  })

  it('marks a vendor whose hardware cannot be used in orange, and says Not supported with the reason behind the info icon', async () => {
    const amd = notPresentAmdDetectionFixture()
    const reason = 'AMD GPU hardware was found in this machine, but this release does not include the AMD (ROCm) detection chain yet'
    amd.overall = 'hardware_present_but_unusable'
    amd.devices = [{
      device_identifier: '0000:0a:00.0', vendor: 'amd', model_name: '', pci_identifier: '1002:13c0',
      gpu_core_count: 0, usability: 'not_supported', usability_detail: reason,
    }]
    withInferenceNodes(inferenceNodeInventoryEntryFixture(undefined, undefined, [fullyCapableNvidiaDetectionFixture(), amd]))
    const wrapper = await mountCardsWithSettle()

    const mark = wrapper.get('[data-testid="hardware-check-amd-node-1"] .font-medium')
    expect(mark.text()).toBe('✓ 1x (not usable)')
    expect(mark.classes()).toContain('text-orange-600')

    const subline = wrapper.get('[data-testid="hardware-provider-subline-amd-node-1"]')
    expect(subline.find('.truncate').text()).toBe('Not supported')
    expect(subline.get('[data-testid="tooltip-content"]').text()).toBe(reason)
  })

  it('gives a provider that does not apply here its short line: macOS only, the reason behind the info icon', async () => {
    const reason = 'Apple Metal applies on macOS only (Apple GPUs exist only in Macs), and this machine runs Linux'
    const apple = unusableAppleMetalDetectionFixture()
    apple.overall = 'not_applicable'
    apple.not_applicable_reason = reason
    withInferenceNodes(inferenceNodeInventoryEntryFixture(undefined, undefined, [fullyCapableNvidiaDetectionFixture(), apple]))
    const wrapper = await mountCardsWithSettle()
    const subline = wrapper.get('[data-testid="hardware-provider-subline-apple-metal-node-1"]')
    expect(subline.find('.truncate').text()).toBe('macOS only')
    expect(subline.classes()).toContain('text-muted-foreground')
    expect(subline.get('[data-testid="tooltip-content"]').text()).toBe(reason)
  })

  it('draws CPU and RAM at one fixed width', async () => {
    const wrapper = await mountCardsWithSettle()
    for (const box of ['host-cpu-node-1', 'host-ram-node-1']) {
      expect(wrapper.get(`[data-testid="${box}"]`).classes()).toEqual(expect.arrayContaining(['w-56', 'shrink-0']))
    }
    // The value reads brighter than its label.
    expect(wrapper.get('[data-testid="host-cpu-value-node-1"]').text()).toBe('12%')
    expect(wrapper.get('[data-testid="host-cpu-value-node-1"]').classes()).toContain('text-foreground')
    expect(wrapper.get('[data-testid="host-ram-value-node-1"]').classes()).toContain('text-foreground')
  })

  it('draws the Storage box with N/A when the node reports no filesystems', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.hardware_inventory!.filesystems = []
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.get('[data-testid="storage-node-1"]').text()).toBe('StorageN/A')
  })

  it('switches tabs on click, and the arrow collapses the details and opens them again', async () => {
    currentRoute.params = { tab: 'none' }
    const wrapper = mountCards()
    await settle()
    // No tab open: the arrow points down.
    expect(wrapper.find('[data-testid="servers-detail-toggle-down"]').exists()).toBe(true)

    await wrapper.get('[data-testid="tab-machine"]').trigger('mousedown')
    await settle()
    expect(wrapper.get('[data-testid="tab-machine"]').attributes('data-state')).toBe('active')
    expect(wrapper.find<HTMLElement>('[data-testid="tab-panel-machine-node-1"]').element.hidden).toBe(false)
    expect(wrapper.find<HTMLElement>('[data-testid="tab-panel-work-node-1"]').element.hidden).toBe(true)

    // The Machine tab carries hardware and software side by side.
    const machinePanel = wrapper.get('[data-testid="tab-panel-machine-node-1"]').text()
    expect(machinePanel).toContain('Hardware:')
    expect(machinePanel).toContain('Software:')

    // The Config tab carries where the inference node keeps its files.
    await wrapper.get('[data-testid="tab-config"]').trigger('mousedown')
    await settle()
    expect(wrapper.get('[data-testid="tab-config"]').text()).toBe('Config')
    expect(wrapper.get('[data-testid="tab-config"]').attributes('data-state')).toBe('active')
    expect(wrapper.find<HTMLElement>('[data-testid="tab-panel-config-node-1"]').element.hidden).toBe(false)
    expect(wrapper.find<HTMLElement>('[data-testid="tab-panel-machine-node-1"]').element.hidden).toBe(true)
    const configPanel = wrapper.get('[data-testid="tab-panel-config-node-1"]').text()
    expect(configPanel).toContain('/var/lib/onprem-ai/inference-node')
    expect(configPanel).toContain('/var/lib/onprem-ai/inference-node/cached-file-sets')

    // The up arrow: no tab selected, every panel hidden — the state the card
    // started in.
    await wrapper.get('[data-testid="servers-detail-toggle"]').trigger('click')
    await settle()
    for (const tab of ['load', 'work', 'machine', 'config'] as const) {
      expect(wrapper.get(`[data-testid="tab-${tab}"]`).attributes('data-state'))
        .toBe('inactive')
      expect(wrapper.find<HTMLElement>(`[data-testid="tab-panel-${tab}-node-1"]`).element.hidden).toBe(true)
    }
    // Collapsed: the arrow points down, and opens the tab that was open last.
    expect(wrapper.find('[data-testid="servers-detail-toggle-down"]').exists()).toBe(true)
    await wrapper.get('[data-testid="servers-detail-toggle"]').trigger('click')
    await settle()
    expect(wrapper.get('[data-testid="tab-config"]').attributes('data-state')).toBe('active')
    expect(wrapper.find('[data-testid="servers-detail-toggle-up"]').exists()).toBe(true)

    // Selecting a tab works as before.
    await wrapper.get('[data-testid="tab-work"]').trigger('mousedown')
    await settle()
    expect(wrapper.get('[data-testid="tab-work"]').attributes('data-state')).toBe('active')
  })

  it('shows the operating system the inference node reported, in the Software section', async () => {
    const wrapper = mountCards()
    await settle()

    const row = wrapper.get('[data-testid="operating-system-node-1"]').text()
    expect(row).toContain('Operating system')
    expect(row).toContain('Ubuntu 24.04')
    // The kernel line is named, so it never reads as a second OS version.
    expect(row).toContain('Linux 6.17.0')
    // The operating system card lives on the Machine tab's runtime column.
    const machinePanel = wrapper.get('[data-testid="tab-panel-machine-node-1"]')
    expect(machinePanel.find('[data-testid="operating-system-node-1"]').exists()).toBe(true)
  })

  it('says when the inference node reported no container runtime', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.container_runtime = ''
    entry.overview.container_runtime_version = ''
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    const row = wrapper.get('[data-testid="container-runtime-node-1"]').text()
    expect(row).toContain('Container runtime')
    expect(row).toContain('Not supported')
  })

  it('shows one card per inference node, each with its own version', async () => {
    const second = inferenceNodeInventoryEntryFixture()
    second.inference_node_id = 'node-2'
    second.overview = {
      ...second.overview,
      inference_node_id: 'node-2',
      display_name: 'gpu-host-02',
      hostname: 'gpu-host-02',
      lifecycle_manager_version: 'v1.4.1',
      hardware_inventory: {
        ...second.overview.hardware_inventory!,
        compute_devices_by_id: {
          'gpu-0': computeDeviceFixture({ compute_device_id: 'gpu-0' }),
        },
      },
    }
    withInferenceNodes(inferenceNodeInventoryEntryFixture(), second)

    const wrapper = mountCards()
    await settle()

    expect(wrapper.text()).toContain('gpu-host-01')
    expect(wrapper.text()).toContain('gpu-host-02')
    expect(wrapper.text()).toContain('v1.4.1')
  })

  it('switches the tab of every card at once from the one strip above them', async () => {
    const second = inferenceNodeInventoryEntryFixture()
    second.inference_node_id = 'node-2'
    second.overview = { ...second.overview, inference_node_id: 'node-2', display_name: 'gpu-host-02' }
    withInferenceNodes(inferenceNodeInventoryEntryFixture(), second)
    const wrapper = mountCards()
    await settle()

    // One strip for the page, none inside the cards.
    expect(wrapper.findAll('[data-testid="servers-detail-tabs"]')).toHaveLength(1)

    await wrapper.get('[data-testid="tab-machine"]').trigger('mousedown')
    await settle()
    for (const nodeId of ['node-1', 'node-2']) {
      expect(wrapper.find<HTMLElement>(`[data-testid="tab-panel-machine-${nodeId}"]`).element.hidden).toBe(false)
      expect(wrapper.find<HTMLElement>(`[data-testid="tab-panel-work-${nodeId}"]`).element.hidden).toBe(true)
    }

    await wrapper.get('[data-testid="servers-detail-toggle"]').trigger('click')
    await settle()
    for (const nodeId of ['node-1', 'node-2']) {
      expect(wrapper.find<HTMLElement>(`[data-testid="tab-panel-machine-${nodeId}"]`).element.hidden).toBe(true)
    }
  })

  it('shows each GPU\'s compute capability, and no row for a GPU that did not report one', async () => {
    withInferenceNodes(inferenceNodeInventoryEntryFixture([
      computeDeviceFixture(),
      computeDeviceFixture({ compute_device_id: 'gpu-1', compute_capability: null }),
    ]))

    const wrapper = await mountCardsWithSettle()

    const rows = wrapper.text().match(/Compute capability12\.0/g) ?? []
    expect(rows).toHaveLength(1)
    expect(wrapper.text().match(/Compute capability/g) ?? []).toHaveLength(1)
  })

  it('shows each GPU\'s limits, link, fan and memory temperature, and N/A for what it did not report', async () => {
    const entry = inferenceNodeInventoryEntryFixture([
      computeDeviceFixture({
        power_limit_default_watts: 600,
        power_limit_settable_min_watts: 150,
        power_limit_settable_max_watts: 600,
        temperature_slowdown_celsius: 90,
        temperature_shutdown_celsius: 95,
        vbios_version: '98.02.2E.00.0B',
        sm_clock_max_megahertz: 3090,
        memory_clock_max_megahertz: 14001,
      }),
    ])
    entry.stats!.gpu_devices_by_id['gpu-0'] = {
      ...entry.stats!.gpu_devices_by_id['gpu-0'],
      power_limit_enforced_watts: 500,
      pcie_link_generation_current: 1,
      pcie_link_generation_max: 5,
      pcie_link_width_current: 16,
      pcie_link_width_max: 16,
      fan_speed_percent: null,
      performance_state: 0,
      memory_temperature_celsius: null,
    }
    withInferenceNodes(entry)

    const wrapper = await mountCardsWithSettle()
    const text = (name: string) => wrapper.get(`[data-testid="gpu-${name}-${GPU_UUID_A}"]`).text()

    expect(text('power-limit')).toBe('500 W')
    expect(wrapper.get(`[data-testid="gpu-power-limit-${GPU_UUID_A}"]`).attributes('title'))
      .toContain('Default 600 W, allowed range 150 W to 600 W')
    expect(text('pcie-link')).toBe('Gen1 x16 (max Gen5 x16)')
    expect(text('performance-state')).toBe('P0')
    expect(text('temperature-limits')).toBe('Slowdown 90°C / shutdown 95°C')
    expect(text('maximum-clocks')).toBe('SM 3090 MHz / memory 14001 MHz')
    expect(text('vbios')).toBe('98.02.2E.00.0B')
    // A passively cooled GDDR GPU reports neither: the rows stay, with the marker.
    expect(text('fan')).toBe('N/A')
    expect(text('memory-temperature')).toBe('N/A')
  })

  it('draws the GPU limit rows with N/A when the node reported none of them', async () => {
    withInferenceNodes(inferenceNodeInventoryEntryFixture([computeDeviceFixture()]))

    const wrapper = await mountCardsWithSettle()

    for (const name of ['power-limit', 'memory-temperature', 'fan', 'performance-state', 'vbios']) {
      expect(wrapper.get(`[data-testid="gpu-${name}-${GPU_UUID_A}"]`).text()).toBe('N/A')
    }
    expect(wrapper.get(`[data-testid="gpu-pcie-link-${GPU_UUID_A}"]`).text()).toBe('N/A N/A (max N/A N/A)')
  })

  it('shows how each GPU is attached and how the GPUs connect, as the node reported it', async () => {
    const entry = inferenceNodeInventoryEntryFixture([
      computeDeviceFixture({
        numa_node_ids: [0],
        cpu_affinity_list: '0-23',
        nvlink_link_count: 0,
        iommu_mode: 'passthrough',
      }),
      computeDeviceFixture({
        compute_device_id: 'gpu-1',
        provider_device_id: GPU_UUID_B,
        numa_node_ids: [1],
        cpu_affinity_list: '24-47',
        nvlink_link_count: 18,
        nvlink_active_link_count: 18,
        nvlink_version: '4.0',
        nvlink_active_links_to_nvswitch: 18,
        nvlink_active_links_to_gpu: 0,
        nvlink_fabric_state: 'completed',
        nvlink_fabric_health: 'healthy',
        iommu_mode: 'translated',
      }),
    ])
    entry.overview.hardware_inventory!.gpu_pair_connections = [{
      compute_device_id_a: 'gpu-0',
      compute_device_id_b: 'gpu-1',
      pcie_path: 'cpu-interconnect',
      nvlink_direct_link_count: 0,
      nvlink_through_nvswitch: false,
      p2p_read: 'chipset-not-supported',
      p2p_write: 'chipset-not-supported',
      p2p_atomics: 'not-supported',
      p2p_nvlink: 'not-supported',
      p2p_pcie: 'chipset-not-supported',
    }]
    withInferenceNodes(entry)

    const wrapper = await mountCardsWithSettle()
    const text = (name: string, uuid: string) => wrapper.get(`[data-testid="gpu-${name}-${uuid}"]`).text()

    expect(text('numa', GPU_UUID_A)).toBe('NUMA 0, CPUs 0-23')
    expect(text('nvlink', GPU_UUID_A)).toBe('None')
    expect(text('iommu', GPU_UUID_A)).toBe('Passthrough')
    expect(text('numa', GPU_UUID_B)).toBe('NUMA 1, CPUs 24-47')
    expect(text('nvlink', GPU_UUID_B)).toBe('18 of 18 links active, NVLink 4.0, to NVSwitch, fabric completed, healthy')
    expect(text('iommu', GPU_UUID_B)).toBe('Translated')
    const pair = wrapper.get('[data-testid="gpu-connection-gpu-0-gpu-1"]').text()
    expect(pair).toContain('GPU 0 and GPU 1')
    expect(pair).toContain('across NUMA nodes (SYS)')
    expect(pair).toContain('direct copies not allowed (chipset-not-supported)')
  })

  it('draws the GPU attachment rows and the connections box with N/A when the node reported none', async () => {
    withInferenceNodes(inferenceNodeInventoryEntryFixture([computeDeviceFixture()]))

    const wrapper = await mountCardsWithSettle()

    expect(wrapper.get(`[data-testid="gpu-numa-${GPU_UUID_A}"]`).text()).toBe('NUMA N/A, CPUs N/A')
    expect(wrapper.get(`[data-testid="gpu-nvlink-${GPU_UUID_A}"]`).text()).toBe('N/A')
    expect(wrapper.get(`[data-testid="gpu-iommu-${GPU_UUID_A}"]`).text()).toBe('N/A')
    expect(wrapper.get('[data-testid="gpu-connections-node-1"]').text()).toBe('GPU connectionsN/A')
  })

  it('shows each GPU\'s memory as used / allocated / total, and what is free to allocate', async () => {
    liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        gpu_vram_by_uuid: {
          [GPU_UUID_A]: {
            gpu_uuid: GPU_UUID_A,
            total_vram_bytes: 96 * 1024 ** 3,
            vram_allocated_bytes: 84 * 1024 ** 3,
            vram_used_by_replicas_bytes: 61 * 1024 ** 3,
            vram_used_by_other_programs_bytes: null,
            free_vram_bytes: 12 * 1024 ** 3,
            replica_bookings: [],
            hardware_product_id: 'nvidia-rtx-pro-6000-blackwell',
            hardware_product_memory_mismatch: null,
            hardware_product_nvidia_cuda_compute_capability_mismatch: null,
          },
          [GPU_UUID_B]: {
            gpu_uuid: GPU_UUID_B,
            total_vram_bytes: 96 * 1024 ** 3,
            vram_allocated_bytes: 100 * 1024 ** 3,
            vram_used_by_replicas_bytes: null,
            vram_used_by_other_programs_bytes: null,
            free_vram_bytes: -4 * 1024 ** 3,
            replica_bookings: [],
            hardware_product_id: 'nvidia-rtx-pro-6000-blackwell',
            hardware_product_memory_mismatch: null,
            hardware_product_nvidia_cuda_compute_capability_mismatch: null,
          },
        },
      }),
    ])

    const wrapper = await mountCardsWithSettle()

    expect(wrapper.get(`[data-testid="gpu-memory-${GPU_UUID_A}"]`).text())
      .toBe('61 GiB used / 84 GiB allocated / 96 GiB total')
    expect(wrapper.get(`[data-testid="gpu-free-vram-${GPU_UUID_A}"]`).text()).toBe('12 GiB')
    // The second GPU has no telemetry in the fixture: its use is the one unknown part.
    expect(wrapper.get(`[data-testid="gpu-memory-${GPU_UUID_B}"]`).text())
      .toBe('N/A used / 100 GiB allocated / 96 GiB total')
    expect(wrapper.get(`[data-testid="gpu-free-vram-${GPU_UUID_B}"]`).text())
      .toBe('overbooked by 4.0 GiB')
    // The product the control plane resolved from the driver's name.
    expect(wrapper.get(`[data-testid="hardware-product-${GPU_UUID_A}"]`).text())
      .toBe('nvidia-rtx-pro-6000-blackwell')
    liveStats.inferenceServiceInventory = null
  })

  it('shows the node\'s host RAM bookings, overbooked as for GPU memory, and a container limit above its RAM', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.hardware_inventory!.memory_total_bytes = 31 * 1024 ** 3
    withInferenceNodes(entry)
    liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        host_ram: {
          memory_total_bytes: 31 * 1024 ** 3,
          host_ram_allocated_bytes: 48 * 1024 ** 3,
          container_memory_used_by_replicas_bytes: 12 * 1024 ** 3,
          free_host_ram_bytes: -17 * 1024 ** 3,
          largest_container_memory_limit_bytes: 48 * 1024 ** 3,
          container_memory_limit_above_total_host_ram: true,
          replica_bookings: [],
        },
      }),
    ])

    const wrapper = await mountCardsWithSettle()

    expect(wrapper.get('[data-testid="host-ram-allocated-node-1"]').text()).toBe('Allocated 48 GiB')
    expect(wrapper.get('[data-testid="host-ram-free-value-node-1"]').text()).toBe('overbooked by 17 GiB')
    expect(wrapper.get('[data-testid="host-ram-limit-value-node-1"]').text()).toBe('48 GiB, above RAM')
    // The why and the figures behind the info icon, never inline.
    expect(wrapper.get('[data-testid="host-ram-details-node-1"]').attributes('aria-label'))
      .toContain('48 GiB allocated of 31 GiB RAM')
    // The box and its dialog read the node's RAM from one value.
    expect(wrapper.get('[data-testid="host-ram-used-node-1"]').text()).toContain('of 31 GiB')
    liveStats.inferenceServiceInventory = null
  })

  it('shows a spinner in the host RAM rows until the control plane has answered, never N/A', async () => {
    liveStats.inferenceServiceInventory = null

    const wrapper = await mountCardsWithSettle()

    for (const row of ['allocated', 'free', 'limit']) {
      const element = wrapper.get(`[data-testid="host-ram-${row}-node-1"]`)
      expect(element.find('.animate-spin').exists()).toBe(true)
      expect(element.text()).not.toContain('N/A')
    }
  })

  it('says a GPU the catalog does not list is an unknown product, and flags what differs from it', async () => {
    const ledgerEntry = {
      total_vram_bytes: 96 * 1024 ** 3,
      vram_allocated_bytes: 0,
      vram_used_by_replicas_bytes: null,
      vram_used_by_other_programs_bytes: null,
      free_vram_bytes: 96 * 1024 ** 3,
      replica_bookings: [],
    }
    liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        gpu_vram_by_uuid: {
          [GPU_UUID_A]: {
            ...ledgerEntry,
            gpu_uuid: GPU_UUID_A,
            hardware_product_id: null,
            hardware_product_memory_mismatch: null,
            hardware_product_nvidia_cuda_compute_capability_mismatch: null,
          },
          [GPU_UUID_B]: {
            ...ledgerEntry,
            gpu_uuid: GPU_UUID_B,
            hardware_product_id: 'nvidia-rtx-pro-6000-blackwell',
            hardware_product_memory_mismatch: 'GPU B reports 48 GiB of memory, but the hardware catalog says 95.6 GiB.',
            hardware_product_nvidia_cuda_compute_capability_mismatch: 'GPU B reports CUDA compute capability 12.1, but the hardware catalog says 12.0.',
          },
        },
      }),
    ])

    const wrapper = await mountCardsWithSettle()

    expect(wrapper.get(`[data-testid="hardware-product-${GPU_UUID_A}"]`).text()).toBe('Unknown product')
    expect(wrapper.find(`[data-testid="hardware-product-mismatch-${GPU_UUID_A}"]`).exists()).toBe(false)
    const mismatch = wrapper.get(`[data-testid="hardware-product-${GPU_UUID_B}"]`)
    expect(mismatch.get(`[data-testid="hardware-product-mismatch-${GPU_UUID_B}"]`).attributes('aria-label'))
      .toBe('Differs from the hardware catalog')
    // Both disagreements, each in the control plane's own words.
    expect(mismatch.get('[data-testid="tooltip-content"]').text()).toContain('reports 48 GiB of memory')
    expect(mismatch.get('[data-testid="tooltip-content"]').text()).toContain('CUDA compute capability 12.1')
    liveStats.inferenceServiceInventory = null
  })

  it('renders the provider box as the component stack alone, with no derived capability rows', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [fullyCapableNvidiaDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const block = wrapper.get('[data-testid="hardware-capabilities-node-1"]').text()

    // The provider box's title is the brand name alone — the verdict lives
    // in the GPU Hardware check row above, and the GPU models live on the
    // per-GPU cards above, not in this box.
    const providerBox = wrapper.get('[data-testid="hardware-provider-nvidia-node-1"]').text()
    expect(providerBox).toContain('NVIDIA')
    // eslint-disable-next-line onprem/no-em-dashes -- the negative assertion's own literal: it pins that the old em-dash spelling never renders
    expect(providerBox).not.toContain('NVIDIA — fully capable')
    expect(providerBox).not.toContain('RTX PRO 6000')
    // NVIDIA's devices carry no core count, so the box gains no device fact
    // rows — it stays exactly its dependency stack.
    expect(wrapper.find('[data-testid^="hardware-device-"]').exists()).toBe(false)
    // The component rows: each dependency the gates read gets its own row —
    // the mark, then the version the gate settled on, in the node's
    // reported order. This is the whole box: the capabilities the node's
    // own code derives from this stack are inner machinery, like everything
    // else the code does with these components, and are not listed — the
    // same rule as the engines (llama.cpp present does not list what
    // llama.cpp could serve).
    const dependencyRow = (name: string): string =>
      wrapper.get(`[data-testid="hardware-dependency-${name}-node-1"]`).text()
    expect(dependencyRow('driver')).toContain('driver')
    expect(dependencyRow('driver')).toContain('✓ 595.71.05')
    expect(dependencyRow('nvml-library')).toContain('NVML library')
    expect(dependencyRow('nvml-library')).toContain('✓ 13.0.0')
    expect(dependencyRow('cuda')).toContain('CUDA')
    expect(dependencyRow('cuda')).toContain('✓ 13.2')
    expect(dependencyRow('nvidia-container-toolkit')).toContain('NVIDIA Container Toolkit')
    expect(dependencyRow('nvidia-container-toolkit')).toContain('✓ 1.19.1')
    expect(dependencyRow('dcgm-exporter')).toContain('DCGM exporter')
    expect(dependencyRow('dcgm-exporter')).toContain('✓ 4.8.3')
    // The derived capability matrix stays off the panel: `onprem-ai-node doctor`
    // carries it in full.
    for (const derived of [
      'Inference (containers)',
      'Inference (host processes)',
      'Per-process monitoring',
      'Hardware health (DCGM)',
    ]) {
      expect(providerBox).not.toContain(derived)
      expect(block).not.toContain(derived)
    }
    expect(block).not.toContain('NOT CHECKED')
    expect(block).not.toContain('Driver failed')
  })

  it('renders the broken provider box: the exact driver error, whole, under the bare vendor name', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [driverFailedNvidiaDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const provider = wrapper.get('[data-testid="hardware-provider-nvidia-node-1"]').text()

    // The box's title is the vendor's name alone and the warning line
    // carries the exact driver error, whole — the verdict itself lives in
    // the GPU Hardware check row above (its mark and its tooltip), never
    // repeated here. No component rows: nothing settled.
    expect(provider).toContain('NVIDIA')
    expect(provider).not.toContain('GPU detected but not usable')
    // A few words on the line, the exact driver error whole behind its info icon.
    const subline = wrapper.get('[data-testid="hardware-provider-subline-nvidia-node-1"]')
    expect(subline.find('.truncate').text()).toBe('Driver failed')
    expect(subline.classes()).toContain('text-orange-600')
    const reason = subline.get('[data-testid="tooltip-content"]').text()
    expect(reason).toContain('NVML initialization failed: driver/library version mismatch')
    expect(reason).toContain('nvidia-smi exited with code 255')
    expect(
      wrapper.find('[data-testid="hardware-dependency-driver-node-1"]').exists(),
    ).toBe(false)
    // The verdict words reach the operator from the check row's tooltip.
    expect(
      wrapper.get('[data-testid="hardware-check-nvidia-node-1"]').find('[title*="GPU detected but not usable"]').exists(),
    ).toBe(true)
    // The derived capability matrix stays off the panel in the broken state
    // too — `onprem-ai-node doctor` on the node is where the full four-state matrix
    // and the fixes live.
    expect(provider).not.toContain('NOT CHECKED')
    expect(provider).not.toContain('Inference (containers)')
  })

  it('renders the hardware check: every checked vendor as a row, detected with its GPU count or absent with a cross', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [
          notPresentIntelDetectionFixture(),
          fullyCapableNvidiaDetectionFixture(),
          notPresentAmdDetectionFixture(),
        ],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const check = wrapper.get('[data-testid="hardware-check-node-1"]').text()

    // Every vendor this node's platform checked appears as one row —
    // detected ones with the mark and their GPU count, absent ones with a
    // cross — and the vendors that found hardware come first.
    expect(check).toContain('GPU Hardware check:')
    expect(check.indexOf('NVIDIA')).toBeLessThan(check.indexOf('Intel GPU'))
    expect(check.indexOf('NVIDIA')).toBeLessThan(check.indexOf('AMD GPU'))
    expect(check).toContain('Intel GPU')
    expect(
      wrapper.get('[data-testid="hardware-check-intel-node-1"]').text(),
    ).toContain('✗')
    expect(
      wrapper.get('[data-testid="hardware-check-nvidia-node-1"]').text(),
    ).toContain('✓ 1x')
    expect(check).toContain('AMD GPU')
    expect(
      wrapper.get('[data-testid="hardware-check-amd-node-1"]').text(),
    ).toContain('✗')
    // The absence stays a mark: the node's complete reason (what was looked
    // for, and how) opens from the row's info icon, not printed in the row.
    expect(check).not.toContain('no AMD GPU was found')
    const amdMark = wrapper.get('[data-testid="hardware-check-amd-node-1"]').get('span.truncate')
    expect(amdMark.attributes('title')).toContain('no AMD GPU was found in this machine')
    expect(amdMark.attributes('title')).not.toContain('not checked:')
    // The healthy vendor still carries its info icon: there is no reason
    // to explain, but the record of what the node ran is itself worth
    // reading — the transparency rule, every detection always.
    expect(
      wrapper.find('[data-testid="hardware-check-info-nvidia-node-1"]').exists(),
    ).toBe(true)
    // An absent vendor's reason opens from its info icon: what was looked
    // for, and how.
    await wrapper.get('[data-testid="hardware-check-info-amd-node-1"]').trigger('click')
    await settle()
    const absenceDialog = document.body.textContent ?? ''
    expect(absenceDialog).toContain('no AMD GPU was found in this machine')
    expect(absenceDialog).toContain('PCI device list')
    // The detected vendor keeps its detailed block below — the vendor's
    // name over its dependency stack, the verdict words never repeated.
    const providerBox = wrapper.get('[data-testid="hardware-provider-nvidia-node-1"]').text()
    expect(providerBox).toContain('NVIDIA')
    expect(providerBox).not.toContain('fully capable')
  })

  it('renders the Hardware section as the check box alone on a machine with no GPUs', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [notPresentIntelDetectionFixture(), notPresentAmdDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()

    // Every checked vendor was absent: the section still appears, the check
    // box carrying a cross per vendor — the operator sees what was looked
    // for, not a blank where the Hardware block would be.
    const check = wrapper.get('[data-testid="hardware-check-node-1"]').text()
    expect(check).toContain('GPU Hardware check:')
    expect(check).toContain('Intel GPU')
    expect(check).toContain('AMD GPU')
    expect(wrapper.find('[data-testid="hardware-provider-nvidia-node-1"]').exists()).toBe(false)
  })

  it('marks a GPU that was found but cannot be used, never a plain check', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [driverFailedNvidiaDetectionFixture(), notPresentAmdDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const row = wrapper.get('[data-testid="hardware-check-nvidia-node-1"]')

    // The GPU was detected — the mark stays — but the caveat is named in
    // the row, and the exact driver error is one hover away.
    expect(row.text()).toContain('✓ 1x (not usable)')
    const nvidiaMark = row.get('span.truncate')
    expect(nvidiaMark.attributes('title')).toContain('GPU detected but not usable')
    expect(nvidiaMark.attributes('title')).toContain('NVML initialization failed')
    expect(
      wrapper.get('[data-testid="hardware-check-amd-node-1"]').text(),
    ).toContain('✗')
    // The info icon opens the node's own complete text — the story the
    // capability the failure made unavailable carries, with the next
    // step, never the headline cut the hover shows.
    await wrapper.get('[data-testid="hardware-check-info-nvidia-node-1"]').trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('an NVIDIA GPU was found in this machine but the driver failed')
    expect(dialog).toContain('reinstall or update the NVIDIA driver')
    expect(dialog).toContain('`onprem-ai-node doctor` again')
  })

  it('opens a not-usable GPU\'s reason from the info icon even when the story lives on the blocked capabilities (the Apple Metal gate)', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [unusableAppleMetalDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const row = wrapper.get('[data-testid="hardware-check-apple-metal-node-1"]')

    // The row keeps the mark with the caveat named — no driver error to
    // hover here — and the reason (the gate that could not run, and the
    // next step) opens from the info icon.
    expect(row.text()).toContain('✓ 1x (not usable)')
    await wrapper.get('[data-testid="hardware-check-info-apple-metal-node-1"]').trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('Apple Metal')
    expect(dialog).toContain('the Metal framework gate could not run')
    expect(dialog).toContain('contact support with the detection details')
    // The reason is prose, not the doctor's checklist line, and never the
    // not-applicable container capability's platform note.
    expect(dialog).not.toContain('not checked:')
    expect(dialog).not.toContain('not applicable:')
  })

  it('carries the info icon on a usable-but-partial vendor too, one paragraph per unavailable capability', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [partiallyCapableAppleMetalDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const row = wrapper.get('[data-testid="hardware-check-apple-metal-node-1"]')

    // A Mac with a Metal-supporting GPU is usable for inference, so the
    // mark is a plain check with its count — but some capabilities are
    // unavailable, and each one's reason opens from the row's info icon.
    expect(row.text()).toContain('✓ 1x')
    expect(row.text()).not.toContain('not usable')
    await wrapper.get('[data-testid="hardware-check-info-apple-metal-node-1"]').trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('per-process GPU accounting on Apple GPUs is not implemented')
    expect(dialog).toContain('Apple GPU hardware health monitoring is not implemented')
  })

  it("shows the Apple Metal provider's box as the machine's facts: the GPU, its core count, the Metal generation", async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [partiallyCapableAppleMetalDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const box = wrapper.get('[data-testid="hardware-provider-apple-metal-node-1"]').text()

    // The title is the vendor's name alone — the verdict words never
    // appear in the box; the GPU Hardware check row above carries the
    // verdict.
    expect(box).toContain('Apple Metal')
    expect(box).not.toContain('usable, some capabilities unavailable')

    // The device's own facts, exactly as the platform stated them.
    expect(wrapper.get('[data-testid="hardware-device-gpu-Apple M3 Max-node-1"]').text())
      .toContain('Apple M3 Max')
    expect(wrapper.get('[data-testid="hardware-device-cores-Apple M3 Max-node-1"]').text())
      .toContain('40')

    // The Metal generation the framework gate read, as a dependency row —
    // the same shape as NVIDIA's DCGM exporter version.
    const metalRow = wrapper.get('[data-testid="hardware-dependency-metal-node-1"]').text()
    expect(metalRow).toContain('Metal')
    expect(metalRow).toContain('4')
  })

  it('flags a hardware check that never completed as the defect it is, with the note behind the info icon', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(undefined, undefined, [
        {
          provider_name: 'nvidia',
          overall: 'unspecified',
          devices: [],
          capabilities: [
            {
              name: 'inference_direct_process',
              status: 'not_checked',
              reason:
                'not checked: the nvidia detection did not complete (exceeded 5 seconds); '
                + 'this is a defect in this node\'s software or a wedged driver stack, not a '
                + 'hardware fact',
            },
          ],
          dependency_versions: [],
          probe_evidence: [],
        },
      ]),
    )
    const wrapper = await mountCardsWithSettle()
    const row = wrapper.get('[data-testid="hardware-check-nvidia-node-1"]')

    // The warning words stay in the row; the defect note opens from the
    // info icon, and the row never reads as an absence.
    expect(row.text()).toContain('CHECK DID NOT COMPLETE')
    expect(row.text()).not.toContain('✗')
    await wrapper.get('[data-testid="hardware-check-info-nvidia-node-1"]').trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('the nvidia detection did not complete (exceeded 5 seconds)')
    expect(dialog).toContain('not a hardware fact')
  })

  it('renders the Inference engines block: every checked engine, detected with its version or absent with a cross', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [fullyCapableNvidiaDetectionFixture()],
        inferenceEngineDetectionsFixture(),
      ),
    )
    const wrapper = await mountCardsWithSettle()
    const block = wrapper.get('[data-testid="node-runtime-connections-node-1"]').text()

    // The box carries its title like the Connectivity box above it.
    expect(block).toContain('Inference engines:')

    // A detected engine carries the version the engine itself reports.
    const llamaServer = wrapper.get(
      '[data-testid="inference-engine-INFERENCE_ENGINE_LLAMA_SERVER-node-1"]',
    ).text()
    expect(llamaServer).toContain('llama.cpp')
    expect(llamaServer).toContain('✓ detected, version b4500')
    // A detected engine that reports no version says so, never a blank —
    // and still carries its info icon, because the record of what the node
    // ran to find it is always worth reading.
    const ollamaRow = wrapper.get(
      '[data-testid="inference-engine-INFERENCE_ENGINE_OLLAMA-node-1"]',
    )
    expect(ollamaRow.text()).toContain('✓ detected (version not reported)')
    expect(ollamaRow.find('[data-testid="engine-info-INFERENCE_ENGINE_OLLAMA-node-1"]').exists())
      .toBe(true)
    // An absent engine carries the cross, muted fact — its reason is not
    // printed in the row.
    const mlxRow = wrapper.get('[data-testid="inference-engine-INFERENCE_ENGINE_MLX_LM-node-1"]')
    expect(mlxRow.text()).toContain('MLX-LM')
    expect(mlxRow.text()).toContain('✗')
    expect(mlxRow.text()).not.toContain('not detected')
    expect(mlxRow.text()).not.toContain('mlx_lm package')
    expect(block).toContain('oMLX')
  })

  it('shows what the node ran and what came back in the hardware check dialog, always copyable for support', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [unusableAppleMetalDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    await wrapper.get('[data-testid="hardware-check-info-apple-metal-node-1"]').trigger('click')
    await settle()

    // The evidence section: both system_profiler reads, the probe line and
    // the raw answer, one Copy button per entry.
    expect(document.body.querySelector('[data-testid="probe-evidence"]')).not.toBeNull()
    const firstProbe = document.body.querySelector('[data-testid="probe-evidence-entry-0"]')
    expect(firstProbe?.textContent).toContain(
      '/usr/sbin/system_profiler SPDisplaysDataType -json',
    )
    expect(firstProbe?.textContent).toContain('spdisplays_notsupported')
    const retryProbe = document.body.querySelector('[data-testid="probe-evidence-entry-1"]')
    expect(retryProbe?.textContent).toContain('-detailLevel full')
    expect(
      document.body.querySelector('[data-testid="probe-evidence-copy-1"]'),
    ).not.toBeNull()
  })

  it('shows what the node ran in the engine dialog too: the failed import probe with its error', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [fullyCapableNvidiaDetectionFixture()],
        inferenceEngineDetectionsFixture(),
      ),
    )
    const wrapper = await mountCardsWithSettle()
    await wrapper.get('[data-testid="engine-info-INFERENCE_ENGINE_MLX_LM-node-1"]').trigger('click')
    await settle()

    // The record of what ran: the PATH lookup that answered, and the
    // import probe that failed with the traceback it printed.
    expect(document.body.querySelector('[data-testid="probe-evidence"]')).not.toBeNull()
    const failedProbe = document.body.querySelector('[data-testid="probe-evidence-entry-1"]')
    expect(failedProbe?.textContent).toContain("import mlx_lm")
    expect(failedProbe?.textContent).toContain('ModuleNotFoundError')
    expect(failedProbe?.textContent).toContain('exit status 1')
  })

  it('copies one evidence entry whole (the probe, the failure, and the raw answer) for support', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    })
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [unusableAppleMetalDetectionFixture()],
      ),
    )
    const wrapper = await mountCardsWithSettle()
    await wrapper.get('[data-testid="hardware-check-info-apple-metal-node-1"]').trigger('click')
    await settle()
    const copyButton = document.body.querySelector(
      '[data-testid="probe-evidence-copy-0"]',
    ) as HTMLElement | null
    expect(copyButton).not.toBeNull()
    copyButton?.click()
    await settle()

    expect(writeText).toHaveBeenCalledTimes(1)
    const copied = writeText.mock.calls[0][0] as string
    expect(copied).toContain('What the node ran: /usr/sbin/system_profiler SPDisplaysDataType -json')
    expect(copied).toContain('What came back:')
    expect(copied).toContain('spdisplays_notsupported')
  })

  it('opens the absent engine\'s reason in a dialog from the info icon', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(
        undefined,
        undefined,
        [fullyCapableNvidiaDetectionFixture()],
        inferenceEngineDetectionsFixture(),
      ),
    )
    const wrapper = await mountCardsWithSettle()

    // The row stays a mark; the node's own complete reason — what was
    // looked for AND the install step — opens from the info icon.
    await wrapper.get('[data-testid="engine-info-INFERENCE_ENGINE_MLX_LM-node-1"]').trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('MLX-LM')
    expect(dialog).toContain('the mlx_lm package is not installed for this python3')
    expect(dialog).toContain('pip install mlx-lm')
  })

  it('flags a check that never completed as the defect it is, never an absence', async () => {
    withInferenceNodes(
      inferenceNodeInventoryEntryFixture(undefined, undefined, null, [
        ...inferenceEngineDetectionsFixture().slice(0, 3),
        {
          engine_name: 'INFERENCE_ENGINE_OLLAMA',
          status: 'unspecified',
          version: '',
          reason:
            'the engine presence check did not complete (exceeded 5 seconds); this is a '
            + 'defect in this node\'s software or a wedged engine install, not an absence; '
            + 'run `onprem-ai-node doctor` on the node to watch the live check',
          probe_evidence: [],
        },
      ]),
    )
    const wrapper = await mountCardsWithSettle()
    const row = wrapper.get('[data-testid="inference-engine-INFERENCE_ENGINE_OLLAMA-node-1"]')

    // The warning words stay in the row; the defect note opens from the
    // info icon, and the row never reads as an absence.
    expect(row.text()).toContain('CHECK DID NOT COMPLETE')
    expect(row.text()).not.toContain('not detected')
    await wrapper.get('[data-testid="engine-info-INFERENCE_ENGINE_OLLAMA-node-1"]').trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('Ollama')
    expect(dialog).toContain('defect in this node\'s software or a wedged engine install')
    expect(dialog).toContain('not an absence')
  })

  it('shows the Software section\'s substrate rows before the node reports any engine detections, and no engine rows', async () => {
    // The default fixture reports no engine detections — a node on an older
    // release — but its container runtime and operating system are runtime
    // environment facts, so the section carries them and nothing else.
    withInferenceNodes(inferenceNodeInventoryEntryFixture())
    const wrapper = await mountCardsWithSettle()

    // The container runtime sits with the connections and engines, and the
    // operating system above them, all under Software.
    const block = wrapper.get('[data-testid="node-runtime-connections-node-1"]').text()
    expect(block).toContain('Container runtime')
    expect(block).toContain('docker 27.3.1')
    expect(wrapper.get('[data-testid="machine-software-node-1"]').text()).toContain('Ubuntu 24.04')
    expect(wrapper.find('[data-testid^="inference-engine-"]').exists()).toBe(false)
  })

  it('shows no Hardware block until the node reports provider detections', async () => {
    // The default fixture reports none: a node that has not reported them yet.
    withInferenceNodes(inferenceNodeInventoryEntryFixture())
    const wrapper = await mountCardsWithSettle()

    expect(wrapper.find('[data-testid="hardware-capabilities-node-1"]').exists()).toBe(false)
  })
})

describe('the removed inference nodes', () => {
  async function openRemovedNodesDialog(wrapper: VueWrapper): Promise<void> {
    wrapper.get('[data-testid="servers-page-menu"]').element.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }),
    )
    await flushPromises()
    document.body.querySelector<HTMLElement>('[data-testid="list-removed-inference-nodes"]')!.click()
    await flushPromises()
  }

  it('are not listed on the page, but in a dialog the page menu opens', async () => {
    const wrapper = await mountCardsWithSettle()
    await settle()

    expect(document.body.querySelector('[data-testid="removed-inference-nodes"]')).toBeNull()
    await openRemovedNodesDialog(wrapper)

    expect(axios.get).toHaveBeenCalledWith('/api/v1/inference-nodes/list', {
      params: { administrative_state: 'removed' },
    })
    const list = document.body.querySelector<HTMLElement>('[data-testid="removed-inference-nodes"]')!
    expect(document.body.textContent).toContain('Removed inference nodes')
    expect(list.textContent).toContain('No inference node has been removed')
    expect(document.body.querySelectorAll('[data-testid="removed-inference-node"]')).toHaveLength(0)
  })

  it('lists each removed node with Add back..., which opens the dialog for that node', async () => {
    removedNodes = [
      {
        inference_node_id: 'removed-1',
        display_name: 'gpu-07',
        hostname: 'gpu-07',
        administrative_state_changed_at: '2026-09-30T08:15:00Z',
        last_contact_at: null,
      },
    ]
    const wrapper = await mountCardsWithSettle()
    await settle()
    await openRemovedNodesDialog(wrapper)

    const rows = document.body.querySelectorAll<HTMLElement>('[data-testid="removed-inference-node"]')
    expect(rows).toHaveLength(1)
    expect(rows[0]!.textContent).toContain('gpu-07')
    expect(rows[0]!.textContent).toContain('last contact N/A')
    expect(document.body.querySelector('[data-testid="removed-inference-nodes-empty"]')).toBeNull()

    const dialog = wrapper.findComponent(AddInferenceNodeDialog)
    document.body.querySelector<HTMLElement>('button[aria-label="Add back gpu-07"]')!.click()
    await flushPromises()
    expect(dialog.props('open')).toBe(true)
    expect(dialog.props('addBackNodeName')).toBe('gpu-07')
    // One dialog at a time: the list closed when Add back... opened.
    expect(document.body.querySelector('[data-testid="removed-inference-nodes"]')).toBeNull()

    // The Add inference node card opens the dialog for a new machine again.
    await wrapper.get('button[aria-label="Add an inference node"]').trigger('click')
    expect(dialog.props('addBackNodeName')).toBeNull()
  })
})

describe('the add-inference-node affordance', () => {
  it('opens the command dialog for a new machine from the page menu too', async () => {
    const wrapper = await mountCardsWithSettle()
    wrapper.get('[data-testid="servers-page-menu"]').element.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }),
    )
    await flushPromises()
    document.body.querySelector<HTMLElement>('[data-testid="menu-add-inference-node"]')!.click()
    await flushPromises()

    const dialog = wrapper.findComponent(AddInferenceNodeDialog)
    expect(dialog.props('open')).toBe(true)
    expect(dialog.props('addBackNodeName')).toBeNull()
  })

  it('opens the command dialog instead of logging that the button was clicked', async () => {
    const wrapper = mountCards()
    await settle()

    const dialog = wrapper.findComponent(AddInferenceNodeDialog)
    expect(dialog.props('open')).toBe(false)

    await wrapper.get('button[aria-label="Add an inference node"]').trigger('click')

    expect(dialog.props('open')).toBe(true)
  })

  it('stays available when no inference node has connected yet', async () => {
    withInferenceNodes()
    const wrapper = mountCards()
    await settle()

    expect(wrapper.text()).toContain('No inference nodes are connected to the control plane yet.')
    expect(wrapper.find('button[aria-label="Add an inference node"]').exists()).toBe(true)
  })

  it("opens the container-runtime probe's evidence dialog from the runtime row", async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.container_runtime = ''
    entry.overview.container_runtime_version = ''
    entry.overview.container_runtime_probe = {
      error: {
        code: 'docker-socket-permission-denied',
        message:
          'Docker API GET /_ping failed: permission denied opening Docker socket /var/run/docker.sock. authorize the node\'s service account for the Docker socket the probe\'s trace names',
        retryable: true,
        context: { docker_api_version: '1.51', checks_failed: '3' },
      },
      evidence: [
        {
          probe: 'docker-daemon-reachable',
          output: '',
          error: 'connect: permission denied',
        },
        {
          probe: 'docker-socket-present',
          output: 'ok',
          error: '',
        },
      ],
    }
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    // The row is the dialog's trigger when the node reported the probe, and
    // still shows the honest verdict.
    // The affordance is the info icon, the same as the engine rows.
    const trigger = wrapper.get(
      '[data-testid="container-runtime-info-node-1"]',
    )
    await trigger.trigger('click')
    await settle()

    // The dialog content portals to the document body, the file's dialog idiom.
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('permission denied opening Docker socket')
    expect(dialog).toContain('docker_api_version')
    expect(dialog).toContain('docker-daemon-reachable')
    expect(dialog).toContain('docker-socket-present')
  })
})




  it("opens the provider box's whole detection record from its info icon", async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.provider_detections = [
      {
        provider_name: 'nvidia',
        overall: 'available',
        devices: [],
        capabilities: [],
        dependency_versions: [
          { name: 'nvidia_driver', version: '595.71.05', state: 'available', reason: '' },
          { name: 'nvml_library', version: '13.595.71.05', state: 'available', reason: '' },
          { name: 'cuda_toolkit', version: '13.2', state: 'available', reason: '' },
          {
            name: 'nvidia-container-toolkit',
            version: '',
            state: 'not_checked',
            reason: 'not checked because the container runtime probe failed: permission denied opening the Docker socket',
          },
        ],
        probe_evidence: [
          {
            probe: 'initialize the NVML library and count the GPUs it sees',
            output: '8 GPUs',
            error: '',
          },
        ],
      } as never,
    ]
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    const trigger = wrapper.get(
      '[data-testid="hardware-provider-info-nvidia-node-1"]',
    )
    await trigger.trigger('click')
    await settle()

    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('NVIDIA')
    expect(dialog).toContain('initialize the NVML library')
  })


  it("badges a node that runs from a development tree", async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.installation = 'development'
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    const badge = wrapper.get('[data-testid="inference-node-dev-badge-node-1"]')
    expect(badge.text()).toBe('dev')
    // An installed node carries no badge at all.
    const installed = inferenceNodeInventoryEntryFixture()
    installed.overview.installation = 'installed'
    withInferenceNodes(installed)
    await settle()
    expect(
      wrapper.find('[data-testid="inference-node-dev-badge-node-1"]').exists(),
    ).toBe(false)
  })


  it('renders every expected dependency row with its verdict, never an absence', async () => {
    const entry = inferenceNodeInventoryEntryFixture(
      undefined,
      undefined,
      [
        (() => {
          const detection = fullyCapableNvidiaDetectionFixture()
          detection.dependency_versions = [
            { name: 'driver', version: '595.71.05', state: 'available', reason: '', form: 'host' },
            {
              name: 'nvidia-container-toolkit',
              version: '',
              state: 'not_checked',
              reason:
                'not checked because the container runtime probe failed: permission denied opening the Docker socket',
              form: 'host',
            },
            {
              name: 'dcgm-exporter',
              version: '',
              state: 'unavailable',
              reason: 'the DCGM health monitoring container is not available',
              form: 'unspecified',
            },
          ]
          return detection
        })(),
      ],
    )
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    // The available row keeps its mark and version.
    const driver = wrapper.get('[data-testid="hardware-dependency-driver-node-1"]').text()
    expect(driver).toContain('✓ 595.71.05')
    // The not-checked row: present, its verdict visible, its reason on the
    // row, no em dash anywhere.
    const toolkit = wrapper.get(
      '[data-testid="hardware-dependency-nvidia-container-toolkit-node-1"]',
    ).text()
    expect(toolkit).toContain('not checked')
    expect(toolkit).toContain('container runtime probe failed')
    // eslint-disable-next-line onprem/no-em-dashes -- the assertion's own literal: it pins that no em dash reaches this surface
    expect(toolkit).not.toContain('—')
    // The unavailable row: present with its verdict.
    const exporter = wrapper.get(
      '[data-testid="hardware-dependency-dcgm-exporter-node-1"]',
    ).text()
    expect(exporter).toContain('not detected')
  })


  it('groups the dependency rows by the responsibility surface with glosses', async () => {
    const entry = inferenceNodeInventoryEntryFixture(
      undefined,
      undefined,
      [fullyCapableNvidiaDetectionFixture()],
    )
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    // The two single-word group headings render, host before containerized.
    const host = wrapper.get('[data-testid="hardware-dependency-group-host-node-1"]')
    const containerized = wrapper.get(
      '[data-testid="hardware-dependency-group-containerized-node-1"]',
    )
    expect(host.text()).toBe('host')
    expect(containerized.text()).toBe('containerized')

    // The CUDA row is named for what it truly reads, and the toolkit row
    // carries its verdict. The grouping's order tells the responsibility
    // story: the host heading, the host rows (driver through the container
    // toolkit), the containerized heading, the exporter alone.
    const cuda = wrapper.get('[data-testid="hardware-dependency-cuda-node-1"]').text()
    expect(cuda).toContain('CUDA driver')
    const toolkit = wrapper.get(
      '[data-testid="hardware-dependency-cuda-toolkit-node-1"]',
    ).text()
    expect(toolkit).toContain('CUDA toolkit')
    expect(toolkit).toContain('not detected')
    const box = wrapper.get('[data-testid="hardware-provider-nvidia-node-1"]').text()
    const hostAt = box.indexOf('host')
    const toolkitAt = box.indexOf('NVIDIA Container Toolkit')
    const containerizedAt = box.indexOf('containerized')
    const exporterAt = box.indexOf('DCGM exporter')
    expect(hostAt).toBeGreaterThanOrEqual(0)
    expect(toolkitAt).toBeGreaterThan(hostAt)
    expect(containerizedAt).toBeGreaterThan(toolkitAt)
    expect(exporterAt).toBeGreaterThan(containerizedAt)
    // The gloss travels as the row label's hover title on the card.
    const cudaLabel = wrapper.get('[data-testid="hardware-dependency-cuda-node-1"] span')
    expect(cudaLabel.attributes('title')).toContain('The highest CUDA version')

    // The details dialog carries the same glosses below the reasons.
    const info = wrapper.get('[data-testid="hardware-provider-info-nvidia-node-1"]')
    await info.trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('What these are')
    expect(dialog).toContain('The highest CUDA version this machine')
    expect(dialog).toContain('A developer installation on the machine')
  })


  it('renders the not-applicable provider with its platform reason, never silence', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.provider_detections = [
      {
        provider_name: 'apple-metal',
        overall: 'not_applicable',
        not_applicable_reason:
          'Apple Metal applies on macOS only (Apple GPUs exist only in Macs), and this machine runs Linux',
        devices: [],
        capabilities: [],
        dependency_versions: [],
        probe_evidence: [],
      } as never,
    ]
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    // The row is present, muted, and its title carries the platform
    // reason, so "why is this provider missing?" answers itself.
    const row = wrapper.get('[data-testid="hardware-check-apple-metal-node-1"]')
    expect(row.text()).toContain('Apple Metal')
    expect(row.text()).toContain('not applicable')
    // The platform reason rides the mark's hover title, like every
    // verdict's reason.
    const title = row.get('span span').attributes('title') ?? ''
    expect(title).toContain('macOS only')
    // eslint-disable-next-line onprem/no-em-dashes -- the assertion's own literal: it pins that no em dash reaches this surface
    expect(title).not.toContain('—')
  })


describe('the hardware fingerprint adoption proposal', () => {
  beforeEach(() => {
    vi.mocked(axios.post).mockClear()
  })

  it('renders the proposal with its candidate and the tier words, and confirming sends the command', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.hardware_fingerprint_proposal = hardwareFingerprintProposalFixture()
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()

    const banner = wrapper.get('[data-testid="adoption-proposal-node-1"]')
    expect(banner.text()).toContain('previously registered as gpu-host-00')
    expect(banner.text()).toContain('mainboard serial number')
    expect(banner.text()).toContain('Use that record')

    await wrapper.get('[data-testid="adoption-confirm-node-1"]').trigger('click')
    await settle()
    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/hardware-fingerprint/confirm-adoption',
      { inference_node_id: 'node-1' },
    )
  })

  it('declining keeps the machine as a new one and sends the decline command', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.hardware_fingerprint_proposal = hardwareFingerprintProposalFixture()
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()

    await wrapper.get('[data-testid="adoption-decline-node-1"]').trigger('click')
    await settle()
    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/hardware-fingerprint/decline-adoption',
      { inference_node_id: 'node-1' },
    )
  })

  it('a resolved proposal renders nothing to answer', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.hardware_fingerprint_proposal = hardwareFingerprintProposalFixture(
      { resolution: 'confirmed' },
    )
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()

    expect(wrapper.find('[data-testid="adoption-proposal-node-1"]').exists()).toBe(false)
  })

  it('an ambiguous proposal names every candidate and never picks one for the operator', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.hardware_fingerprint_proposal = hardwareFingerprintProposalFixture({
      match_status: 'ambiguous',
      matched_tier: 'product-uuid',
      candidates: [
        {
          inference_node_id: 'node-previous-a',
          display_name: 'gpu-host-00a',
          last_contact_at: '2026-09-18T08:34:00Z',
        },
        {
          inference_node_id: 'node-previous-b',
          display_name: 'gpu-host-00b',
          last_contact_at: '2026-09-17T08:34:00Z',
        },
      ],
    })
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()

    const banner = wrapper.get('[data-testid="adoption-proposal-node-1"]')
    expect(banner.text()).toContain('matches several records')
    expect(banner.text()).toContain('gpu-host-00a, gpu-host-00b')
    expect(banner.text()).toContain('built-in firmware id')
    // The only action on an ambiguity is refusing all of it.
    expect(wrapper.find('[data-testid="adoption-confirm-node-1"]').exists()).toBe(false)
    await wrapper.get('[data-testid="adoption-decline-node-1"]').trigger('click')
    await settle()
    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/hardware-fingerprint/decline-adoption',
      { inference_node_id: 'node-1' },
    )
  })
})

describe('a node whose connection a failure ended', () => {
  it('shows the control plane\'s sentence and links its error report', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.connection_status = 'disconnected'
    entry.overview.last_connection_failure = {
      error_code: 'control-plane-database-schema-mismatch',
      error_report_id: '01a0df65-53ea-74c2-b8d3-01ea6a10994a',
      ended_at: '2026-09-27T00:51:25Z',
      message: 'The control plane refuses this node\'s connection: restart the control plane.',
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    // The card carries the fact; the sentence is one click away.
    const line = wrapper.get('[data-testid="connection-failure-node-1"]')
    expect(line.text()).toBe('Connection ended by a failure')
    const dialog = await openProblemDialog(wrapper, 'connection-failure-open-node-1')
    expect(dialog.textContent).toContain('restart the control plane')
    const report = dialog.querySelector<HTMLElement>('[data-testid="connection-failure-report-node-1"]')!
    expect(report.textContent).toContain('Error report ID:')
    expect(report.textContent).toContain('01a0df65-53ea-74c2-b8d3-01ea6a10994a')
    expect(report.querySelector('a')).not.toBeNull()
  })

  it('draws the report line with N/A for a refusal that wrote no report', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.connection_status = 'disconnected'
    entry.overview.last_connection_failure = {
      error_code: 'control-plane-update-required',
      error_report_id: null,
      ended_at: '2026-10-07T00:51:25Z',
      message: 'Inference node gpu-7 runs 6.0.0, which is newer than this control plane (5.2.0). Update the control plane under Updates.',
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const dialog = await openProblemDialog(wrapper, 'connection-failure-open-node-1')
    expect(dialog.textContent).toContain('Update the control plane under Updates')
    const report = dialog.querySelector<HTMLElement>('[data-testid="connection-failure-report-node-1"]')!
    expect(report.textContent?.replace(/\s+/g, ' ').trim()).toBe('Error report ID: N/A')
    expect(report.querySelector('a')).toBeNull()
  })

  it('shows nothing when there is no failure', async () => {
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.find('[data-testid="connection-failure-node-1"]').exists()).toBe(false)
  })
})

describe('a connected node whose API gateway connection fails', () => {
  const reason = 'could not open the inference API tunnel to the API gateway at grpcs://192.0.2.1:443: '
    + 'dial tcp 192.0.2.1:443: connect: no route to host'
  const message = 'Inference node node-1 is connected to the control plane, but not every connection '
    + `works. Its API gateway connection does not work, so its models answer no requests: ${reason}.`

  it('shows the control plane\'s degraded badge with its sentence', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.inference_gateway_connection = {
      kind: 'CONNECTION_KIND_INFERENCE_GATEWAY',
      phase: 'CONNECTION_PHASE_CONNECTING',
      endpoint: 'grpcs://192.0.2.1:443',
      changed_at: '2026-10-20T00:00:00Z',
      error: { code: 'inference-gateway-connection-failed', message: reason, retryable: true, context: {} },
    }
    entry.overview.operator_connection_status = {
      status: 'degraded', label: 'Connection degraded', message, error_report_id: null,
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const badge = wrapper.get('[data-testid="node-status-node-1"]')
    expect(badge.text()).toBe('Connection degraded')
    expect(badge.classes()).toContain('text-amber-700')
    expect(badge.attributes('title')).toBe(message)
    // A retry after a failure is a failure, not a neutral "connecting".
    expect(wrapper.get('[data-testid="connection-api-gateway-node-1"]').text()).toContain('✗')
  })

  it('opens the connections dialog from the badge\'s info icon, on every node', async () => {
    withInferenceNodes(inferenceNodeInventoryEntryFixture())
    const wrapper = await mountCardsWithSettle()
    await wrapper.get('[data-testid="node-connectivity-info-node-1"]').trigger('click')
    await settle()
    const dialog = document.body.textContent ?? ''
    expect(dialog).toContain('Connections of')
    // The same box as the machine tab's: drawn twice now, in the card and the dialog.
    expect(document.body.querySelectorAll('[data-testid="connection-api-gateway-node-1"]')).toHaveLength(2)
  })
})

describe('a file transfer connection the node never opened', () => {
  it('reads as not used, never as a failure', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.file_transfers_connection = {
      kind: 'CONNECTION_KIND_FILE_TRANSFERS',
      phase: 'CONNECTION_PHASE_DISCONNECTED',
      endpoint: '',
      changed_at: '1970-01-01T00:00:00Z',
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const row = wrapper.get('[data-testid="connection-file-transfers-node-1"]')
    expect(row.text()).not.toContain('✗')
    expect(row.attributes('title')).toBe('Not used yet, or closed')
  })
})

describe('a node restarting for a software update the operator requested', () => {
  it('shows Updating with the control plane\'s sentence, never Disconnected', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.connection_status = 'disconnected'
    entry.overview.operator_connection_status = {
      status: 'updating',
      label: 'Updating',
      message: 'Inference node gpu-host-01 is restarting into release 3.3.0, the software update you requested.',
      error_report_id: null,
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const badge = wrapper.get('[data-testid="node-status-node-1"]')
    expect(badge.text()).toBe('Updating')
    expect(badge.attributes('title')).toContain('restarting into release 3.3.0')
    const line = wrapper.get('[data-testid="node-update-connection-node-1"]')
    expect(line.text()).toBe('Updating')
    expect(wrapper.text()).not.toContain('Disconnected')
    const dialog = await openProblemDialog(wrapper, 'node-update-connection-open-node-1')
    expect(dialog.textContent).toContain('restarting into release 3.3.0')
  })

  it('shows Update failed with the error report the update wrote', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.connection_status = 'disconnected'
    entry.overview.operator_connection_status = {
      status: 'update_failed',
      label: 'Update failed',
      message: 'The software update to 3.3.0 did not complete: rolled back.',
      error_report_id: '01a0df65-53ea-74c2-b8d3-01ea6a10994b',
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.get('[data-testid="node-status-node-1"]').text()).toBe('Update failed')
    const dialog = await openProblemDialog(wrapper, 'node-update-connection-open-node-1')
    expect(dialog.textContent).toContain('did not complete: rolled back')
    const report = dialog.querySelector<HTMLElement>('[data-testid="node-update-error-report-node-1"]')!
    expect(report.textContent).toContain('01a0df65-53ea-74c2-b8d3-01ea6a10994b')
    expect(report.querySelector('a')).not.toBeNull()
  })

  it('draws the error report line as N/A when the failed update wrote none', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.connection_status = 'lost'
    entry.overview.operator_connection_status = {
      status: 'update_failed',
      label: 'Update failed',
      message: 'Inference node gpu-host-01 restarted for the software update and has not connected again.',
      error_report_id: null,
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const dialog = await openProblemDialog(wrapper, 'node-update-connection-open-node-1')
    expect(dialog.querySelector('[data-testid="node-update-error-report-node-1"]')!.textContent?.replace(/\s+/g, ' ').trim())
      .toBe('Error report ID: N/A')
  })
})

describe('a node in the update_required state', () => {
  it('shows the control plane\'s sentence with the next step', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.update_required = true
    entry.overview.update_required_reason =
      'Update required: inference node gpu-7 runs 4.4.0, which is too old for this control plane (5.2.0). Update it from Servers: open the node\'s menu and choose Software update to 5.2.0.'
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const badge = wrapper.get('[data-testid="update-required-node-1"]')
    expect(badge.text()).toBe('Update required')
    // The badge sits beside the connection badge, not in the problem lines below.
    expect(wrapper.get('[data-testid="node-identity-node-1"]').find('[data-testid="update-required-node-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="node-problems-node-1"]').exists()).toBe(false)
    const dialog = await openProblemDialog(wrapper, 'update-required-open-node-1')
    const text = dialog.textContent ?? ''
    expect(text).toContain('choose Software update')
    for (const word of ['contract', 'management stream', 'handshake', 'quarantine', 'lifecycle manager']) {
      expect(text.toLowerCase()).not.toContain(word)
    }
  })

  it('shows nothing for a node that is not in the state', async () => {
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.find('[data-testid="update-required-node-1"]').exists()).toBe(false)
  })
})

describe('the GPU health monitoring state on the node card', () => {
  // The state rides the DCGM exporter's dependency row: installed is not
  // running, so the row says both.
  const nvidiaEntry = (inferenceNodeId = 'node-1') => {
    const entry = inferenceNodeInventoryEntryFixture(
      undefined,
      undefined,
      [fullyCapableNvidiaDetectionFixture()],
    )
    entry.inference_node_id = inferenceNodeId
    entry.overview.inference_node_id = inferenceNodeId
    return entry
  }

  it('shows the failed state with its reason and the error report to open', async () => {
    const entry = nvidiaEntry()
    entry.overview.gpu_health_monitoring_state = 'failed'
    entry.overview.gpu_health_monitoring_failure_reason =
      'the DCGM exporter container started but never answered on its metrics port'
    entry.overview.gpu_health_monitoring_error_report_id =
      '01f105d3-2f5f-7cc1-8fa2-8b1d0e42d0d4'
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const exporterRow = wrapper.get('[data-testid="hardware-dependency-dcgm-exporter-node-1"]')
    const state = exporterRow.get('[data-testid="gpu-health-monitoring-node-1"]')
    expect(state.text()).toContain('failed')
    expect(state.attributes('title')).toContain('never answered on its metrics port')
    expect(wrapper.get('[data-testid="gpu-health-monitoring-failure-node-1"]').text())
      .toBe('GPU health monitoring failed')
    const dialog = await openProblemDialog(wrapper, 'gpu-health-monitoring-failure-open-node-1')
    expect(dialog.textContent).toContain('never answered on its metrics port')
    expect(dialog.textContent).toContain('restart the inference node')
    expect(dialog.textContent).toContain('Error report ID:')
    expect(dialog.textContent).toContain('01f105d3-2f5f-7cc1-8fa2-8b1d0e42d0d4')
    expect(dialog.querySelector('a')).not.toBeNull()
  })

  it('shows the version and a running monitor on the exporter row', async () => {
    const running = nvidiaEntry()
    running.overview.gpu_health_monitoring_state = 'running'
    const notApplicable = nvidiaEntry('node-2')
    notApplicable.overview.gpu_health_monitoring_state = 'not_applicable'
    withInferenceNodes(running, notApplicable)
    const wrapper = await mountCardsWithSettle()
    const exporterRow = wrapper.get('[data-testid="hardware-dependency-dcgm-exporter-node-1"]').text()
    expect(exporterRow).toContain('4.8.3')
    expect(exporterRow).toContain('running')
    expect(wrapper.get('[data-testid="gpu-health-monitoring-node-2"]').text())
      .toContain('not applicable')
    expect(wrapper.find('[data-testid^="gpu-health-monitoring-failure-"]').exists())
      .toBe(false)
  })

  it('shows the absence marker and no failure banner when the state is not reported', async () => {
    withInferenceNodes(nvidiaEntry())
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.get('[data-testid="gpu-health-monitoring-node-1"]').text()).toContain('N/A')
    expect(wrapper.find('[data-testid^="gpu-health-monitoring-failure-"]').exists())
      .toBe(false)
  })
})

describe('the restart action in the node menu', () => {
  async function openNodeMenu(wrapper: ReturnType<typeof mountCards>) {
    const trigger = wrapper.get('button[aria-label^="Actions for "]')
    // The menu opens from the keyboard exactly as from a pointer, and happy-dom
    // delivers keyboard events without the pointer-capture API reka-ui needs.
    await trigger.trigger('keydown', { key: 'Enter' })
    await settle()
    const items = Array.from(document.body.querySelectorAll<HTMLElement>('[role="menuitem"]'))
    return items.map((item) => ({ element: item, label: item.textContent?.trim() ?? '' }))
  }

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('sits directly below Software update', async () => {
    const wrapper = await mountCardsWithSettle()
    const labels = (await openNodeMenu(wrapper)).map((item) => item.label)
    const softwareUpdate = labels.indexOf('Software update…')
    expect(softwareUpdate).toBeGreaterThanOrEqual(0)
    expect(labels[softwareUpdate + 1]).toBe('Restart service…')
  })

  it('asks first, then asks the control plane to restart that inference node', async () => {
    vi.mocked(axios.post).mockReset().mockResolvedValue({ data: { inference_node_id: 'node-1' } })
    const confirmSpy = stubConfirm().mockReturnValue(true)
    const wrapper = await mountCardsWithSettle()
    const restart = (await openNodeMenu(wrapper)).find((item) => item.label === 'Restart service…')
    expect(restart).toBeDefined()
    restart?.element.click()
    await settle()
    expect(confirmSpy).toHaveBeenCalledOnce()
    expect(confirmSpy.mock.calls[0][0]).toContain('keep serving')
    expect(axios.post).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/restart',
      { inference_node_id: 'node-1' },
    )
  })

  it('shows a failed update also when the store holds its most notices', async () => {
    const { toast } = await import('vue-sonner')
    const toastError = vi.spyOn(toast, 'error')
    toastError.mockClear()
    const notice = (phase: string, message: string) => ({
      inference_node_id: 'node-1', phase, message, occurred_at: '2026-09-18T19:00:00Z',
    })
    liveStats.softwareUpdateNotices = Array.from({ length: 100 }, () => notice('failed', '___probe___ old'))
    await mountCardsWithSettle()
    liveStats.softwareUpdateNotices = [
      ...liveStats.softwareUpdateNotices.slice(-99), notice('failed', '___probe___ new'),
    ]
    await settle()
    expect(toastError.mock.calls.map((call) => call[1]?.description)).toEqual(['___probe___ new'])
    liveStats.softwareUpdateNotices = []
  })

  it('leaves a failure that earned an error report to the report toast, never a second bare one', async () => {
    const { toast } = await import('vue-sonner')
    const toastError = vi.spyOn(toast, 'error')
    const { markErrorReportToastShown } = await import('@/utils/errorReportToast')
    const failure = {
      message: 'Request failed with status code 404',
      config: { method: 'post', url: '/api/v1/inference-nodes/restart' },
      response: { status: 404, data: { error_report_id: 'report-1', detail: 'Not served' } },
    }
    markErrorReportToastShown(failure)
    vi.mocked(axios.post).mockReset().mockRejectedValue(failure)
    stubConfirm().mockReturnValue(true)
    const wrapper = await mountCardsWithSettle()
    const restart = (await openNodeMenu(wrapper)).find((item) => item.label === 'Restart service…')
    expect(restart).toBeDefined()
    restart?.element.click()
    await settle()
    expect(axios.post).toHaveBeenCalled()
    expect(toastError).not.toHaveBeenCalled()
  })

  it('names the call and the status when the answer carried no explanation', async () => {
    const { toast } = await import('vue-sonner')
    const toastError = vi.spyOn(toast, 'error')
    vi.mocked(axios.post).mockReset().mockRejectedValue({
      message: 'Request failed with status code 502',
      config: { method: 'post', url: '/api/v1/inference-nodes/restart' },
      response: { status: 502, data: '' },
    })
    stubConfirm().mockReturnValue(true)
    const wrapper = await mountCardsWithSettle()
    const restart = (await openNodeMenu(wrapper)).find((item) => item.label === 'Restart service…')
    expect(restart).toBeDefined()
    restart?.element.click()
    await settle()
    expect(toastError).toHaveBeenCalledOnce()
    const description = String(
      (toastError.mock.calls[0][1] as { componentProps?: { text: string } }).componentProps?.text,
    )
    expect(description).toContain('POST /api/v1/inference-nodes/restart')
    expect(description).toContain('HTTP 502')
  })

  it('links the error report a refused restart carries', async () => {
    const { toast } = await import('vue-sonner')
    const toastError = vi.spyOn(toast, 'error')
    vi.mocked(axios.post).mockReset().mockRejectedValue({
      message: 'Request failed with status code 409',
      config: { method: 'post', url: '/api/v1/inference-nodes/restart' },
      response: {
        status: 409,
        data: {
          detail: 'Inference node gpu-host-01 did not confirm the restart in time.',
          error_report_id: '01a0e193-2643-794a-bdfc-eff89004127e',
        },
      },
    })
    stubConfirm().mockReturnValue(true)
    const wrapper = await mountCardsWithSettle()
    const restart = (await openNodeMenu(wrapper)).find((item) => item.label === 'Restart service…')
    expect(restart).toBeDefined()
    restart?.element.click()
    await settle()
    expect(toastError).toHaveBeenCalledOnce()
    const options = toastError.mock.calls[0][1] as {
      componentProps?: { buttons: { label: string }[] }
    }
    expect(options.componentProps?.buttons.map((button) => button.label))
      .toContain('Open error report')
  })

  it('sends nothing when the operator cancels', async () => {
    vi.mocked(axios.post).mockReset()
    stubConfirm().mockReturnValue(false)
    const wrapper = await mountCardsWithSettle()
    const restart = (await openNodeMenu(wrapper)).find((item) => item.label === 'Restart service…')
    expect(restart).toBeDefined()
    restart?.element.click()
    await settle()
    expect(axios.post).not.toHaveBeenCalled()
  })
})

describe('the hostname and the nickname', () => {
  beforeEach(() => {
    vi.mocked(axios.post).mockReset().mockResolvedValue({ data: {} })
  })

  const byTestId = <T extends HTMLElement = HTMLElement>(testId: string): T | null =>
    document.body.querySelector<T>(`[data-testid="${testId}"]`)

  it('lists the hostname in the Connectivity box, right above the LAN address', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview = { ...entry.overview, display_name: 'lab-host', nickname: 'lab-host', hostname: 'host-a' }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()

    const connectivity = wrapper.get('[data-testid="node-connectivity-node-1"]').element
    const hostname = connectivity.querySelector('[data-testid="node-hostname-node-1"]')!
    expect(hostname.textContent).toContain('Hostname')
    expect(hostname.textContent).toContain('host-a')
    expect(hostname.nextElementSibling!.getAttribute('data-testid')).toBe('observed-lan-address-node-1')
  })

  it('saves a nickname from the pencil beside the title', async () => {
    withInferenceNodes(inferenceNodeInventoryEntryFixture())
    await mountCardsWithSettle()

    byTestId<HTMLButtonElement>('node-nickname-edit-node-1')!.click()
    await settle()
    expect(byTestId('node-nickname-dialog')).not.toBeNull()
    const input = byTestId<HTMLInputElement>('node-nickname-input')!
    // No nickname yet: the field is empty, the hostname its placeholder, and the text
    // says an empty save names the node by its hostname.
    expect(input.value).toBe('')
    expect(input.placeholder).toBe('gpu-host-01')
    expect(byTestId('node-nickname-remove')).toBeNull()
    expect(byTestId('node-nickname-dialog')!.textContent)
      .toContain('Save it empty to remove the nickname and use the hostname')

    input.value = 'lab-host'
    input.dispatchEvent(new Event('input'))
    await settle()
    byTestId<HTMLButtonElement>('node-nickname-save')!.click()
    await settle()

    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/set-nickname',
      { inference_node_id: 'node-1', nickname: 'lab-host' },
    )
    expect(byTestId('node-nickname-dialog')).toBeNull()
  })

  it('saving it empty removes the nickname, so the node is named by its hostname again', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview = { ...entry.overview, display_name: 'lab-host', nickname: 'lab-host' }
    withInferenceNodes(entry)
    await mountCardsWithSettle()

    byTestId<HTMLButtonElement>('node-nickname-edit-node-1')!.click()
    await settle()
    const input = byTestId<HTMLInputElement>('node-nickname-input')!
    expect(input.value).toBe('lab-host')
    input.value = '   '
    input.dispatchEvent(new Event('input'))
    await settle()
    byTestId<HTMLButtonElement>('node-nickname-save')!.click()
    await settle()

    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/set-nickname',
      { inference_node_id: 'node-1', nickname: null },
    )
  })
})

describe('the models ready to deploy on a node', () => {
  function withReadyToDeploy(
    readyToDeploy: ModelArtifactInventorySnapshot['inference_nodes_by_id'][string]['ready_to_deploy_deploy_profiles'],
  ): void {
    liveStats.modelArtifactInventory = {
      generated_at: '2026-09-07T09:00:00Z',
      inference_nodes_by_id: {
        'node-1': modelArtifactInventoryFixture({ ready_to_deploy_deploy_profiles: readyToDeploy }),
      },
      deploy_profile_download_statuses: [],
    }
  }

  const qwen = {
    model_catalog_id: 'onprem-ai',
    deploy_profile_path: 'qwen3-32b',
    deploy_profile_display_name: 'Qwen3 32B',
    deploy_profile_display_subtitle: 'NVFP4',
  }

  async function openActions(wrapper: MountedCards): Promise<void> {
    await wrapper.get('[data-testid="ready-to-deploy-node-1-qwen3-32b-actions"]').trigger('keydown', { key: 'Enter' })
    await settle()
  }

  it('lists each cached, undeployed model by name, and its menu\'s Deploy opens its deploy page', async () => {
    withReadyToDeploy([qwen])
    const wrapper = await mountCardsWithSettle()

    const section = wrapper.get('[data-testid="ready-to-deploy-node-1"]')
    expect(section.text()).toContain('Cached models:')
    const entry = wrapper.get('[data-testid="ready-to-deploy-node-1-qwen3-32b"]')
    expect(entry.text()).toContain('Qwen3 32B')
    expect(entry.text()).toContain('NVFP4')

    await openActions(wrapper)
    document.body.querySelector<HTMLElement>('[data-testid="ready-to-deploy-node-1-qwen3-32b-deploy"]')!.click()
    await settle()
    expect(routerPush).toHaveBeenCalledWith({
      name: RouteNames.Deploy,
      query: { catalog: 'onprem-ai', profile: 'qwen3-32b' },
    })
  })

  it('deletes a cached model\'s downloads after the operator confirms, and nothing without', async () => {
    withReadyToDeploy([qwen])
    vi.mocked(axios.post).mockReset().mockResolvedValue({
      data: {
        removed_model_weight_keys: ['onprem-ai/qwen'],
        removed_model_image_ids: [],
        kept_model_weight_keys: [],
        kept_model_image_ids: ['vllm/vllm-openai:v1'],
      },
    })
    const confirm = stubConfirm().mockReturnValueOnce(false).mockReturnValueOnce(true)
    const wrapper = await mountCardsWithSettle()

    await openActions(wrapper)
    document.body.querySelector<HTMLElement>('[data-testid="ready-to-deploy-node-1-qwen3-32b-delete"]')!.click()
    await settle()
    expect(confirm.mock.calls[0][0]).toContain('except those another model there needs too')
    expect(axios.post).not.toHaveBeenCalled()

    await openActions(wrapper)
    document.body.querySelector<HTMLElement>('[data-testid="ready-to-deploy-node-1-qwen3-32b-delete"]')!.click()
    await settle()
    expect(axios.post).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/model-artifacts/deploy-profiles/remove',
      { inference_node_id: 'node-1', model_catalog_id: 'onprem-ai', deploy_profile_path: 'qwen3-32b' },
    )
    confirm.mockRestore()
  })

  it('is always drawn: None when nothing waits, loading before the snapshot', async () => {
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.get('[data-testid="ready-to-deploy-node-1"]').text()).toContain('Loading')

    withReadyToDeploy([])
    await settle()
    expect(wrapper.find('[data-testid="ready-to-deploy-none-node-1"]').exists()).toBe(true)
  })
})

describe('the CPU and RAM boxes of the Machine tab', () => {
  it('show the cores and threads, the memory and swap in use of their totals', async () => {
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.get('[data-testid="host-cpu-counts-node-1"]').text()).toBe('32 cores · 64 threads')
    expect(wrapper.get('[data-testid="host-ram-used-node-1"]').text()).toBe('64 GiB of 512 GiB')
    expect(wrapper.get('[data-testid="host-swap-node-1"]').text()).toBe('Swap 1.0 GiB of 8.0 GiB')
  })
})

// One card that cannot be drawn must never empty the list, and it must never
// fail quietly: the broken card keeps its place, names the node, says what
// happened and what to do next, and the error reaches the console with the
// node's id. This is the regression for the incident where a snapshot lacked
// the control plane's per-node connection status, every card's render threw,
// and the Servers page showed an empty list while two nodes were connected.
describe('the per-card error boundary of the Servers list', () => {
  it('keeps every other card drawn and says why when one card cannot be drawn', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
    // The real shape of the incident: the field is simply absent from the
    // snapshot, because the control plane that answered predates the release
    // this page was built from.
    const broken = inferenceNodeInventoryEntryFixture()
    const overviewWithoutStatus: Partial<InferenceNodeOverview> = { ...broken.overview }
    delete overviewWithoutStatus.operator_connection_status
    broken.inference_node_id = 'node-2'
    broken.overview = {
      ...overviewWithoutStatus,
      inference_node_id: 'node-2',
      display_name: 'gpu-host-unprintable',
      hostname: 'gpu-host-unprintable',
    } as InferenceNodeOverview
    withInferenceNodes(inferenceNodeInventoryEntryFixture(), broken)

    const wrapper = mountCards()
    await settle()

    // The broken card is still drawn, in its own place, as a compact error
    // box naming the node by the snapshot's own display name and id.
    const cardError = wrapper.get('[data-testid="node-card-error-node-2"]')
    const cardErrorText = cardError.text()
    expect(cardErrorText).toContain('gpu-host-unprintable')
    expect(cardErrorText).toContain('node-2')
    // The box carries the error itself and the next step, in operator words.
    expect(cardErrorText).toMatch(
      /This server's card could not be drawn: .+\. Reload the page; if it stays, the control plane and this page are on different versions: restart the development session or update the control plane\./,
    )

    // The other node's card drew normally.
    expect(wrapper.get('[data-testid="node-identity-node-1"]').text()).toContain('gpu-host-01')
    expect(wrapper.get('[data-testid="node-status-node-1"]').text()).toBe('Connected')

    // The error went to the console with the node's id, for debugging.
    expect(
      consoleError.mock.calls.some((call) => call.some((part) => String(part).includes('node-2'))),
    ).toBe(true)
  })
})

// The frontend renders what it gets, and an optional field an older snapshot
// does not carry is a version mismatch rendered as absent, never as an
// invented value and never as a crash: each field the current releases add
// shows the absence marker the page already uses.
describe('server-card fields an older snapshot does not carry', () => {
  it('renders the card with the page absence marker for every absent versioned field', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    const overviewWithoutFields: Partial<InferenceNodeOverview> = { ...entry.overview }
    delete overviewWithoutFields.update_required
    delete overviewWithoutFields.update_required_reason
    delete overviewWithoutFields.control_plane_address_fallback
    entry.overview = overviewWithoutFields as InferenceNodeOverview
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    // The card drew: none of these absences takes the card or the list down.
    expect(wrapper.get('[data-testid="node-identity-node-1"]').text()).toContain('gpu-host-01')
    // A flag that never arrived draws no update banner: its subject is absent.
    expect(wrapper.find('[data-testid="update-required-node-1"]').exists()).toBe(false)
    // The always-drawn fallback address row answers with the absence marker.
    expect(wrapper.get('[data-testid="control-plane-address-fallback-node-1"]').text())
      .toContain('N/A')
  })

  it('shows the absence marker for the update sentence when the flag arrived without it', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    const overviewWithoutReason: Partial<InferenceNodeOverview> = {
      ...entry.overview,
      update_required: true,
    }
    delete overviewWithoutReason.update_required_reason
    entry.overview = overviewWithoutReason as InferenceNodeOverview
    withInferenceNodes(entry)

    const wrapper = mountCards()
    await settle()

    const dialog = await openProblemDialog(wrapper, 'update-required-open-node-1')
    expect(dialog.querySelector('[data-testid="update-required-reason-node-1"]')?.textContent?.trim()).toBe('N/A')
  })
})

describe('the maintenance of a node', () => {
  async function openNodeMenu(wrapper: ReturnType<typeof mountCards>) {
    await wrapper.get('button[aria-label^="Actions for "]').trigger('keydown', { key: 'Enter' })
    await settle()
    return Array.from(document.body.querySelectorAll<HTMLElement>('[role="menuitem"]'))
  }

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('draws both actions always, the one that does not apply disabled with the control plane\'s reason', async () => {
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.find('[data-testid="node-maintenance-node-1"]').exists()).toBe(false)
    await openNodeMenu(wrapper)
    const start = document.body.querySelector<HTMLElement>('[data-testid="maintenance-start-node-1"]')
    const end = document.body.querySelector<HTMLElement>('[data-testid="maintenance-end-node-1"]')
    expect(start?.getAttribute('data-disabled')).toBeNull()
    expect(end?.hasAttribute('data-disabled')).toBe(true)
    expect(document.body.querySelector('[data-testid="maintenance-end-unavailable-node-1"]')?.getAttribute('aria-label'))
      .toBe('gpu-host-1 is not in maintenance.')
  })

  it('shows the maintenance beside the connection with the control plane\'s sentence', async () => {
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.maintenance = {
      phase: 'in-maintenance',
      reason: 'operator-requested',
      note: '___probe___ replacing GPU 2',
      requester: { kind: 'node-command-user', request_id: null, node_command_user: '___probe___-user' },
      grace_period_ends_at: null,
      changed_at: '2026-11-14T10:00:00Z',
      observed_at: '2026-11-14T10:00:00Z',
    }
    entry.overview.maintenance_display = {
      in_maintenance: true,
      label: 'In maintenance',
      message: '___probe___ the control plane\'s sentence',
      start_unavailable_reason: 'gpu-host-1 is in maintenance already.',
      end_unavailable_reason: null,
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    const badge = wrapper.get('[data-testid="node-maintenance-node-1"]')
    expect(badge.text()).toContain('In maintenance')
    expect(badge.attributes('title')).toBe('___probe___ the control plane\'s sentence')
    expect(wrapper.get('[data-testid="node-identity-node-1"]').find('[data-testid="node-maintenance-node-1"]').exists()).toBe(true)
  })

  it('starts a maintenance with the note and grace period the operator typed', async () => {
    vi.mocked(axios.post).mockReset().mockResolvedValue({ data: {} })
    const wrapper = await mountCardsWithSettle()
    await openNodeMenu(wrapper)
    document.body.querySelector<HTMLElement>('[data-testid="maintenance-start-node-1"]')?.click()
    await settle()
    const note = document.body.querySelector<HTMLInputElement>('[data-testid="node-maintenance-note"]')
    const grace = document.body.querySelector<HTMLInputElement>('[data-testid="node-maintenance-grace-period"]')
    expect(note).not.toBeNull()
    expect(grace?.value).toBe('180')
    note!.value = '___probe___ replacing GPU 2'
    note!.dispatchEvent(new Event('input'))
    grace!.value = '300'
    grace!.dispatchEvent(new Event('input'))
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="node-maintenance-start"]')?.click()
    await settle()
    expect(axios.post).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/start-maintenance',
      { inference_node_id: 'node-1', note: '___probe___ replacing GPU 2', grace_period_seconds: 300 },
    )
  })
})

describe('the maintenance grace period countdown', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('counts down to the deadline the node reported, once a second', async () => {
    vi.useFakeTimers({ now: Date.parse('2026-11-14T10:00:00Z'), toFake: ['Date', 'setInterval', 'clearInterval'] })
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.maintenance = {
      phase: 'entering-maintenance',
      reason: 'operator-requested',
      note: null,
      requester: { kind: 'control-plane-request', request_id: '___probe___', node_command_user: null },
      grace_period_ends_at: '2026-11-14T10:01:30Z',
      changed_at: '2026-11-14T10:00:00Z',
      observed_at: '2026-11-14T10:00:00Z',
    }
    entry.overview.maintenance_display = {
      in_maintenance: true,
      label: 'Entering maintenance',
      message: '___probe___',
      start_unavailable_reason: 'already',
      end_unavailable_reason: null,
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    expect(wrapper.get('[data-testid="node-maintenance-countdown-node-1"]').text()).toBe('· stops work in 1m 30s')
    await vi.advanceTimersByTimeAsync(31_000)
    expect(wrapper.get('[data-testid="node-maintenance-countdown-node-1"]').text()).toBe('· stops work in 59s')
  })
})

describe('a maintenance command on its way', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('disables both actions with a spinner until the node answers, so a second click sends nothing', async () => {
    let answer: (value: unknown) => void = () => {}
    vi.mocked(axios.post).mockReset().mockImplementation(() => new Promise((resolve) => { answer = resolve }))
    const entry = inferenceNodeInventoryEntryFixture()
    entry.overview.maintenance_display = {
      in_maintenance: true,
      label: 'In maintenance',
      message: '___probe___',
      start_unavailable_reason: 'already',
      end_unavailable_reason: null,
    }
    withInferenceNodes(entry)
    const wrapper = await mountCardsWithSettle()
    await wrapper.get('button[aria-label^="Actions for "]').trigger('keydown', { key: 'Enter' })
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="maintenance-end-node-1"]')?.click()
    await settle()
    expect(axios.post).toHaveBeenCalledTimes(1)
    await wrapper.get('button[aria-label^="Actions for "]').trigger('keydown', { key: 'Enter' })
    await settle()
    const end = document.body.querySelector<HTMLElement>('[data-testid="maintenance-end-node-1"]')
    expect(end?.hasAttribute('data-disabled')).toBe(true)
    expect(document.body.querySelector('[data-testid="maintenance-command-pending-node-1"]')).not.toBeNull()
    end?.click()
    await settle()
    expect(axios.post).toHaveBeenCalledTimes(1)
    answer({ data: {} })
    await settle()
  })
})

describe('the deploy profile list the cards name profiles from', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('is read once from the shared list, never again on a timer', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
    const listReads = () =>
      vi.mocked(axios.get).mock.calls.filter(([url]) => url === '/api/v1/model-catalog/deploy-profiles/list').length
    await mountCardsWithSettle()
    expect(listReads()).toBe(1)

    await vi.advanceTimersByTimeAsync(120_000)
    expect(listReads()).toBe(1)
  })
})
