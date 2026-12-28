import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { reactive } from 'vue'
import { toast } from 'vue-sonner'
import InferenceServiceReplicaList from '@/components/InferenceServiceReplicaList.vue'
import { deployProfileKey } from '@/utils/modelCatalogDeployProfiles'
import { markErrorReportToastShown } from '@/utils/errorReportToast'
import { copyToClipboard } from '@/utils/clipboard'
import {
  restartInferenceServiceReplicas,
  retryInferenceServiceReplicas,
  undeployInferenceServiceReplicas,
} from '@/utils/inferenceServiceCommands'
import { inspectContainer, type ContainerInspectView } from '@/utils/containerInspectCommands'
import {
  GPU_UUID_A,
  inferenceNodeReplicaInventoryFixture,
  inferenceServiceInventoryFixture,
  replicaViewFixture,
} from '@/testing/inferenceServiceInventoryFixture'
import { inferenceNodeInventoryEntryFixture } from '@/testing/inferenceNodeInventoryFixture'

const liveStats = reactive({
  inferenceServiceInventory: null as unknown,
  // The Servers page's usage feed: each container's CPU and memory window.
  inferenceNodeUsageHistory: null as unknown,
  // The node's hardware inventory: where each GPU's memory capacity comes from.
  inferenceNodeInventory: null as unknown,
  // The console log composable's store needs: the connection flag the panel
  // watches for its banners, the per-stream views, and the per-stream
  // subscription refcount the composable drives.
  connected: false,
  consoleLogStreamViews: new Map(),
  subscribeConsoleLogStream: vi.fn(),
  unsubscribeConsoleLogStream: vi.fn(),
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStatsStore: () => liveStats,
}))
// The GPU process view (rendered inside every replica row's card) reads the
// auth store for its session; the tests never open it, so the store is a stub.
vi.mock('@/stores/auth', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/auth')>()),
  useAuthStore: () => ({ session: { token: 'test-token' } }),
}))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn() }))
// The console log panel is stubbed: its own test file pins its behavior
// (the terminal cannot run under jsdom at all), and what this list owes is
// the binding -- the panel mounted with the replica's stream id.
vi.mock('@/components/ConsoleLogPanel.vue', () => ({
  default: {
    name: 'ConsoleLogPanel',
    props: ['consoleLogStreamId', 'title', 'heightClass', 'archived', 'showHeader'],
    template:
      '<div data-testid="console-log-panel-stub" :data-archived="archived">{{ consoleLogStreamId }}</div>',
  },
}))
// The live logs panel owns the follow's lease (its own test file pins it);
// what this list owes is opening it for the right replica.
vi.mock('@/components/ReplicaLiveLogPanel.vue', () => ({
  default: {
    name: 'ReplicaLiveLogPanel',
    props: ['inferenceServiceReplicaId', 'heightClass'],
    template:
      '<div data-testid="replica-live-log-panel-stub">{{ inferenceServiceReplicaId }}</div>',
  },
}))
vi.mock('@/utils/inferenceServiceCommands', () => ({
  undeployInferenceServiceReplicas: vi.fn(),
  restartInferenceServiceReplicas: vi.fn(),
  retryInferenceServiceReplicas: vi.fn(),
}))
// The container details dialog reads the container from the inference node when it
// opens; the tests answer that read.
vi.mock('@/utils/containerInspectCommands', () => ({ inspectContainer: vi.fn() }))

/** What the inference node answers about the vllm container, redacted on the node. */
function containerInspectFixture(overrides: Partial<ContainerInspectView> = {}): ContainerInspectView {
  return {
    observed_at: '2026-09-28T07:00:00Z',
    inspect_json: JSON.stringify({
      Id: 'container-id-vllm',
      Config: { Env: ['HF_TOKEN=<redacted>', 'PATH=<redacted>'] },
    }),
    process_titles: ['UID', 'PID', 'CMD'],
    processes: [['root', '4242', 'python3 -m vllm.entrypoints.openai.api_server']],
    mounts: [
      {
        source: '/srv/weights/apertus',
        destination: '/models',
        read_only: true,
        type: 'bind',
        filesystem_device: '/dev/nvme1n1',
        filesystem_mount_point: '/srv',
        filesystem_total_bytes: 4_000_000_000_000,
        filesystem_available_bytes: 1_500_000_000_000,
        filesystem_error: '',
      },
      {
        source: '/var/lib/docker/volumes/cache/_data',
        destination: '/cache',
        read_only: false,
        type: 'volume',
        filesystem_device: '/dev/sda1',
        filesystem_mount_point: '/',
        filesystem_total_bytes: null,
        filesystem_available_bytes: null,
        filesystem_error: 'could not measure the filesystem / holding it: permission denied',
      },
    ],
    ...overrides,
  }
}

// Keyed by catalog and path, as the shared deploy profile list keys its rows.
const deployProfilesById = {
  [deployProfileKey('onprem-ai', 'apertus-8b-instruct')]: {
    name: 'Apertus 8B Instruct',
    subtitle: 'FP8',
    logo_url: null,
  },
}

/** Open a replica's actions menu and choose one of its items. The menu
 * opens from the keyboard: jsdom has no PointerEvent, so the pointer path
 * cannot be driven here. */
async function chooseReplicaAction(
  wrapper: { get: (selector: string) => { trigger: (event: string, options?: object) => Promise<void> } },
  replicaId: string,
  action: 'restart' | 'undeploy' | 'console-log' | 'live-logs',
): Promise<void> {
  await wrapper.get(`[data-testid="replica-actions-${replicaId}"]`).trigger('keydown', { key: 'Enter' })
  await settle()
  const item = document.body.querySelector<HTMLElement>(`[data-testid="replica-${action}-${replicaId}"]`)
  if (!item) throw new Error(`menu item replica-${action}-${replicaId} not found`)
  item.click()
}

const mountedLists: Array<{ unmount: () => void }> = []

function mountList() {
  const wrapper = mount(InferenceServiceReplicaList, {
    props: { inferenceNodeId: 'node-1', deployProfilesById },
    attachTo: document.body,
    // The real RouterLink needs a router instance; the error report link is
    // the only one this list renders, and the tests read its target.
    global: {
      stubs: {
        ModelLogoTile: true,
        RouterLink: { props: ['to'], template: '<a :href="to"><slot /></a>' },
        // The tooltip needs the provider the app mounts once at its root; its
        // parts render inline here so the trigger and its text are both readable.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
      },
    },
  })
  mountedLists.push(wrapper)
  return wrapper
}

/** Click an alert icon (the shared InfoHint) on a replica row and return the
 * dialog it opens, which renders into document.body. */
async function openHintDialog(wrapper: ReturnType<typeof mountList>, openTestId: string): Promise<HTMLElement> {
  await wrapper.get(`[data-testid="${openTestId}"]`).trigger('click')
  await settle()
  const dialog = document.body.querySelector<HTMLElement>('[role="dialog"]')
  expect(dialog).not.toBeNull()
  return dialog!
}

/** An element's words as the flex gap lays them out: one space between each leaf. */
function spacedText(wrapper: { element: Element }): string {
  const leaves: string[] = []
  const walker = document.createTreeWalker(wrapper.element, NodeFilter.SHOW_TEXT)
  for (let node = walker.nextNode(); node !== null; node = walker.nextNode()) {
    const text = node.textContent?.trim()
    if (text) leaves.push(text)
  }
  return leaves.join(' ')
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function withReplica(overrides = {}) {
  liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([
    inferenceNodeReplicaInventoryFixture({
      inference_service_replicas_by_id: { 'replica-1': replicaViewFixture(overrides) },
    }),
  ])
}

beforeEach(() => {
  withReplica()
  liveStats.inferenceNodeUsageHistory = null
  liveStats.inferenceNodeInventory = {
    inference_nodes_by_id: { 'node-1': inferenceNodeInventoryEntryFixture() },
  }
  vi.mocked(undeployInferenceServiceReplicas).mockReset().mockResolvedValue(undefined)
  vi.mocked(restartInferenceServiceReplicas).mockReset()
  vi.mocked(retryInferenceServiceReplicas).mockReset()
  vi.mocked(inspectContainer).mockReset().mockResolvedValue(containerInspectFixture())
})

// A list left mounted keeps reacting to the next test's snapshots; with its
// actions menu in the tree, it would patch against a body cleared under it.
// Unmounting twice (a test that already unmounted) is a no-op.
afterEach(() => {
  mountedLists.splice(0).forEach((wrapper) => wrapper.unmount())
  document.body.innerHTML = ''
})

describe('InferenceServiceReplicaList, pinned env files', () => {
  const pinned = {
    position: 0,
    env_file_id: 'env-file-1',
    env_file_name: 'shared',
    env_file_name_as_rendered: 'shared.env',
    env_file_version_id: 'env-file-1-v2',
    env_file_version_number: 2,
    env_file_sha256: 'b'.repeat(64),
    env_file_version_deleted: false,
    newest_env_file_version_number: 2,
    behind_newest_env_file_version: false,
  }

  it('names each pinned env file with its version and SHA-256, and no badge when current', () => {
    withReplica({ pinned_env_files: [pinned] })
    const wrapper = mountList()
    const row = document.body.querySelector('[data-testid="replica-env-file-replica-1-0"]')!
    expect(row.textContent).toContain('shared.env')
    expect(row.textContent).toContain('version 2')
    expect(row.textContent).toContain('b'.repeat(12))
    expect(row.textContent).not.toContain('behind')
    expect(row.textContent).not.toContain('removed')
    wrapper.unmount()
  })

  it('shows a pin behind the newest version as behind', () => {
    withReplica({
      pinned_env_files: [{ ...pinned, newest_env_file_version_number: 3, behind_newest_env_file_version: true }],
    })
    const wrapper = mountList()
    const row = document.body.querySelector('[data-testid="replica-env-file-replica-1-0"]')!
    expect(row.textContent).toContain('behind')
    expect(row.querySelector('[title]')?.getAttribute('title')).toContain('SHA-256')
    wrapper.unmount()
  })

  it('shows a pinned version that was deleted as removed, never as current', () => {
    withReplica({
      pinned_env_files: [{
        ...pinned,
        env_file_version_deleted: true,
        newest_env_file_version_number: null,
        behind_newest_env_file_version: false,
      }],
    })
    const wrapper = mountList()
    const row = document.body.querySelector('[data-testid="replica-env-file-replica-1-0"]')!
    expect(row.textContent).toContain('removed')
    expect(row.innerHTML).toContain('Save a new version of shared under Configuration → Env files')
    wrapper.unmount()
  })
})

describe('InferenceServiceReplicaList', () => {
  it('opens the live logs of the replica from the actions menu, on every replica', async () => {
    const wrapper = mountList()
    await chooseReplicaAction(wrapper, 'replica-1', 'live-logs')
    await settle()
    const dialog = document.body.querySelector('[role="dialog"]')
    expect(dialog!.textContent).toContain('Live logs:')
    expect(dialog!.querySelector('[data-testid="replica-live-log-panel-stub"]')!.textContent)
      .toBe('replica-1')
    // Closing the dialog unmounts the panel, which is what stops the follow.
    document.body.querySelector<HTMLElement>('[data-testid="replica-console-log-close"]')!.click()
    await settle()
    expect(document.body.querySelector('[data-testid="replica-live-log-panel-stub"]')).toBeNull()
    wrapper.unmount()
  })

  it('always shows the deployment log item, disabled with its reason when the replica has none', async () => {
    const wrapper = mountList()
    // The fixture's replica is READY with no stream: the item is still there,
    // disabled, and its info icon says why.
    await wrapper.get('[data-testid="replica-actions-replica-1"]').trigger('keydown', { key: 'Enter' })
    await settle()
    const item = document.body.querySelector('[data-testid="replica-console-log-replica-1"]')
    expect(item).not.toBeNull()
    expect(item!.hasAttribute('data-disabled')).toBe(true)
    expect(item!.textContent).toContain('Deployment log')
    expect(document.body.querySelector('[data-testid="replica-console-log-unavailable-replica-1"]')!
      .getAttribute('aria-label')).toContain('the inference node records one only for container models it deployed since it last restarted')
    ;(item as HTMLElement).click()
    await settle()
    expect(document.body.querySelector('[data-testid="console-log-panel-stub"]')).toBeNull()
    wrapper.unmount()

    withReplica({ console_log_stream_id: '0b6f60d1-93b1-4e8f-8b0e-30cb2f38d0a3' })
    const deploying = mountList()
    // Nothing on the card itself: the log opens from the menu, in a dialog.
    expect(document.body.querySelector('[data-testid="console-log-panel-stub"]')).toBeNull()
    // With a log to open, the item is enabled and carries no reason icon.
    await deploying.get('[data-testid="replica-actions-replica-1"]').trigger('keydown', { key: 'Enter' })
    await settle()
    expect(document.body.querySelector('[data-testid="replica-console-log-replica-1"]')!
      .hasAttribute('data-disabled')).toBe(false)
    expect(document.body.querySelector('[data-testid="replica-console-log-unavailable-replica-1"]')).toBeNull()
    ;(document.body.querySelector('[data-testid="replica-console-log-replica-1"]') as HTMLElement).click()
    await settle()
    const dialog = document.body.querySelector('[role="dialog"]')
    expect(dialog).not.toBeNull()
    expect(dialog!.textContent).toContain('Deployment log:')
    const panel = dialog!.querySelector('[data-testid="console-log-panel-stub"]')
    // The binding, not just the mount: the panel carries the replica's stream,
    // which is archived, so it can be read after its live window is gone.
    expect(panel!.textContent).toBe('0b6f60d1-93b1-4e8f-8b0e-30cb2f38d0a3')
    expect(panel!.getAttribute('data-archived')).toBe('true')
    // The close button in the corner ends it, and with it the subscription.
    document.body.querySelector<HTMLElement>('[data-testid="replica-console-log-close"]')!.click()
    await settle()
    expect(document.body.querySelector('[data-testid="console-log-panel-stub"]')).toBeNull()
    deploying.unmount()
  })

  it('always lists Error reports, opening the Error reports page filtered by this replica', async () => {
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-actions-replica-1"]').trigger('keydown', { key: 'Enter' })
    await settle()
    const item = document.body.querySelector('[data-testid="replica-error-reports-replica-1"]')
    expect(item).not.toBeNull()
    expect(item!.textContent).toContain('Error reports')
    expect(item!.hasAttribute('data-disabled')).toBe(false)
    expect(item!.getAttribute('href')).toBe('/error-reports?inference_service_replica_id=replica-1')
    wrapper.unmount()
  })

  it('draws Error reports disabled with the reason for a replica without an id', async () => {
    withReplica({ inference_service_replica_id: '' })
    const wrapper = mountList()
    const trigger = document.body.querySelector<HTMLElement>('[data-testid^="replica-actions-"]')!
    trigger.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await settle()
    const item = document.body.querySelector('[data-testid="replica-error-reports-"]')
    expect(item).not.toBeNull()
    expect(item!.hasAttribute('data-disabled')).toBe(true)
    expect(item!.querySelector('[aria-label]')!.getAttribute('aria-label')).toContain('no replica id')
    wrapper.unmount()
  })

  it('names the deploy profile, the phase and the containers in operator words', () => {
    const wrapper = mountList()
    expect(wrapper.text()).toContain('Apertus 8B Instruct')
    // The subtitle tells this profile apart from others of the same model.
    expect(wrapper.get('[data-testid="replica-deploy-profile-subtitle-replica-1"]').text())
      .toBe('FP8')
    expect(wrapper.text()).toContain('Running')
    // The GPU by its short id, the complete UUID one hover or one copy away.
    expect(wrapper.text()).toContain('11111111')
    expect(wrapper.text()).not.toContain(GPU_UUID_A)
    expect(wrapper.get(`[data-testid="replica-gpu-${GPU_UUID_A}"] [data-testid="short-uuid"] [title]`).attributes('title')).toBe(GPU_UUID_A)
    expect(spacedText(wrapper.get(`[data-testid="replica-gpu-${GPU_UUID_A}"]`)))
      .toBe('11111111 VRAM: 61 GiB used / 84 GiB allocated / 96 GiB total')
    expect(wrapper.get('[data-testid="replica-gpus-replica-1"]').text()).toMatch(/^GPUs/)
    expect(wrapper.get('[data-testid="replica-containers-replica-1"]').text()).toMatch(/^Containers/)
    expect(wrapper.get('[data-testid="replica-container-replica-1-vllm"] [data-testid="replica-container-status"]').text())
      .toMatch(/^vllm - running - healthy/)
    expect(wrapper.text()).not.toContain('CONTAINER_STATE_')
    wrapper.unmount()
  })

  it('keeps an undeployed replica on its card as Stopping until the node has stopped it', async () => {
    // The card renders the control plane's stage and reason; Restart and Undeploy stay
    // drawn and are disabled with the reason.
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING',
      removal_requested_at: '2026-09-06T14:02:00Z',
      deploy_stage: 'STOPPING',
      deploy_stage_reason: 'Undeployed at 2026-12-28 14:02 UTC; the inference node is stopping it',
    })
    const wrapper = mountList()
    expect(wrapper.get('[data-testid="replica-deploy-stage-replica-1"]').text()).toContain('Stopping')
    expect(wrapper.get('[data-testid="replica-deploy-stage-reason-replica-1"]').attributes('aria-label'))
      .toBe('Undeployed at 2026-12-28 14:02 UTC; the inference node is stopping it')
    await wrapper.get('[data-testid="replica-actions-replica-1"]').trigger('keydown', { key: 'Enter' })
    await settle()
    for (const action of ['restart', 'undeploy']) {
      const item = document.body.querySelector<HTMLElement>(`[data-testid="replica-${action}-replica-1"]`)
      expect(item, action).not.toBeNull()
      expect(item!.getAttribute('data-disabled'), action).not.toBeNull()
      expect(
        document.body.querySelector(`[data-testid="replica-${action}-unavailable-replica-1"]`)
          ?.getAttribute('aria-label'),
      ).toContain('the inference node is stopping it')
    }
    wrapper.unmount()
  })

  it('shows the control plane\'s deploy stage, apart from the containers\' state', async () => {
    const serving = mountList()
    expect(serving.get('[data-testid="replica-deploy-stage-replica-1"]').text()).toMatch(/^API: Serving/)
    // The info icon is always drawn; with no reason it says what Serving means.
    expect(serving.get('[data-testid="replica-deploy-stage-reason-replica-1"]').attributes('aria-label'))
      .toContain('Clients reach this model through the API gateway')
    serving.unmount()

    // The containers run and pass their health check, but the gateway rejected the
    // route: the pill follows the control plane's stage, not the containers, and says
    // why in the control plane's own words.
    const routeReason = 'The API gateway has not accepted this replica\'s route (failed)'
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_READY',
      deploy_stage: 'UNAVAILABLE',
      deploy_stage_reason: routeReason,
      inference_gateway_route: {
        phase: 'INFERENCE_GATEWAY_ROUTE_PHASE_FAILED',
        inference_gateway_session_id: 'gateway-session-1',
        changed_at: '2026-09-06T09:06:00Z',
        error: {
          code: 'invalid-inference-gateway-route',
          message: 'The API gateway rejected replica-a because its route conflicts with replica-b',
          retryable: false,
          context: {},
        },
        api_gateway_control_plane_node_id: null,
      },
      inference_gateway_routes: [],
    })
    const failed = mountList()
    expect(failed.text()).toContain('Running')
    expect(failed.get('[data-testid="replica-container-replica-1-vllm"] [data-testid="replica-container-status"]').text())
      .toMatch(/^vllm - running - healthy/)
    expect(failed.get('[data-testid="replica-deploy-stage-replica-1"]').text()).toMatch(/^API: Unavailable/)
    expect(failed.get('[data-testid="replica-deploy-stage-replica-1"]').classes().join(' '))
      .toContain('amber')
    // The reason rides an info icon inside the pill, not a line of its own.
    expect(failed.get('[data-testid="replica-deploy-stage-reason-replica-1"]').attributes('aria-label'))
      .toBe(routeReason)
    expect(failed.get('[data-testid="replica-deploy-stage-replica-1"] [data-testid="tooltip-content"]').text())
      .toBe(routeReason)
    // The gateway's refusal is a short fact on the row; its reason is one click away.
    expect(failed.get('[data-testid="replica-gateway-error-replica-1"]').text()).toBe('Route rejected')
    expect(failed.text()).not.toContain('route conflicts with replica-b')
    const gatewayDialog = await openHintDialog(failed, 'replica-gateway-error-open-replica-1')
    expect(gatewayDialog.textContent).toContain('route conflicts with replica-b')
    failed.unmount()

    // A replica that downloads its weights is expected work: Preparing, never amber.
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING',
      deploy_stage: 'PREPARING',
      deploy_stage_reason: 'Downloading model weights (21.0 GiB of 50.0 GiB downloaded)',
      inference_gateway_route: null,
    })
    const preparing = mountList()
    expect(preparing.get('[data-testid="replica-deploy-stage-replica-1"]').text()).toMatch(/^API: Preparing/)
    expect(preparing.get('[data-testid="replica-deploy-stage-replica-1"]').classes().join(' '))
      .not.toContain('amber')
    expect(preparing.get('[data-testid="replica-deploy-stage-reason-replica-1"]').attributes('aria-label'))
      .toBe('Downloading model weights (21.0 GiB of 50.0 GiB downloaded)')
    preparing.unmount()

    // A replica serving at its capacity: amber, with the control plane's reason.
    withReplica({
      deploy_stage: 'SATURATED',
      deploy_stage_reason: 'Serving clients at its capacity: the newest test request was turned away for load',
    })
    const saturated = mountList()
    expect(saturated.get('[data-testid="replica-deploy-stage-replica-1"]').text()).toMatch(/^API: Saturated/)
    expect(saturated.get('[data-testid="replica-deploy-stage-replica-1"]').classes().join(' '))
      .toContain('amber')
    expect(saturated.get('[data-testid="replica-deploy-stage-reason-replica-1"]').attributes('aria-label'))
      .toContain('Serving clients at its capacity')
    saturated.unmount()
  })

  it('shows each running container\'s uptime from the start time the node reported', () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-09-06T12:16:00Z'))
    try {
      const wrapper = mountList()
      const uptime = wrapper.get('[data-testid="replica-container-replica-1-vllm"] [data-testid="replica-container-uptime"]')
      // Started 09:04:00, now 12:16:00.
      expect(uptime.text()).toBe('up 3h 12m')
      expect(uptime.attributes('title')).toMatch(/^Started /)
      wrapper.unmount()
    } finally {
      vi.useRealTimers()
    }
  })

  it('shows the short status line under the pills and the node\'s whole line behind the info icon', () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM',
      progress_percent: 40,
      status_message: 'GPU 0: 1.2 GiB used, need <= 1.0 GiB (stable 3 of 5 s)',
      status_summary: 'Waiting for GPU memory to be freed (40%)',
      deploy_stage: 'STARTING',
      deploy_stage_reason: 'GPU 0: 1.2 GiB used, need <= 1.0 GiB (stable 3 of 5 s) (40%)',
    })
    const wrapper = mountList()
    const line = wrapper.get('[data-testid="replica-status-message-replica-1"]').text()
    expect(line).toBe('Waiting for GPU memory to be freed (40%)')
    expect(wrapper.get('[data-testid="replica-deploy-stage-reason-replica-1"]').attributes('aria-label'))
      .toContain('GPU 0: 1.2 GiB used, need <= 1.0 GiB (stable 3 of 5 s)')
    expect(wrapper.get('[data-testid="replica-progress-replica-1"]').attributes('style'))
      .toContain('40%')
    expect(spacedText(wrapper.get(`[data-testid="replica-gpu-vram-replica-1-${GPU_UUID_A}"]`)))
      .toBe('VRAM: 61 GiB used / 84 GiB allocated / 96 GiB total')
    wrapper.unmount()
  })

  it('shows unmeasured VRAM as a question mark with the reason behind an info icon', () => {
    withReplica({
      gpu_allocations: [],
      desired_gpu_allocations: [{
        gpu_uuid: GPU_UUID_A,
        vram_allocated_bytes: 84 * 1024 ** 3,
        vram_engine_limit_bytes: 84 * 1024 ** 3,
        vram_used_bytes: null,
        vram_used_above_allocated: false,
      }],
    })
    const wrapper = mountList()
    const vram = wrapper.get(`[data-testid="replica-gpu-vram-replica-1-${GPU_UUID_A}"]`)
    expect(vram.find('[data-testid="replica-gpu-vram-not-measured"]').exists()).toBe(true)
    expect(vram.get('[data-testid="tooltip-content"]').text()).toBe('Not measured yet')
    expect(spacedText(vram).replace(' Not measured yet', ''))
      .toBe('VRAM: ? used / 84 GiB allocated / 96 GiB total')
    expect(wrapper.text()).not.toContain('Memory use not measured')
    wrapper.unmount()
  })

  it('warns when a replica uses more than it allocated, as the control plane judged', () => {
    withReplica({
      desired_gpu_allocations: [{
        gpu_uuid: GPU_UUID_A,
        vram_allocated_bytes: 40 * 1024 ** 3,
        vram_engine_limit_bytes: 40 * 1024 ** 3,
        vram_used_bytes: 61 * 1024 ** 3,
        vram_used_above_allocated: true,
      }],
    })
    const wrapper = mountList()
    const warning = wrapper.get(`[data-testid="replica-gpu-vram-warning-${GPU_UUID_A}"]`)
    expect(warning.attributes('aria-label')).toBe('Uses more than it allocated')
    wrapper.unmount()
  })

  it('says a booking its engine does not enforce is not enforced', () => {
    withReplica({
      desired_gpu_allocations: [{
        gpu_uuid: GPU_UUID_A,
        vram_allocated_bytes: 40 * 1024 ** 3,
        vram_engine_limit_bytes: null,
        vram_used_bytes: 12 * 1024 ** 3,
        vram_used_above_allocated: false,
      }],
    })
    const wrapper = mountList()
    const warning = wrapper.get(`[data-testid="replica-gpu-vram-warning-${GPU_UUID_A}"]`)
    expect(warning.attributes('aria-label')).toBe('Allocation not enforced')
    wrapper.unmount()
  })

  it('treats blank progress as unknown, not as zero and not as a failure', () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING',
      progress_percent: null,
      status_message: 'Loading model weights (2 m 30 s)',
      status_summary: 'Loading the model',
    })
    const wrapper = mountList()
    expect(wrapper.find('[data-testid="replica-progress-replica-1"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('0%')
    expect(wrapper.get('[data-testid="replica-status-message-replica-1"]').text()).toBe('Loading the model')
    wrapper.unmount()
  })

  it('says which model name clients send to reach it, and copies it', async () => {
    const wrapper = mountList()
    expect(wrapper.text()).toContain('API routing id: apertus-8b-instruct')
    await wrapper.get('[data-testid="copy-button"][aria-label="Copy the API routing id"]').trigger('click')
    expect(copyToClipboard).toHaveBeenCalledWith('apertus-8b-instruct')
    wrapper.unmount()
  })

  it('says nothing about a model name when the service has none', async () => {
    withReplica({ routing_model_id: null })
    const wrapper = mountList()
    // No invented name: a service without one is addressed by its inference service id.
    expect(wrapper.text()).not.toContain('API routing id')
    wrapper.unmount()
  })

  it('keeps each container to one line and opens the rest from its info icon', async () => {
    const wrapper = mountList()
    const container = wrapper.get('[data-testid="replica-container-replica-1-vllm"]')
    expect(container.get('[data-testid="replica-container-status"]').text())
      .toMatch(/^vllm - running - healthy · up /)
    // The details are not on the card; they open from the icon.
    expect(container.text()).not.toContain('vllm/vllm-openai')
    expect(container.text()).not.toContain('127.0.0.1:38123')
    expect(wrapper.text()).not.toContain('Serving on')

    await container.get('[data-testid="replica-container-details"]').trigger('click')
    await settle()
    expect(document.body.querySelector('[data-testid="container-details-title"]')!.textContent)
      .toBe('Container: vllm')
    const dialog = document.body.querySelector<HTMLElement>('[data-testid="container-details"]')!
    // The node's own line says what "healthy" was judged on.
    expect(dialog.querySelector('[data-testid="container-details-status-message"]')!.textContent!.trim())
      .toBe('GET http://127.0.0.1:38123/health returned HTTP 200')
    expect(dialog.textContent).toContain('Health check')
    expect(dialog.querySelector('[data-testid="container-details-image"]')!.textContent!.trim())
      .toBe('vllm/vllm-openai:v0.11.0')
    const port = dialog.querySelector<HTMLElement>('[data-testid="published-port"]')!
    expect(spacedText({ element: port })).toContain('port 8000 → 127.0.0.1:38123 (API gateway traffic)')
    // Inside the dialog the explanation is text, not a second info icon.
    expect(port.querySelector('[data-testid="published-port-explanation"]')!.textContent)
      .toContain('Clients never use this address')
    expect(port.querySelector('[aria-label="About this address"]')).toBeNull()
    wrapper.unmount()
  })

  it('keeps a port no container publishes on the replica', () => {
    const enginePort = {
      container_port: 0,
      host_port: 52011,
      host_address: '127.0.0.1',
      protocol: 'TRANSPORT_PROTOCOL_TCP',
      exposure: 'INGRESS_EXPOSURE_GATEWAY',
      container_name: null,
    }
    withReplica({ containers: [], port_allocations: [enginePort], port_allocations_without_container: [enginePort] })
    const wrapper = mountList()
    const ports = wrapper.get('[data-testid="replica-ports-replica-1"]')
    expect(ports.text()).toContain('127.0.0.1:52011')
    // On the card the explanation stays behind the info icon.
    expect(ports.find('[aria-label="About this address"]').exists()).toBe(true)
    expect(ports.find('[data-testid="published-port-explanation"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows neither an uptime nor an image the node did not report', async () => {
    withReplica({
      containers: [{
        name: 'vllm',
        state: 'CONTAINER_STATE_EXITED',
        health: 'CONTAINER_HEALTH_UNSPECIFIED',
        exit_code: 1,
        restart_count: 0,
        started_at: '2026-09-06T09:04:00Z',
        status_message: 'Container exited with exit code 1',
        model_image_id: null,
        port_allocations: [],
        runtime_container_name: null,
        runtime_container_id: null,
        runtime_image_id: null,
        finished_at: null,
        oom_killed: false,
      }],
    })
    const wrapper = mountList()
    const container = wrapper.get('[data-testid="replica-container-replica-1-vllm"]')
    expect(container.get('[data-testid="replica-container-status"]').text())
      .toBe('vllm - exited (code 1) - no health check')
    expect(container.find('[data-testid="replica-container-uptime"]').exists()).toBe(false)

    await container.get('[data-testid="replica-container-details"]').trigger('click')
    await settle()
    const dialog = document.body.querySelector<HTMLElement>('[data-testid="container-details"]')!
    // A stopped container's line is why it stopped, not a health check.
    expect(dialog.querySelector('[data-testid="container-details-status-message"]')!.textContent!.trim())
      .toBe('Container exited with exit code 1')
    expect(dialog.textContent).not.toContain('Health check')
    expect(dialog.querySelector('[data-testid="container-details-image"]')).toBeNull()
    expect(dialog.querySelector('[data-testid="container-details-ports"]')).toBeNull()
    // What the runtime calls it is always drawn, N/A when the node sent none.
    expect(document.body.querySelector('[data-testid="container-details-runtime-name"]')!.textContent).toContain('N/A')
    expect(document.body.querySelector('[data-testid="container-details-runtime-id"]')!.textContent).toContain('N/A')
    wrapper.unmount()
  })

  it('names the container as the runtime on the node does, with its id, image id, command and networks', async () => {
    withReplica({
      containers: [{
        ...replicaViewFixture().containers[0],
        oom_killed: true,
        restart_count: 3,
        finished_at: '2026-09-28T07:00:00Z',
      }],
    })
    const wrapper = mountList()
    const container = wrapper.get('[data-testid="replica-container-replica-1-vllm"]')
    await container.get('[data-testid="replica-container-details"]').trigger('click')
    await settle()
    const text = (testId: string) =>
      document.body.querySelector(`[data-testid="${testId}"]`)!.textContent!.replace(/\s+/g, ' ').trim()
    expect(text('container-details-runtime-name')).toContain('onprem-ai-replica-replica-1-vllm')
    expect(text('container-details-runtime-id'))
      .toContain('4f3c2b1a0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a')
    expect(text('container-details-runtime-image')).toContain('sha256:abab')
    expect(text('container-details-oom')).toContain('running out of memory')
    expect(text('container-details-restarts')).toBe('3')
    expect(document.body.querySelector('[data-testid="container-details-finished"]')).not.toBeNull()

    // The container id copies whole.
    document.body.querySelector<HTMLElement>('[data-testid="container-details-runtime-id"] [data-testid="copy-button"]')!.click()
    expect(copyToClipboard).toHaveBeenCalledWith('4f3c2b1a0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a')
    wrapper.unmount()
  })

  it('reads the container from the inference node when its details open: volumes with free space', async () => {
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-container-replica-1-vllm"] [data-testid="replica-container-details"]')
      .trigger('click')
    await settle()

    expect(inspectContainer).toHaveBeenCalledTimes(1)
    expect(inspectContainer).toHaveBeenCalledWith({
      inference_node_id: 'node-1',
      inference_service_replica_id: 'replica-1',
      container_name: 'vllm',
    })
    const volumes = [...document.body.querySelectorAll<HTMLElement>('[data-testid="container-inspect-volume"]')]
      .map((element) => element.textContent!.replace(/\s+/g, ' ').trim())
    expect(volumes).toHaveLength(2)
    expect(volumes[0]).toContain('/srv/weights/apertus → /models (read-only)')
    expect(volumes[0]).toContain('1.5 TB free of 4.0 TB')
    // Not measured: the node's reason, never a zero.
    expect(volumes[1]).toContain('/var/lib/docker/volumes/cache/_data → /cache (read-write)')
    expect(volumes[1]).toContain('permission denied')
    expect(volumes[1]).not.toContain('free of')

    const processes = document.body.querySelector<HTMLElement>('[data-testid="container-inspect-processes"]')!
    expect(processes.textContent).toContain('PID')
    expect(processes.textContent).toContain('python3 -m vllm.entrypoints.openai.api_server')

    // Refresh reads again.
    document.body.querySelector<HTMLElement>('[data-testid="container-inspect-refresh"]')!.click()
    await settle()
    expect(inspectContainer).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('shows the Docker inspect pretty-printed, environment values redacted, and copies it', async () => {
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-container-replica-1-vllm"] [data-testid="replica-container-details"]')
      .trigger('click')
    await settle()

    // The highlighted view draws one element per line.
    const lines = [...document.body.querySelectorAll<HTMLElement>('[data-testid="container-inspect-json"] .cm-line')]
      .map((line) => line.textContent)
    expect(lines.some((line) => line?.trim().startsWith('"HF_TOKEN=<redacted>"'))).toBe(true)
    // Indented, the way `docker inspect` prints it.
    expect(lines).toContain('  "Id": "container-id-vllm",')
    document.body.querySelector<HTMLElement>('[data-testid="container-inspect-copy"]')!.click()
    expect(copyToClipboard).toHaveBeenCalledWith(lines.join('\n'))
    wrapper.unmount()
  })

  it('shows why the container could not be read, with its error report, and keeps every part drawn', async () => {
    const reason =
      'Inference node gpu-1 could not inspect container vllm (container-inspect-runtime-unreachable): '
      + 'The container runtime on this inference node did not answer: connection refused'
    vi.mocked(inspectContainer).mockReset().mockRejectedValue({
      response: { status: 502, data: { detail: reason, error_report_id: 'report-7' } },
    })
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-container-replica-1-vllm"] [data-testid="replica-container-details"]')
      .trigger('click')
    await settle()

    const error = document.body.querySelector<HTMLElement>('[data-testid="container-inspect-error"]')!
    expect(error.textContent).toContain(reason)
    expect(error.querySelector('a')!.getAttribute('href')).toContain('report-7')
    expect(document.body.querySelector('[data-testid="container-inspect-volumes"]')!.textContent).toContain('N/A')
    expect(document.body.querySelector('[data-testid="container-inspect-processes"]')!.textContent).toContain('N/A')
    expect(document.body.querySelector('[data-testid="container-inspect-json-absent"]')!.textContent).toContain('N/A')
    expect(document.body.querySelector<HTMLButtonElement>('[data-testid="container-inspect-copy"]')!.disabled).toBe(true)
    wrapper.unmount()
  })

  it('shows a failure in full behind the phase pill\'s alert icon and offers Retry only then', async () => {
    const message =
      'Container vllm exited with code 1: ValueError: The model\'s max seq len (131072) is '
      + 'larger than the maximum number of tokens that can be stored in the KV cache (65536)'
    expect(mountList().find('[data-testid="replica-retry-replica-1"]').exists()).toBe(false)
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: {
        code: 'inference-service-replica-container-exited',
        message,
        retryable: true,
        context: { exit_code: '1' },
      },
    })
    const wrapper = mountList()
    // The row carries the phase and the icon, never the paragraph.
    expect(wrapper.text()).not.toContain('KV cache')
    const dialog = await openHintDialog(wrapper, 'replica-error-open-replica-1')
    expect(dialog.querySelector('[data-testid="replica-error-replica-1"]')!.textContent).toBe(message)
    expect(wrapper.find('[data-testid="replica-retry-replica-1"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('says why a replica failed in a bold headline beside the pill, the code in the dialog', async () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: {
        code: 'inference-service-replica-gpu-out-of-memory',
        message: 'Container vllm exited with code 1 while the model was being deployed',
        retryable: true,
        context: { exit_code: '1' },
      },
      error_headline: 'Not enough VRAM',
    })
    const wrapper = mountList()
    const headline = wrapper.find('[data-testid="replica-error-headline-replica-1"]')
    expect(headline.text()).toBe('Not enough VRAM')
    expect(headline.classes()).toContain('font-semibold')
    expect(headline.classes()).toContain('text-destructive')
    expect(wrapper.text()).not.toContain('exited with code 1')
    const dialog = await openHintDialog(wrapper, 'replica-error-open-replica-1')
    expect(dialog.querySelector('[data-testid="replica-error-code-replica-1"]')!.textContent)
      .toContain('inference-service-replica-gpu-out-of-memory')
    // A failure about GPU memory takes the operator to what holds it.
    expect(dialog.querySelector('[data-testid="replica-view-gpu-processes"]')).not.toBeNull()
    wrapper.unmount()
  })

  it('shows a failure once, the sentence as text and the log output as its own block', async () => {
    const message =
      'Container "inference" exited with code 0 while the model was being deployed. '
      + 'Its last log output is shown with this failure.'
    const logOutput =
      'File "kv_cache_configurator.py", line 1853\n'
      + 'ValueError: Loaded weights leave no GPU memory for the KV cache under --mem-fraction-static=0.79.'
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      status_message: `Failed: ${message}`,
      error: {
        code: 'inference-service-replica-container-exited',
        message,
        retryable: true,
        context: { exit_code: '0', log_output: logOutput },
      },
    })
    const wrapper = mountList()
    expect(wrapper.find('[data-testid="replica-status-message-replica-1"]').exists()).toBe(false)
    const dialog = await openHintDialog(wrapper, 'replica-error-open-replica-1')
    expect(dialog.querySelector('[data-testid="replica-error-replica-1"]')!.textContent).toBe(message)
    const block = dialog.querySelector<HTMLElement>('[data-testid="replica-error-log-output-replica-1"]')!
    expect(block.tagName).toBe('PRE')
    expect(block.textContent).toBe(logOutput)
    expect((dialog.textContent ?? '').split('Loaded weights leave no GPU memory').length - 1).toBe(1)
    // The log names GPU memory, so the GPU process view is one click away.
    expect(dialog.querySelector('[data-testid="replica-view-gpu-processes"]')).not.toBeNull()
    wrapper.unmount()
  })

  it('draws no log block for a failure that carries no log output', async () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: {
        code: 'inference-service-replica-container-exited',
        message: 'Container "inference" exited with code 1; its log could not be read: HTTP 500',
        retryable: true,
        context: { exit_code: '1' },
      },
    })
    const wrapper = mountList()
    const dialog = await openHintDialog(wrapper, 'replica-error-open-replica-1')
    expect(dialog.querySelector('[data-testid="replica-error-log-output-replica-1"]')).toBeNull()
    wrapper.unmount()
  })

  it('names the error report the failure wrote, short, linking to the report, with the complete id copied', async () => {
    const errorReportId = '01a08b0e-b2c2-7414-a2c3-d9272e35c7b8'
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: {
        code: 'inference-service-replica-container-exited',
        message: 'Container vllm exited with code 1',
        retryable: true,
        context: { exit_code: '1', error_report_id: errorReportId },
      },
    })
    const wrapper = mountList()
    const dialog = await openHintDialog(wrapper, 'replica-error-open-replica-1')
    const line = dialog.querySelector<HTMLElement>('[data-testid="replica-error-report-replica-1"]')!
    expect(line.textContent).toContain('Error report ID:')
    // A version 7 id: its tail tells it apart, the complete id is one hover away.
    const link = line.querySelector<HTMLElement>('[data-testid="short-uuid-link"]')!
    expect(link.textContent?.trim()).toBe('2e35c7b8')
    expect(line.textContent).not.toContain(errorReportId)
    expect(link.getAttribute('href')).toBe(`/error-reports/${errorReportId}`)
    expect(link.getAttribute('title')).toContain(errorReportId)
    expect(link.getAttribute('title')).toContain('send it to support')
    // The copy button copies the complete id, the one support needs.
    expect(line.querySelector('[data-testid="short-uuid-copy"]')!.getAttribute('aria-label')).toBe(`Copy ${errorReportId}`)
    wrapper.unmount()
  })

  it('always draws the error report line, N/A when the failure carries no id', async () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: {
        code: 'inference-service-replica-container-exited',
        message: 'Container vllm exited with code 1',
        retryable: true,
        context: { exit_code: '1' },
      },
    })
    const wrapper = mountList()
    const dialog = await openHintDialog(wrapper, 'replica-error-open-replica-1')
    const line = dialog.querySelector<HTMLElement>('[data-testid="replica-error-report-replica-1"]')!
    // The element is always drawn: the label with N/A, and no link, because the
    // payload carries no id at all -- never a stand-in an operator could
    // mistake for a real error report id.
    expect(line.textContent).toContain('Error report ID:')
    expect(line.textContent).toContain('N/A')
    expect(line.querySelector('a')).toBeNull()
    wrapper.unmount()
  })

  it('says it is retrying until the inference node reports again', async () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: { code: 'c', message: 'the previous reason', retryable: true, context: {} },
    })
    vi.mocked(retryInferenceServiceReplicas).mockResolvedValue(undefined)
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-retry-replica-1"]').trigger('click')
    await settle()
    expect(retryInferenceServiceReplicas).toHaveBeenCalledWith(['replica-1'])
    // The phase and the reason are still the old ones; the affordance is keyed on the
    // request, not on a phase change.
    expect(wrapper.text()).toContain('Retrying...')
    expect(wrapper.get('[data-testid="replica-error-open-replica-1"]').attributes('aria-label')).toBe('the previous reason')
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: { code: 'c', message: 'the previous reason', retryable: true, context: {} },
      observed_at: '2026-09-06T09:09:00Z',
    })
    await settle()
    expect(wrapper.text()).not.toContain('Retrying...')
    wrapper.unmount()
  })

  it('confirms before undeploying, then removes that replica and keeps the weights', async () => {
    const wrapper = mountList()
    await chooseReplicaAction(wrapper, 'replica-1', 'undeploy')
    await settle()
    expect(document.body.textContent).toContain('Downloaded model weights are kept')
    document.body.querySelector<HTMLElement>('[data-testid="replica-action-confirm"]')!.click()
    await settle()
    expect(undeployInferenceServiceReplicas).toHaveBeenCalledWith(['replica-1'])
    wrapper.unmount()
  })

  it('undeploys only the clicked replica of a service with several, and says what stays', async () => {
    liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: Object.fromEntries(
          ['replica-1', 'replica-2', 'replica-3', 'replica-4'].map((id) => [
            id, replicaViewFixture({ inference_service_replica_id: id }),
          ]),
        ),
      }),
    ])
    const wrapper = mountList()
    await chooseReplicaAction(wrapper, 'replica-2', 'undeploy')
    await settle()
    expect(document.body.querySelector('[data-testid="replica-action-scope"]')!.textContent)
      .toContain('The deployment keeps 3 replicas')
    document.body.querySelector<HTMLElement>('[data-testid="replica-action-confirm"]')!.click()
    await settle()
    expect(undeployInferenceServiceReplicas).toHaveBeenCalledExactlyOnceWith(['replica-2'])
  })

  it('shows a running model with its pill alone: no repeated status line, no progress bar', async () => {
    const wrapper = mountList()
    const card = wrapper.get('[data-testid="replica-ids-replica-1"]').element.parentElement!
    // "Running" once, in the pill; the node sends no line that only repeats it.
    expect(card.textContent!.match(/Running/g)).toHaveLength(1)
    expect(wrapper.find('[data-testid="replica-progress-replica-1"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('always shows the replica id and the service id, short, with the complete id copied', async () => {
    const wrapper = mountList()
    // Drawn with a single service too: the ids are never conditional.
    const replicaId = wrapper.get('[data-testid="replica-replica-id-replica-1"]')
    const serviceId = wrapper.get('[data-testid="replica-service-id-replica-1"]')
    // The service first, then its replica.
    expect(wrapper.get('[data-testid="replica-ids-replica-1"]').text()).toMatch(/^Service ID:.*Replica ID:/)
    expect(replicaId.text()).toContain('Replica ID:')
    expect(serviceId.text()).toContain('Service ID:')
    expect(replicaId.get('[data-testid="short-uuid-copy"]').attributes('aria-label')).toBe('Copy replica-1')
    expect(serviceId.get('[data-testid="short-uuid-copy"]').attributes('aria-label')).toBe('Copy service-1')
    wrapper.unmount()
  })

  it('names the service in the confirmation even when it is the only one of its profile', async () => {
    const wrapper = mountList()
    await chooseReplicaAction(wrapper, 'replica-1', 'undeploy')
    await settle()
    expect(document.body.querySelector('[data-testid="replica-action-service-id"]')!.textContent)
      .toContain('service-1')
    wrapper.unmount()
  })

  it('names the inference service when one deploy profile runs as several services', async () => {
    const firstServiceId = 'aaaaaaaa-1111-4000-8000-000000000000'
    const secondServiceId = 'bbbbbbbb-2222-4000-8000-000000000000'
    liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-1': replicaViewFixture({
            inference_service_replica_id: 'replica-1',
            inference_service_id: firstServiceId,
          }),
          'replica-2': replicaViewFixture({
            inference_service_replica_id: 'replica-2',
            inference_service_id: secondServiceId,
          }),
        },
      }),
    ])
    const wrapper = mountList()
    await settle()
    // The profile name is the same on both rows; the service id says which is which,
    // in the short form of a v4 id (its head).
    expect(wrapper.get('[data-testid="replica-service-id-replica-1"]').text()).toContain('aaaaaaaa')
    expect(wrapper.get('[data-testid="replica-service-id-replica-2"]').text()).toContain('bbbbbbbb')

    await chooseReplicaAction(wrapper, 'replica-2', 'undeploy')
    await settle()
    expect(document.body.querySelector('[data-testid="replica-action-service-id"]')!.textContent)
      .toContain(secondServiceId)
    document.body.querySelector<HTMLElement>('[data-testid="replica-action-confirm"]')!.click()
    await settle()
    expect(undeployInferenceServiceReplicas).toHaveBeenCalledWith(['replica-2'])
    wrapper.unmount()
  })

  it('confirms before restarting, and says nothing runs when the node has no replicas', async () => {
    vi.mocked(restartInferenceServiceReplicas).mockResolvedValue(undefined)
    const wrapper = mountList()
    await chooseReplicaAction(wrapper, 'replica-1', 'restart')
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="replica-action-confirm"]')!.click()
    await settle()
    expect(restartInferenceServiceReplicas).toHaveBeenCalledWith(['replica-1'])
    wrapper.unmount()

    liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({ inference_service_replicas_by_id: {} }),
    ])
    const empty = mountList()
    expect(empty.get('[data-testid="deployed-models-none"]').text()).toContain('None.')
    expect(empty.get('[data-testid="deployed-models-none"] a').text()).toBe('Deploy a model')
    empty.unmount()
  })

  it('keeps the undeploy dialog open with the control plane\'s reason inside it', async () => {
    const detail =
      'gpu-host-01 is disconnected; undeploy needs the inference node to acknowledge the '
      + 'request before the control plane can remove the service.'
    vi.mocked(undeployInferenceServiceReplicas).mockRejectedValue({
      response: { status: 409, data: { detail } },
    })
    const wrapper = mountList()
    await chooseReplicaAction(wrapper, 'replica-1', 'undeploy')
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="replica-action-confirm"]')!.click()
    await settle()
    expect(document.body.querySelector('[data-testid="replica-action-error"]')!.textContent)
      .toBe(detail)
    // The dialog is still open: Cancel is still there and clicking it clears the block.
    expect(document.body.querySelector('[data-testid="replica-action-confirm"]')).not.toBeNull()
    wrapper.unmount()
  })

  it('keeps the restart dialog open with the control plane\'s reason inside it, and clears it on Cancel', async () => {
    const detail =
      'The container runtime rejected the restart: image vllm/vllm-openai:v0.19.1-cu130 is '
      + 'missing on gpu-host-01; download it again before restarting.'
    vi.mocked(restartInferenceServiceReplicas).mockRejectedValue({
      response: { status: 422, data: { detail } },
    })
    const wrapper = mountList()
    await chooseReplicaAction(wrapper, 'replica-1', 'restart')
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="replica-action-confirm"]')!.click()
    await settle()
    expect(document.body.querySelector('[data-testid="replica-action-error"]')!.textContent)
      .toBe(detail)
    const cancelButton = Array.from(document.body.querySelectorAll('button'))
      .find((button) => button.textContent?.trim() === 'Cancel')!
    cancelButton.click()
    await settle()
    expect(document.body.querySelector('[data-testid="replica-action-error"]')).toBeNull()
    wrapper.unmount()
  })

  it('marks a refused retry on the row, with its complete reason behind the alert icon', async () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: { code: 'c', message: 'the previous reason', retryable: true, context: {} },
    })
    const detail =
      'The inference node has not finished stopping the previous container; retry once its '
      + 'server card no longer shows Stopping.'
    vi.mocked(retryInferenceServiceReplicas).mockRejectedValue({
      response: { status: 409, data: { detail } },
    })
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-retry-replica-1"]').trigger('click')
    await settle()
    expect(wrapper.get('[data-testid="replica-retry-error-replica-1"]').text()).toBe('Retry refused')
    const dialog = await openHintDialog(wrapper, 'replica-retry-error-open-replica-1')
    expect(dialog.textContent).toContain(detail)
    wrapper.unmount()
  })

  it('does not toast a retry failure a second time when the error report interceptor already did', async () => {
    withReplica({
      phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
      error: { code: 'c', message: 'the previous reason', retryable: true, context: {} },
    })
    const detail = 'unexpected-exception: the retry crashed on the control plane'
    const error = { response: { status: 500, data: { detail } } }
    markErrorReportToastShown(error)
    vi.mocked(retryInferenceServiceReplicas).mockRejectedValue(error)
    vi.mocked(toast.error).mockClear()
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-retry-replica-1"]').trigger('click')
    await settle()
    // The row still carries the complete reason, one click away...
    expect(wrapper.get('[data-testid="replica-retry-error-open-replica-1"]').attributes('aria-label')).toBe(detail)
    // ...but the toast the interceptor already showed does not get a sibling.
    expect(toast.error).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('says it is loading before the first snapshot, not that nothing is deployed', () => {
    liveStats.inferenceServiceInventory = null
    const wrapper = mountList()
    expect(wrapper.text()).toContain('Loading deployed models...')
    expect(wrapper.find('[data-testid="deployed-models-none"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows each container\'s CPU and memory from the usage feed, N/A before it arrives', async () => {
    const before = mountList()
    const usage = before.get('[data-testid="replica-container-usage-replica-1-vllm"]')
    expect(usage.text()).toContain('CPU N/A')
    expect(usage.text()).toContain('RAM N/A')
    before.unmount()

    liveStats.inferenceNodeUsageHistory = {
      generated_at: '2026-09-07T09:00:00Z',
      window_minutes: 15,
      window_start_timestamp: 1000,
      window_end_timestamp: 1900,
      step_seconds: 5,
      error: null,
      inference_nodes_by_id: {
        'node-1': {
          inference_node_id: 'node-1',
          cpu_utilization_percent: [],
          memory_utilization_percent: [],
          gpu_power_usage_watts: [],
          gpu_power_axis_maximum_watts: 100,
          gpus: [],
          replica_gpus: [],
          containers: [{
            inference_service_replica_id: 'replica-1',
            container_name: 'vllm',
            cpu_utilization_percent: [{ timestamp: 1890, value: 4 }, { timestamp: 1895, value: 6.4 }],
            memory_used_bytes: [{ timestamp: 1895, value: 8 * 1024 ** 3 }],
            memory_limit_bytes: null,
          }],
        },
      },
    }
    const wrapper = mountList()
    const line = wrapper.get('[data-testid="replica-container-usage-replica-1-vllm"]')
    expect(line.text()).toContain('CPU 6%')
    expect(line.text()).toContain('RAM 8.0 GiB')
    expect(line.text()).toContain('used')
    expect(line.attributes('title')).toContain('No memory limit is set.')
    // CPU and RAM sit on the status line, before the info icon at its end.
    const statusLine = wrapper.get('[data-testid="replica-container-replica-1-vllm"]')
    const children = [...statusLine.element.children]
    expect(children.indexOf(line.element)).toBeLessThan(
      children.indexOf(statusLine.get('[data-testid="replica-container-details"]').element),
    )
    wrapper.unmount()
  })


  it('closes the container details from the X in its corner', async () => {
    const wrapper = mountList()
    await wrapper.get('[data-testid="replica-container-replica-1-vllm"] [data-testid="replica-container-details"]')
      .trigger('click')
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="container-details-close"]')!.click()
    await settle()
    expect(document.body.querySelector('[data-testid="container-details-title"]')).toBeNull()
    wrapper.unmount()
  })

})
