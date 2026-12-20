import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { reactive } from 'vue'
import { toast } from 'vue-sonner'
import DeployPage from '@/pages/DeployPage.vue'
import { RouteNames } from '@/router/route-names'
import {
  beginDeploy,
  deployInferenceService,
  proposeGpuMemoryEdit,
  proposeReplicaPlacement,
  setInferenceServiceReplicas,
  type PlacementGpuView,
  type PlacementInferenceNodeView,
  type ProposeReplicaPlacementCommand,
  type ProposeReplicaPlacementResult,
  type ReplicaWarning,
} from '@/utils/inferenceServiceCommands'
import { replicaViewFixture } from '@/testing/inferenceServiceInventoryFixture'
import { listEnvFiles, type EnvFileUsage, type EnvFileView } from '@/utils/envFileCommands'

const liveStats = reactive({
  inferenceServiceInventory: null as unknown,
  inferenceNodeInventory: null as unknown,
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
vi.mock('vue-sonner', () => ({
  toast: {
    loading: vi.fn(() => 'toast-1'),
    success: vi.fn(),
    warning: vi.fn(),
    error: vi.fn(),
    dismiss: vi.fn(),
  },
}))
vi.mock('@/utils/envFileCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/envFileCommands')>()),
  listEnvFiles: vi.fn(),
}))
vi.mock('@/utils/inferenceServiceCommands', () => ({
  INFERENCE_SERVICES_COMMAND_PATH: '/api/v1/inference-services',
  beginDeploy: vi.fn(),
  setInferenceServiceReplicas: vi.fn(),
  deployInferenceService: vi.fn(),
  proposeReplicaPlacement: vi.fn(),
  proposeGpuMemoryEdit: vi.fn(),
}))
vi.mock('@/utils/deployProfileFileCommands', () => ({
  listDeployProfileFiles: vi.fn(async () => ({
    files: [{ name: 'ai-deploy.yaml', path: 'ai-deploy.yaml', kind: 'file', size_bytes: 10, language: 'yaml', viewable: true, children: [] }],
    default_open_path: 'ai-deploy.yaml',
  })),
  readDeployProfileFile: vi.fn(async () => ({ path: 'ai-deploy.yaml', language: 'yaml', content: '___probe___: catalog\n' })),
}))
const auth = { can: (_permission: string) => false }
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

const GIB = 1024 ** 3
/** The id the stand-in control plane mints for each open, in order. */
const MINTED_IDS = ['7f7c2b1e-1f4b-4a55-9c55-000000000001', '7f7c2b1e-1f4b-4a55-9c55-000000000002']
const config = { id: 'qwen3-32b', model_catalog_id: 'onprem-ai' }

function gpu(gpuUuid: string, overrides: Partial<PlacementGpuView> = {}): PlacementGpuView {
  return {
    gpu_uuid: gpuUuid,
    display_name: 'RTX PRO 6000',
    vram: {
      gpu_uuid: gpuUuid,
      total_vram_bytes: 96 * GIB,
      vram_allocated_bytes: 0,
      vram_used_by_replicas_bytes: null,
      vram_used_by_other_programs_bytes: null,
      free_vram_bytes: 96 * GIB,
      replica_bookings: [],
      hardware_product_id: 'nvidia-rtx-pro-6000-blackwell',
      hardware_product_memory_mismatch: null,
      hardware_product_nvidia_cuda_compute_capability_mismatch: null,
    },
    free_vram_after_draft_bytes: 96 * GIB,
    ineligibility_reasons: [],
    drafted_replica_number: null,
    suitable: true,
    ...overrides,
  }
}

function node(
  inferenceNodeId: string,
  displayName: string,
  overrides: Partial<PlacementInferenceNodeView> = {},
): PlacementInferenceNodeView {
  return {
    inference_node_id: inferenceNodeId,
    display_name: displayName,
    connection_status: 'connected',
    connected: true,
    unusable_reasons: [],
    gpus: ['GPU-0', 'GPU-1', 'GPU-2', 'GPU-3'].map((gpuUuid) => gpu(gpuUuid)),
    host_ram: {
      memory_total_bytes: 256 * GIB,
      host_ram_allocated_bytes: 0,
      container_memory_used_by_replicas_bytes: null,
      free_host_ram_bytes: 256 * GIB,
      largest_container_memory_limit_bytes: null,
      container_memory_limit_above_total_host_ram: false,
      replica_bookings: [],
    },
    free_host_ram_after_draft_bytes: 256 * GIB,
    profile_container_memory_limit_above_total_host_ram: false,
    replicas_that_fit: 2, maintenance_note: null,
    ...overrides,
  }
}

/** A stand-in control plane: it marks every drafted GPU with its entry number, and for
 * an automatic request places replicas on the first free pairs, node by node. The
 * page renders what this answers and computes none of it. */
function placementAnswer(command: ProposeReplicaPlacementCommand): ProposeReplicaPlacementResult {
  // gpu-host-02 has 31 GiB of RAM, and its replicas booked 48 GiB of it.
  const nodes = [
    node('node-1', 'gpu-host-01'),
    node('node-2', 'gpu-host-02', {
      host_ram: {
        memory_total_bytes: 31 * GIB,
        host_ram_allocated_bytes: 48 * GIB,
        container_memory_used_by_replicas_bytes: 12 * GIB,
        free_host_ram_bytes: -17 * GIB,
        largest_container_memory_limit_bytes: 48 * GIB,
        container_memory_limit_above_total_host_ram: true,
        replica_bookings: [],
      },
      free_host_ram_after_draft_bytes: -17 * GIB,
      profile_container_memory_limit_above_total_host_ram: true,
    }),
  ]
  const taken = new Map<string, number>()
  command.draft_replicas.forEach((replica, index) => {
    for (const gpuUuid of replica.gpu_uuids) taken.set(`${replica.inference_node_id}/${gpuUuid}`, index + 1)
  })
  const proposed: ProposeReplicaPlacementResult['proposed_replicas'] = []
  for (const candidate of nodes) {
    for (let start = 0; start + 1 < candidate.gpus.length; start += 2) {
      if (proposed.length >= command.replica_count_to_add) break
      const pair = candidate.gpus.slice(start, start + 2).map((entry) => entry.gpu_uuid)
      if (pair.some((gpuUuid) => taken.has(`${candidate.inference_node_id}/${gpuUuid}`))) continue
      pair.forEach((gpuUuid) => taken.set(`${candidate.inference_node_id}/${gpuUuid}`, -1))
      proposed.push({ inference_node_id: candidate.inference_node_id, gpu_uuids: pair, warnings: [] })
    }
  }
  for (const candidate of nodes) {
    candidate.gpus = candidate.gpus.map((entry) => {
      const number = taken.get(`${candidate.inference_node_id}/${entry.gpu_uuid}`)
      return number === undefined || number < 0 ? entry : { ...entry, drafted_replica_number: number }
    })
  }
  // Ticked GPUs: pairs per node, in the node's order, or the reason they are not.
  const selected: ProposeReplicaPlacementResult['selected_replicas'] = []
  let selectionReason: string | null = null
  const groups = (command.selected_gpus ?? []).filter((group) => group.gpu_uuids.length > 0)
  if (groups.length === 0) selectionReason = 'Tick GPUs in the list of inference nodes, 2 per replica'
  for (const group of groups) {
    const ordered = nodes
      .find((candidate) => candidate.inference_node_id === group.inference_node_id)!
      .gpus.map((entry) => entry.gpu_uuid)
      .filter((gpuUuid) => group.gpu_uuids.includes(gpuUuid))
    if (ordered.length % 2 !== 0) {
      selectionReason = `${ordered.length} GPUs ticked on ${group.inference_node_id}; tick a multiple of 2`
      selected.length = 0
      break
    }
    for (let start = 0; start < ordered.length; start += 2) {
      selected.push({ inference_node_id: group.inference_node_id, gpu_uuids: ordered.slice(start, start + 2), warnings: [] })
    }
  }
  const freeGpus = nodes.flatMap((candidate) =>
    candidate.gpus.filter((entry) => !taken.has(`${candidate.inference_node_id}/${entry.gpu_uuid}`)))
  return {
    deploy_profile_path: config.id,
    deploy_profile_display_name: 'Qwen3 32B',
    deploy_profile_display_subtitle: 'FP8 · MTP',
    deploy_profile_display_logo_url: '/api/v1/model-catalog/deploy-profiles/read-logo?model_catalog_id=onprem-ai&deploy_profile_path=___probe___&model_catalog_revision_id=___probe___',
    gpu_count_per_replica: 2,
    vram_allocated_bytes_per_gpu: 40 * GIB,
    host_ram_allocated_bytes_per_replica: 24 * GIB,
    profile_largest_container_memory_limit_bytes: 48 * GIB,
    profile_warnings: [],
    inference_nodes: nodes,
    draft_replicas: command.draft_replicas.map((replica) => ({
      ...replica,
      warnings: replica.gpu_uuids.length === 2 ? [] : [GPU_COUNT_WARNING],
    })),
    proposed_replicas: proposed,
    replicas_that_still_fit: Math.floor(freeGpus.length / 2),
    existing_inference_services: existingServices,
    selected_replicas: selected,
    selection_unusable_reason: selectionReason,
  }
}

function runningReplica(
  inferenceServiceReplicaId: string,
  inferenceNodeId: string,
  displayName: string,
  gpuUuids: string[],
): ProposeReplicaPlacementResult['existing_inference_services'][number]['replicas'][number] {
  return {
    inference_service_replica_id: inferenceServiceReplicaId,
    inference_node_id: inferenceNodeId,
    inference_node_display_name: displayName,
    gpu_uuids: gpuUuids,
    requested_at: '2026-09-01T09:00:00Z',
    inference_service_replica_env_file_ids: [],
    inference_service_replica_env_file_mounts: [],
  }
}

/** The model's running services the stand-in control plane lists; a test sets them. */
let existingServices: ProposeReplicaPlacementResult['existing_inference_services'] = []

const settle = async () => {
  for (let round = 0; round < 5; round += 1) await new Promise((resolve) => setTimeout(resolve, 0))
}

let router: Router

/** The page as the Models page's Deploy opens it: `/deploy?catalog=...&profile=...`,
 * rendered through a RouterView so its route guard is the router's. */
const VRAM_WARNING: ReplicaWarning = {
  code: 'gpu-vram-insufficient',
  headline: 'Not enough VRAM',
  message: 'GPU GPU-0 on gpu-host-01: not enough VRAM for replica 1 on gpu-host-01.\nCause: 1 GiB free of 96 GiB, needs 40 GiB\nFix:   1. Select another GPU for this replica.',
}

const GPU_COUNT_WARNING: ReplicaWarning = {
  code: 'replica.gpu-count',
  headline: 'Wrong GPU count',
  message: 'The model is qualified on 2 GPU(s), but 1 were selected.',
}

// The revision notice has its own tests; the page's contract with it is the profile
// and the revision the link names.
const DeployRevisionNoticeStub = {
  props: ['modelCatalogId', 'deployProfilePath', 'modelCatalogRevisionId'],
  template: '<div data-testid="deploy-revision-stub" :data-revision="modelCatalogRevisionId" />',
}

async function mountPage(
  query: Record<string, string> = { catalog: config.model_catalog_id, profile: config.id },
) {
  router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/models', name: RouteNames.Models, component: { template: '<div />' } },
      { path: '/servers/:tab?', name: RouteNames.Servers, component: { template: '<div />' } },
      { path: '/config/:tab?', name: RouteNames.Config, component: { template: '<div />' } },
      {
        path: '/deploy',
        name: RouteNames.Deploy,
        component: DeployPage,
        props: (route) => ({
          modelCatalogId: typeof route.query.catalog === 'string' ? route.query.catalog : null,
          deployProfilePath: typeof route.query.profile === 'string' ? route.query.profile : null,
          inferenceServiceId: typeof route.query.service === 'string' ? route.query.service : null,
          modelCatalogRevisionId: typeof route.query.revision === 'string' ? route.query.revision : null,
        }),
      },
    ],
  })
  await router.push({ name: RouteNames.Deploy, query })
  return mount({ template: '<RouterView />' }, {
    attachTo: document.body,
    global: { plugins: [router], stubs: { DeployRevisionNotice: DeployRevisionNoticeStub } },
  })
}

const byTestId = <T extends HTMLElement = HTMLElement>(testId: string): T | null =>
  document.body.querySelector<T>(`[data-testid="${testId}"]`)

async function choose(testId: string, value: string): Promise<void> {
  const select = byTestId<HTMLSelectElement>(testId)!
  select.value = value
  select.dispatchEvent(new Event('change'))
  await settle()
}

/** A placement answer where more replicas fit than + adds one at a time: + asks how
 * many in a dialog. The proposals stay those of the stand-in nodes. */
function manyFitAnswer(command: ProposeReplicaPlacementCommand): ProposeReplicaPlacementResult {
  const answer = placementAnswer(command)
  return { ...answer, replicas_that_still_fit: answer.replicas_that_still_fit + 10 }
}

async function openAddReplica(): Promise<void> {
  const button = byTestId<HTMLButtonElement>('move-to-deploy-submit')!
  // With no GPU ticked and more than 8 replicas fitting, + asks how many.
  expect(button.getAttribute('aria-label')).toBe('Add replicas')
  button.click()
  await settle()
  expect(byTestId('add-replica-dialog')).not.toBeNull()
}

/** + with no GPU ticked and few replicas fitting: each click adds one replica the
 * control plane places. */
async function addByCount(count = 1): Promise<void> {
  for (let click = 0; click < count; click += 1) {
    const button = byTestId<HTMLButtonElement>('move-to-deploy-submit')!
    expect(button.getAttribute('aria-label')).toBe('Add replica')
    button.click()
    await settle()
  }
}

async function tick(testIdPrefix: string, gpuUuid: string): Promise<void> {
  document.body
    .querySelector<HTMLInputElement>(`[data-testid="${testIdPrefix}-${gpuUuid}"] input[type="checkbox"]`)!
    .click()
  await settle()
}

// Operators reach the control plane by a LAN address over plain http, where the
// browser has no crypto.randomUUID (it exists only in a secure context). The test
// environment always has it, which once hid a deploy that could not open there;
// every test here runs without it.
const secureContextRandomUUID = globalThis.crypto.randomUUID

function envFileFixture(envFileId: string, envFileName: string, envFileUsage: EnvFileUsage): EnvFileView {
  return {
    env_file_id: envFileId,
    env_file_name: envFileName,
    env_file_usage: envFileUsage,
    created_at: '2026-09-06T09:00:00Z',
    created_by_username: 'admin',
    env_file_versions: [{
      env_file_version_id: `${envFileId}-v1`,
      env_file_version_number: 1,
      env_file_sha256: 'e'.repeat(64),
      env_file_size_bytes: 10,
      env_file_variable_names: envFileUsage === 'variables' ? ['LOG_LEVEL'] : [],
      created_at: '2026-09-06T09:00:00Z',
      created_by_username: 'admin',
      deleted_at: null,
      deleted_by_username: null,
      pinned_by_inference_service_replica_ids: [],
    }],
  }
}

const ENV_FILES = [
  envFileFixture('env-file-engine', 'engine.conf', 'variables'),
  envFileFixture('env-file-token', 'hf-token.txt', 'mounted'),
]

/** The replica fields a deploy sends for an entry nobody gave env files. */
const NO_ENV_FILES = {
  inference_service_replica_env_file_ids: [],
  inference_service_replica_env_file_mounts: [],
}

beforeEach(() => {
  Object.defineProperty(globalThis.crypto, 'randomUUID', { value: undefined, configurable: true })
  vi.mocked(listEnvFiles).mockReset().mockResolvedValue(ENV_FILES)
  let minted = 0
  vi.mocked(beginDeploy).mockReset().mockImplementation(async () => ({
    deploy_request_id: MINTED_IDS[minted++ % MINTED_IDS.length],
  }))
  liveStats.inferenceServiceInventory = null
  existingServices = []
  vi.mocked(setInferenceServiceReplicas).mockReset()
  vi.mocked(proposeReplicaPlacement).mockReset().mockImplementation(async (command) => placementAnswer(command))
  vi.mocked(deployInferenceService).mockReset().mockResolvedValue({
    inference_service: {
      inference_service_id: 'service-1',
      model_catalog_id: 'onprem-ai',
      deploy_profile_path: config.id,
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-06T09:00:00Z',
      replicas: [replicaViewFixture()],
    },
    dry_run_result: null,
    warnings: [],
  })
  vi.mocked(toast.success).mockClear()
  vi.mocked(toast.warning).mockClear()
})

afterEach(() => {
  Object.defineProperty(globalThis.crypto, 'randomUUID', { value: secureContextRandomUUID, configurable: true })
  document.body.innerHTML = ''
})

describe('the deploy page', () => {
  it('sends the profile edit the dialog applied with the placement and the deploy', async () => {
    const edited = { relative_path: 'ai-deploy.yaml', content: '___probe___: edited\n' }
    vi.mocked(proposeGpuMemoryEdit).mockReset().mockResolvedValue({
      deploy_profile_file_replacements: [edited],
      memory_bytes_per_device: 40 * GIB,
      engine_memory_booking_bytes_per_device: null,
      deploy_profile_memory_bytes_per_device: 48 * GIB,
      gpu_product_memory_bytes: 96 * GIB,
      warnings: ['___probe___ less than the profile states'],
    })
    const wrapper = await mountPage()
    await settle()
    expect(byTestId('deploy-page-profile-edit-state')!.textContent).toContain('Profile as in the catalog')

    byTestId<HTMLButtonElement>('deploy-page-edit-profile')!.click()
    await settle()
    // The dialog's first answer, at the amount the page plans with, is the control plane's.
    expect(vi.mocked(proposeGpuMemoryEdit).mock.calls.at(-1)![0]).toMatchObject({
      model_catalog_id: 'onprem-ai',
      deploy_profile_path: 'qwen3-32b',
      deploy_profile_file_replacements: [],
    })
    expect(byTestId('deploy-profile-edit-warnings')!.textContent).toContain('___probe___ less than the profile states')
    byTestId<HTMLButtonElement>('deploy-profile-edit-apply')!.click()
    await settle()

    expect(byTestId('deploy-page-profile-edit-state')!.textContent).toContain('Profile edited for this deploy (1 file)')
    expect(vi.mocked(proposeReplicaPlacement).mock.calls.at(-1)![0].deploy_profile_file_replacements).toEqual([edited])
    await addByCount(1)
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()
    expect(vi.mocked(deployInferenceService).mock.calls.at(-1)![0].deploy_profile_file_replacements).toEqual([edited])
    wrapper.unmount()
  })

  it('shows what one replica needs and how many more fit, from the control plane', async () => {
    const wrapper = await mountPage()
    await settle()
    expect(byTestId('deploy-page-requirements')!.textContent).toContain('2 GPUs per replica')
    expect(byTestId('deploy-page-requirements')!.textContent).toContain('40 GiB allocated per GPU')
    // Two lists: every node's GPUs on the left, the Replicas list on the right.
    expect(byTestId('gpu-list-node-node-1')).not.toBeNull()
    expect(byTestId('gpu-list-node-node-2')).not.toBeNull()
    expect(byTestId('gpu-list')!.textContent).toContain('Available GPUs')
    expect(byTestId('replica-list')!.textContent).toContain('Replicas')
    expect(byTestId('deploy-submit')!.hasAttribute('disabled')).toBe(true)
    expect(byTestId('deploy-disabled-reason')!.textContent).toContain('Add at least one replica')
    wrapper.unmount()
  })

  it('shows each node\'s host RAM, overbooked as for GPU memory, and a container limit above its RAM', async () => {
    const wrapper = await mountPage()
    await settle()
    expect(byTestId('deploy-page-host-ram-requirement')!.textContent).toContain('24 GiB host RAM allocated per replica')
    expect(byTestId('gpu-list-node-1-host-ram')!.textContent)
      .toBe('Host RAM: 256 GiB free · 0 B allocated / 256 GiB total')
    expect(byTestId('gpu-list-node-1-container-memory-limit')!.textContent).toBe('Container memory limit: 48 GiB')
    // gpu-host-02 holds more bookings than RAM: said in words, not by colour alone.
    const overbooked = byTestId('gpu-list-node-2-host-ram')!
    expect(overbooked.textContent).toBe('Host RAM: overbooked by 17 GiB · 48 GiB allocated / 31 GiB total')
    expect(overbooked.querySelector('svg')).not.toBeNull()
    expect(byTestId('gpu-list-node-2-container-memory-limit')!.textContent)
      .toBe('Container memory limit: 48 GiB, above this node\'s 31 GiB of RAM')
    // Advice only: the GPUs of the overbooked node can still be ticked.
    const gpuBox = document.body.querySelector<HTMLInputElement>('[data-testid="gpu-list-node-2-GPU-0"] input')!
    expect(gpuBox.disabled).toBe(false)
    wrapper.unmount()
  })

  it('shows a spinner for the host RAM requirement until the control plane has answered', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(() => new Promise(() => {}))
    const wrapper = await mountPage()
    await settle()
    const requirement = byTestId('deploy-page-host-ram-requirement')!
    expect(requirement.querySelector('.animate-spin')).not.toBeNull()
    expect(requirement.textContent).not.toContain('No host RAM allocated')
    wrapper.unmount()
  })

  it('moves ticked GPUs across as replicas once they are a multiple of the profile\'s count', async () => {
    const wrapper = await mountPage()
    await settle()
    await tick('gpu-list-node-1', 'GPU-0')
    await tick('gpu-list-node-1', 'GPU-1')
    await tick('gpu-list-node-1', 'GPU-2')
    const add = byTestId<HTMLButtonElement>('move-to-deploy-submit')!
    // Three of a two-GPU profile: the control plane's reason, and nothing to add.
    expect(add.disabled).toBe(true)
    expect(byTestId('move-to-deploy-reason')!.textContent).toContain('tick a multiple of 2')
    await tick('gpu-list-node-1', 'GPU-3')
    expect(add.disabled).toBe(false)
    // With GPUs ticked, the same button is the arrow that moves them across.
    expect(add.getAttribute('aria-label')).toBe('Add 2 replicas')
    expect(vi.mocked(proposeReplicaPlacement).mock.calls.at(-1)![0].selected_gpus).toEqual([
      { inference_node_id: 'node-1', gpu_uuids: ['GPU-0', 'GPU-1', 'GPU-2', 'GPU-3'] },
    ])
    add.click()
    await settle()

    // Moved across: two entries, the ticks cleared, the drafted GPUs now taken.
    expect(byTestId('replica-entry-1-gpus')!.textContent).toContain('RTX PRO 6000')
    expect(byTestId('replica-entry-2')).not.toBeNull()
    expect(byTestId('replica-list-total')!.textContent).toMatch(/2 replicas\s*·\s*4 GPUs\s*·\s*1 inference node/)
    expect(vi.mocked(proposeReplicaPlacement).mock.calls.at(-1)![0].draft_replicas).toEqual([
      { inference_node_id: 'node-1', gpu_uuids: ['GPU-0', 'GPU-1'] },
      { inference_node_id: 'node-1', gpu_uuids: ['GPU-2', 'GPU-3'] },
    ])
    expect(vi.mocked(proposeReplicaPlacement).mock.calls.at(-1)![0].selected_gpus).toEqual([])
    // A drafted GPU stays shown, marked and not tickable.
    const takenGpu = document.body.querySelector<HTMLInputElement>(
      '[data-testid="gpu-list-node-1-GPU-0"] input',
    )!
    expect(takenGpu.disabled).toBe(true)
    expect(byTestId('gpu-list-node-1-GPU-0')!.textContent).toContain('Used by replica 1 of the Replicas list')
    wrapper.unmount()
  })

  async function toggleListMenuItem(testId: string): Promise<void> {
    byTestId('gpu-list-menu')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await settle()
    byTestId(testId)!.click()
    await settle()
  }

  it('shows every GPU by default, and only the compatible ones when the menu asks', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => {
      const answer = placementAnswer(command)
      answer.inference_nodes[0].gpus[1] = { ...answer.inference_nodes[0].gpus[1], suitable: false }
      return answer
    })
    const wrapper = await mountPage()
    await settle()
    // No checkbox on the page: the choice is in the list's menu, off by default.
    expect(byTestId('gpu-list-suitable-only')).toBeNull()
    expect(byTestId('gpu-list-node-1-GPU-0')).not.toBeNull()
    expect(byTestId('gpu-list-node-1-GPU-1')).not.toBeNull()

    await toggleListMenuItem('gpu-list-compatible-only')
    expect(byTestId('gpu-list-node-1-GPU-0')).not.toBeNull()
    expect(byTestId('gpu-list-node-1-GPU-1')).toBeNull()
    wrapper.unmount()
  })

  it('hides disconnected nodes by default, and lists them by name alone when asked', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => {
      const answer = placementAnswer(command)
      answer.inference_nodes[1] = {
        ...answer.inference_nodes[1],
        connection_status: 'disconnected',
        connected: false,
        unusable_reasons: ['gpu-host-02 is not connected to the control plane'],
      }
      return answer
    })
    const wrapper = await mountPage()
    await settle()
    expect(byTestId('gpu-list-node-node-1')).not.toBeNull()
    expect(byTestId('gpu-list-node-node-2')).toBeNull()

    await toggleListMenuItem('gpu-list-show-disconnected')
    const disconnected = byTestId('gpu-list-node-node-2')!
    expect(disconnected.textContent).toContain('gpu-host-02')
    expect(byTestId('gpu-list-node-disconnected-node-2')!.textContent).toBe('disconnected')
    // Nothing else: no GPUs, no reasons, no fit count.
    expect(disconnected.textContent).not.toContain('not connected to the control plane')
    expect(disconnected.textContent).not.toContain('fit')
    expect(byTestId('gpu-list-node-2-GPU-0')).toBeNull()
    wrapper.unmount()
  })

  it('adds one replica per click of + while 8 or fewer fit, without asking', async () => {
    const wrapper = await mountPage()
    await settle()
    await addByCount(2)
    expect(byTestId('add-replica-dialog')).toBeNull()
    expect(vi.mocked(proposeReplicaPlacement)).toHaveBeenCalledWith(
      expect.objectContaining({ replica_count_to_add: 1 }),
    )
    expect(byTestId('replica-entry-2')).not.toBeNull()
    expect(byTestId('replica-entry-3')).toBeNull()
    wrapper.unmount()
  })

  it('asks how many replicas to add when more than 8 fit', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => manyFitAnswer(command))
    const wrapper = await mountPage()
    await settle()
    await openAddReplica()
    expect(byTestId('add-replica-dialog')!.textContent).toContain('Auto-Allocate GPUs to Replicas')
    expect(byTestId('add-automatically-max')!.textContent).toContain('of at most 14 more')
    const count = byTestId<HTMLInputElement>('add-automatically-count')!
    count.value = '3'
    count.dispatchEvent(new Event('input'))
    byTestId<HTMLButtonElement>('add-automatically-submit')!.click()
    await settle()
    expect(byTestId('add-replica-dialog')).toBeNull()

    expect(vi.mocked(proposeReplicaPlacement)).toHaveBeenCalledWith(
      expect.objectContaining({ replica_count_to_add: 3 }),
    )
    for (const number of [1, 2, 3]) expect(byTestId(`replica-entry-${number}`)).not.toBeNull()
    expect(byTestId('replica-entry-4')).toBeNull()
    await openAddReplica()
    expect(byTestId('add-automatically-max')!.textContent).toContain('of at most 11 more')
    wrapper.unmount()
  })

  it('lets every entry go with its x', async () => {
    const wrapper = await mountPage()
    await settle()
    await addByCount()
    expect(byTestId('replica-entry-1')).not.toBeNull()
    expect(byTestId('replica-entry-1-env-files-summary')?.textContent?.trim()).toBe('none')
    byTestId<HTMLButtonElement>('replica-entry-1-remove')!.click()
    await settle()
    expect(byTestId('replica-entry-1')).toBeNull()
    wrapper.unmount()
  })

  it('deploys each entry with the env files chosen for it in its dialog', async () => {
    const wrapper = await mountPage()
    await settle()
    await addByCount(2)

    byTestId<HTMLButtonElement>('replica-entry-2-env-files-edit')!.click()
    await settle()
    expect(byTestId<HTMLAnchorElement>('replica-env-files-config-link')?.getAttribute('href')).toBe(
      '/config/env-files',
    )
    const variables = byTestId<HTMLSelectElement>('replica-env-files-variables-attach')!
    // Only the variables env file is offered as variables.
    expect([...variables.options].map((option) => option.textContent?.trim())).toContain('engine.conf')
    expect([...variables.options].map((option) => option.textContent?.trim())).not.toContain('hf-token.txt')
    variables.value = 'env-file-engine'
    variables.dispatchEvent(new Event('change'))
    await settle()
    const mountChoice = byTestId<HTMLSelectElement>('replica-env-files-mount-choice')!
    mountChoice.value = 'env-file-token'
    mountChoice.dispatchEvent(new Event('change'))
    const mountPath = byTestId<HTMLInputElement>('replica-env-files-mount-path')!
    mountPath.value = '/run/secrets/hf-token.txt'
    mountPath.dispatchEvent(new Event('input'))
    await settle()
    byTestId<HTMLButtonElement>('replica-env-files-mount-add')!.click()
    await settle()
    byTestId<HTMLButtonElement>('replica-env-files-apply')!.click()
    await settle()

    expect(byTestId('replica-entry-1-env-files-summary')?.textContent?.trim()).toBe('none')
    expect(byTestId('replica-entry-2-env-files-summary')?.textContent?.trim()).toBe(
      'engine.conf, hf-token.txt at /run/secrets/hf-token.txt',
    )
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()
    const sent = vi.mocked(deployInferenceService).mock.calls[0][0]
    expect(sent.replicas[0]).toMatchObject(NO_ENV_FILES)
    expect(sent.replicas[1]).toMatchObject({
      inference_service_replica_env_file_ids: ['env-file-engine'],
      inference_service_replica_env_file_mounts: [
        { env_file_id: 'env-file-token', container_path: '/run/secrets/hf-token.txt' },
      ],
    })
    wrapper.unmount()
  })

  it('shows a running entry\'s own env files and keeps them, with the reason they cannot change', async () => {
    const running = runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])
    running.inference_service_replica_env_file_mounts = [
      { env_file_id: 'env-file-token', container_path: '/run/token' },
    ]
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [running],
    }]
    const wrapper = await mountPage()
    await settle()
    const select = byTestId<HTMLSelectElement>('deploy-target-service')!
    select.value = 'aaaaaaaa-0000-4000-8000-000000000001'
    select.dispatchEvent(new Event('change'))
    await settle()

    expect(byTestId('replica-entry-1-env-files-summary')?.textContent?.trim()).toBe(
      'hf-token.txt at /run/token',
    )
    const edit = byTestId<HTMLButtonElement>('replica-entry-1-env-files-edit')!
    expect(edit.disabled).toBe(true)
    expect(edit.title).toContain('keeps the env files it runs with')
    wrapper.unmount()
  })

  it('deploys the whole list once, with its request id, and waits for the answer', async () => {
    let answer: (value: Awaited<ReturnType<typeof deployInferenceService>>) => void = () => {}
    vi.mocked(deployInferenceService).mockImplementation(
      () => new Promise((resolve) => { answer = resolve }),
    )
    const wrapper = await mountPage()
    await settle()
    await addByCount(2)

    const deploy = byTestId<HTMLButtonElement>('deploy-submit')!
    expect(deploy.textContent).toContain('Deploy 2 replicas')
    deploy.click()
    await settle()
    // Disabled from the first click until the answer arrives: a second click sends
    // nothing.
    expect(deploy.disabled).toBe(true)
    expect(deploy.textContent).toContain('Deploying...')
    deploy.click()
    await settle()
    expect(deployInferenceService).toHaveBeenCalledTimes(1)
    expect(deployInferenceService).toHaveBeenCalledWith({
      // The control plane's id, minted when the page opened.
      deploy_request_id: MINTED_IDS[0],
      model_catalog_id: 'onprem-ai',
      deploy_profile_path: 'qwen3-32b',
      replicas: [
        { inference_node_id: 'node-1', gpu_uuids: ['GPU-0', 'GPU-1'], ...NO_ENV_FILES },
        { inference_node_id: 'node-1', gpu_uuids: ['GPU-2', 'GPU-3'], ...NO_ENV_FILES },
      ],
      // No edit: the service runs the profile as the catalog holds it.
      deploy_profile_file_replacements: [],
    })

    answer({
      inference_service: {
        inference_service_id: 'service-1',
        model_catalog_id: 'onprem-ai',
        deploy_profile_path: config.id,
        routing_model_id: 'qwen3-32b',
        requested_at: '2026-09-06T09:00:00Z',
        replicas: [replicaViewFixture()],
      },
      dry_run_result: null,
      warnings: [],
    })
    await settle()
    // Accepted: back to the models, where the card shows the new inference service.
    expect(router.currentRoute.value.name).toBe(RouteNames.Models)
    expect(toast.success).toHaveBeenCalled()
    // The toast's link opens the Work tab of the Servers page, where the replicas show.
    const options = vi.mocked(toast.success).mock.calls[0][1] as
      { componentProps: { buttons: { label: string, onClick: () => void }[] } }
    const openServers = options.componentProps.buttons.find((button) => button.label === 'Open servers')!
    openServers.onClick()
    await settle()
    expect(router.currentRoute.value.fullPath).toBe('/servers/work')
    wrapper.unmount()
  })

  it('stays on the page with the control plane\'s refusal, and a retry sends the same id', async () => {
    vi.mocked(deployInferenceService).mockRejectedValueOnce({
      response: { status: 422, data: { detail: 'GPU GPU-1 of inference node gpu-host-01 is selected for replica 1 and for replica 2.' } },
    })
    const wrapper = await mountPage()
    await settle()
    await addByCount()
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()
    expect(byTestId('deploy-page-error')!.textContent).toContain('is selected for replica 1 and for replica 2')
    expect(router.currentRoute.value.name).toBe(RouteNames.Deploy)

    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()
    const [first, second] = vi.mocked(deployInferenceService).mock.calls
    expect(second[0].deploy_request_id).toBe(first[0].deploy_request_id)
    expect(beginDeploy).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('opens without the browser\'s secure-context crypto and deploys with the control plane\'s id', async () => {
    expect(globalThis.crypto.randomUUID).toBeUndefined()
    const wrapper = await mountPage()
    await settle()
    expect(byTestId('deploy-submit')).not.toBeNull()
    await addByCount()
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()
    expect(vi.mocked(deployInferenceService).mock.calls[0][0].deploy_request_id).toBe(MINTED_IDS[0])
    wrapper.unmount()
  })

  it('keeps Deploy disabled with the reason until the control plane minted the id', async () => {
    let mint: (value: { deploy_request_id: string }) => void = () => {}
    vi.mocked(beginDeploy).mockReset().mockImplementation(() => new Promise((resolve) => { mint = resolve }))
    const wrapper = await mountPage()
    await settle()
    await addByCount()
    expect(byTestId<HTMLButtonElement>('deploy-submit')!.disabled).toBe(true)
    expect(byTestId('deploy-disabled-reason')!.textContent).toContain('Preparing the deploy with the control plane')

    mint({ deploy_request_id: MINTED_IDS[1] })
    await settle()
    expect(byTestId<HTMLButtonElement>('deploy-submit')!.disabled).toBe(false)
    wrapper.unmount()
  })

  it('says why Deploy is disabled when the control plane cannot mint the id', async () => {
    vi.mocked(beginDeploy).mockReset().mockRejectedValue({
      response: { status: 503, data: { detail: 'The database is not reachable.' } },
    })
    const wrapper = await mountPage()
    await settle()
    await addByCount()
    expect(byTestId<HTMLButtonElement>('deploy-submit')!.disabled).toBe(true)
    expect(byTestId('deploy-disabled-reason')!.textContent).toContain('The database is not reachable.')
    wrapper.unmount()
  })

  it('keeps a node that cannot take replicas listed with every reason', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => {
      const answer = placementAnswer(command)
      answer.inference_nodes[1] = node('node-2', 'gpu-host-02', {
        unusable_reasons: ['gpu-host-02 is not connected to the control plane'],
        replicas_that_fit: 0, maintenance_note: null,
      })
      return answer
    })
    const wrapper = await mountPage()
    await settle()
    expect(byTestId('unusable-node-node-2')!.textContent).toContain('is not connected')
    // Its GPUs stay listed (the stand-in calls them suitable), and none can be ticked.
    const gpuBox = document.body.querySelector<HTMLInputElement>(
      '[data-testid="gpu-list-node-2-GPU-0"] input',
    )!
    expect(gpuBox.disabled).toBe(true)
    wrapper.unmount()
  })

  it('shows the profile\'s own warning once, above the list, as a bold headline', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => ({
      ...placementAnswer(command),
      profile_warnings: [{
        code: 'engine.gpu-memory-limit',
        headline: 'No VRAM limit',
        message: 'This model\'s engine sets no GPU memory limit of its own.\nFix:   Deploy it on GPUs nothing else runs on.',
      }],
    }))
    const wrapper = await mountPage()
    await settle()
    const banner = byTestId('deploy-page-profile-warnings')!
    // The headline is what an operator scans; the complete text is one click away.
    expect(banner.querySelector('[data-testid="reason-headline"]')!.textContent).toBe('No VRAM limit')
    expect(banner.querySelector('[data-testid="reason-headline"]')!.parentElement!.className).toContain('font-semibold')
    expect(banner.textContent).not.toContain('sets no GPU memory limit of its own')
    expect(banner.querySelector('[data-testid="reason-details-open"]')!.getAttribute('aria-label'))
      .toContain('sets no GPU memory limit of its own')
    wrapper.unmount()
  })

  it('shows each entry\'s warning as its headline, not as a paragraph', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => {
      const answer = placementAnswer(command)
      return {
        ...answer,
        draft_replicas: answer.draft_replicas.map((replica) => ({ ...replica, warnings: [VRAM_WARNING] })),
      }
    })
    const wrapper = await mountPage()
    await settle()
    await addByCount()
    const entry = byTestId('replica-entry-1-warnings')!
    expect(entry.querySelector('[data-testid="reason-headline"]')!.textContent).toBe('Not enough VRAM')
    expect(entry.querySelector('[data-code="gpu-vram-insufficient"]')).not.toBeNull()
    expect(entry.textContent).not.toContain('Cause:')
    wrapper.unmount()
  })

  it('lists the warnings\' headlines in the toast after the deploy, the details on Copy', async () => {
    vi.mocked(deployInferenceService).mockResolvedValue({
      inference_service: {
        inference_service_id: 'service-1',
        model_catalog_id: 'onprem-ai',
        deploy_profile_path: config.id,
        routing_model_id: 'qwen3-32b',
        requested_at: '2026-09-06T09:00:00Z',
        replicas: [replicaViewFixture()],
      },
      dry_run_result: null,
      warnings: [VRAM_WARNING, GPU_COUNT_WARNING],
    })
    const wrapper = await mountPage()
    await settle()
    await addByCount()
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()
    expect(toast.warning).toHaveBeenCalled()
    const options = vi.mocked(toast.warning).mock.calls[0][1] as
      { componentProps: { text: string, buttons: { label: string }[] } }
    expect(options.componentProps.text).toBe('• Not enough VRAM\n• Wrong GPU count')
    expect(options.componentProps.buttons.map((button) => button.label)).toEqual(['Copy details'])
    wrapper.unmount()
  })

  it('says when nothing more fits, and keeps the control drawn but disabled', async () => {
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => ({
      ...placementAnswer(command),
      replicas_that_still_fit: 0,
    }))
    const wrapper = await mountPage()
    await settle()
    // The round + stays drawn, disabled, with the reason under it.
    const button = byTestId<HTMLButtonElement>('move-to-deploy-submit')!
    expect(button.getAttribute('aria-label')).toBe('Add replica')
    expect(button.disabled).toBe(true)
    expect(byTestId('move-to-deploy-reason')!.textContent).toContain('No more replicas fit')
    wrapper.unmount()
  })

  it('titles itself like the model\'s card: logo, name and subtitle from the control plane', async () => {
    let answer: () => void = () => {}
    vi.mocked(proposeReplicaPlacement).mockImplementation((command) => new Promise((resolve) => {
      answer = () => resolve(placementAnswer(command))
    }))
    const wrapper = await mountPage()
    await settle()
    // Before the answer: the id the link names.
    expect(byTestId('deploy-page-title')!.textContent).toContain('qwen3-32b')
    answer()
    await settle()
    expect(byTestId('deploy-page-title')!.textContent).toBe('Qwen3 32B')
    expect(document.body.querySelector<HTMLImageElement>('[data-testid="deploy-page"] header img')!.getAttribute('src'))
      .toBe('/api/v1/model-catalog/deploy-profiles/read-logo?model_catalog_id=onprem-ai&deploy_profile_path=___probe___&model_catalog_revision_id=___probe___')
    expect(byTestId('deploy-page-subtitle')!.textContent).toContain('FP8 · MTP')
    expect(byTestId('deploy-page-profile')!.textContent).toContain('onprem-ai / qwen3-32b')
    expect(vi.mocked(proposeReplicaPlacement).mock.calls[0][0]).toMatchObject({
      model_catalog_id: 'onprem-ai',
      deploy_profile_path: 'qwen3-32b',
    })
    wrapper.unmount()
  })

  it('says why Deploy is disabled when the link names no profile, and asks nothing', async () => {
    const wrapper = await mountPage({})
    await settle()
    expect(byTestId<HTMLButtonElement>('deploy-submit')!.disabled).toBe(true)
    expect(byTestId('deploy-disabled-reason')!.textContent).toContain('No model is chosen')
    expect(proposeReplicaPlacement).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('cannot be left while a deploy is in flight', async () => {
    let answer: (value: Awaited<ReturnType<typeof deployInferenceService>>) => void = () => {}
    vi.mocked(deployInferenceService).mockImplementation(
      () => new Promise((resolve) => { answer = resolve }),
    )
    const wrapper = await mountPage()
    await settle()
    await addByCount()
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()
    await router.push({ name: RouteNames.Servers })
    expect(router.currentRoute.value.name).toBe(RouteNames.Deploy)

    answer({
      inference_service: {
        inference_service_id: 'service-1',
        model_catalog_id: 'onprem-ai',
        deploy_profile_path: config.id,
        routing_model_id: 'qwen3-32b',
        requested_at: '2026-09-06T09:00:00Z',
        replicas: [replicaViewFixture()],
      },
      dry_run_result: null,
      warnings: [],
    })
    await settle()
    expect(router.currentRoute.value.name).toBe(RouteNames.Models)
    wrapper.unmount()
  })

  it('offers a new service in one dropdown, and a disabled option when none runs', async () => {
    const wrapper = await mountPage()
    await settle()
    const select = byTestId<HTMLSelectElement>('deploy-target-service')!
    expect(select.disabled).toBe(false)
    expect(select.value).toBe('new')
    expect([...select.options].map((option) => [option.textContent, option.disabled])).toEqual([
      ['New service', false],
      ['No running service with this profile', true],
    ])
    expect(byTestId('deploy-target-existing')).toBeNull()
    wrapper.unmount()
  })

  it('starts a running service\'s list from its replicas, which behave like every other entry', async () => {
    existingServices = [
      {
        inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
        routing_model_id: 'qwen3-32b',
        requested_at: '2026-09-01T09:00:00Z',
        replica_count: 1,
        inference_node_display_names: ['gpu-host-01'],
        replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
      },
      {
        inference_service_id: 'bbbbbbbb-0000-4000-8000-000000000002',
        routing_model_id: 'qwen3-32b',
        requested_at: '2026-09-02T09:00:00Z',
        replica_count: 2,
        inference_node_display_names: ['gpu-host-01', 'gpu-host-02'],
        replicas: [
          runningReplica('replica-b1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3']),
          runningReplica('replica-b2', 'node-2', 'gpu-host-02', ['GPU-0', 'GPU-1']),
        ],
      },
    ]
    vi.mocked(setInferenceServiceReplicas).mockResolvedValue({
      inference_service: {
        inference_service_id: 'bbbbbbbb-0000-4000-8000-000000000002',
        model_catalog_id: 'onprem-ai',
        deploy_profile_path: config.id,
        routing_model_id: 'qwen3-32b',
        requested_at: '2026-09-02T09:00:00Z',
        replicas: [replicaViewFixture()],
      },
      added_inference_service_replica_ids: ['replica-new'],
      removed_inference_service_replica_ids: ['replica-b1'],
      kept_inference_service_replica_ids: ['replica-b2'],
      warnings: [],
    })
    const wrapper = await mountPage()
    await settle()

    const select = byTestId<HTMLSelectElement>('deploy-target-service')!
    expect([...select.options].map((option) => option.textContent)).toEqual([
      'New service',
      expect.stringContaining('1 replica on gpu-host-01'),
      expect.stringContaining('2 replicas on gpu-host-01, gpu-host-02'),
    ])
    await choose('deploy-target-service', 'bbbbbbbb-0000-4000-8000-000000000002')

    // The Replicas list is the service's replicas, ordinary entries marked running.
    expect(byTestId('replica-entry-1-node')!.textContent).toContain('gpu-host-01')
    expect(byTestId('replica-entry-1-running')).not.toBeNull()
    expect(byTestId('replica-entry-2-node')!.textContent).toContain('gpu-host-02')
    expect(byTestId('replica-entry-3')).toBeNull()
    const lastProposal = vi.mocked(proposeReplicaPlacement).mock.lastCall![0]
    expect(lastProposal.inference_service_id).toBe('bbbbbbbb-0000-4000-8000-000000000002')
    expect(lastProposal.draft_replicas).toEqual([
      { inference_node_id: 'node-1', gpu_uuids: ['GPU-2', 'GPU-3'] },
      { inference_node_id: 'node-2', gpu_uuids: ['GPU-0', 'GPU-1'] },
    ])

    // x removes a running one like any entry: gone, not struck through.
    byTestId<HTMLButtonElement>('replica-entry-1-remove')!.click()
    await settle()
    expect(byTestId('replica-entry-1-node')!.textContent).toContain('gpu-host-02')
    expect(byTestId('replica-entry-2')).toBeNull()
    await tick('gpu-list-node-1', 'GPU-0')
    await tick('gpu-list-node-1', 'GPU-1')
    byTestId<HTMLButtonElement>('move-to-deploy-submit')!.click()
    await settle()

    const submit = byTestId<HTMLButtonElement>('deploy-submit')!
    expect(submit.textContent).toContain('Apply 2 replicas')
    submit.click()
    await settle()

    expect(deployInferenceService).not.toHaveBeenCalled()
    // The whole list; the control plane decides what to keep, undeploy and deploy.
    expect(setInferenceServiceReplicas).toHaveBeenCalledWith({
      inference_service_id: 'bbbbbbbb-0000-4000-8000-000000000002',
      replicas: [
        { inference_node_id: 'node-2', gpu_uuids: ['GPU-0', 'GPU-1'], ...NO_ENV_FILES },
        { inference_node_id: 'node-1', gpu_uuids: ['GPU-0', 'GPU-1'], ...NO_ENV_FILES },
      ],
    })
    expect(router.currentRoute.value.name).toBe(RouteNames.Models)
    expect(toast.success).toHaveBeenCalled()
    wrapper.unmount()
  })

  it('opens on the running service `?service=` names, with its replicas listed', async () => {
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
    }]
    const wrapper = await mountPage({
      catalog: config.model_catalog_id,
      profile: config.id,
      service: 'aaaaaaaa-0000-4000-8000-000000000001',
    })
    await settle()

    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value)
      .toBe('aaaaaaaa-0000-4000-8000-000000000001')
    expect(byTestId('replica-entry-1-running')).not.toBeNull()
    expect(vi.mocked(proposeReplicaPlacement).mock.lastCall![0].inference_service_id)
      .toBe('aaaaaaaa-0000-4000-8000-000000000001')
    wrapper.unmount()
  })

  it('preselects `?service=` when a live update supersedes the opening placement request', async () => {
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
    }]
    // The opening request is held until the live inventory moved and asked again.
    let releaseFirst: () => void = () => undefined
    const firstHeld = new Promise<void>((resolve) => { releaseFirst = resolve })
    let calls = 0
    vi.mocked(proposeReplicaPlacement).mockImplementation(async (command) => {
      calls += 1
      if (calls === 1) await firstHeld
      return placementAnswer(command)
    })
    const wrapper = await mountPage({
      catalog: config.model_catalog_id,
      profile: config.id,
      service: 'aaaaaaaa-0000-4000-8000-000000000001',
    })
    liveStats.inferenceServiceInventory = { generated_at: '2026-11-08T00:00:00Z' }
    await settle()
    releaseFirst()
    await settle()

    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value)
      .toBe('aaaaaaaa-0000-4000-8000-000000000001')
    expect(byTestId('replica-entry-1-running')).not.toBeNull()
    wrapper.unmount()
  })

  it('preselects the first running service by default, and the one `?service=` names over it', async () => {
    const service = (id: string, node: string) => ({
      inference_service_id: id,
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: [node === 'node-1' ? 'gpu-host-01' : 'gpu-host-02'],
      replicas: [runningReplica(`replica-${id}`, node, node === 'node-1' ? 'gpu-host-01' : 'gpu-host-02', ['GPU-0'])],
    })
    existingServices = [
      service('aaaaaaaa-0000-4000-8000-000000000001', 'node-1'),
      service('bbbbbbbb-0000-4000-8000-000000000002', 'node-2'),
    ]
    let wrapper = await mountPage()
    await settle()
    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value)
      .toBe('aaaaaaaa-0000-4000-8000-000000000001')
    expect(byTestId('replica-entry-1-node')!.textContent).toContain('gpu-host-01')
    wrapper.unmount()

    wrapper = await mountPage({
      catalog: config.model_catalog_id,
      profile: config.id,
      service: 'bbbbbbbb-0000-4000-8000-000000000002',
    })
    await settle()
    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value)
      .toBe('bbbbbbbb-0000-4000-8000-000000000002')
    expect(byTestId('replica-entry-1-node')!.textContent).toContain('gpu-host-02')
    wrapper.unmount()
  })

  it('opens on a new service when no service of the profile runs', async () => {
    existingServices = []
    const wrapper = await mountPage({ catalog: config.model_catalog_id, profile: config.id, service: 'gone' })
    await settle()
    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value).toBe('new')
    wrapper.unmount()
  })

  it('undeploys the service when every replica leaves the list', async () => {
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
    }]
    vi.mocked(setInferenceServiceReplicas).mockResolvedValue({
      inference_service: null,
      added_inference_service_replica_ids: [],
      removed_inference_service_replica_ids: [],
      kept_inference_service_replica_ids: [],
      warnings: [],
    })
    const wrapper = await mountPage()
    await settle()
    await choose('deploy-target-service', 'aaaaaaaa-0000-4000-8000-000000000001')
    byTestId<HTMLButtonElement>('replica-entry-1-remove')!.click()
    await settle()

    const submit = byTestId<HTMLButtonElement>('deploy-submit')!
    expect(submit.disabled).toBe(false)
    expect(submit.textContent).toContain('Undeploy the service')
    submit.click()
    await settle()
    expect(setInferenceServiceReplicas).toHaveBeenCalledWith({
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      replicas: [],
    })
    wrapper.unmount()
  })

  it('starts empty again when switching back to a new service', async () => {
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
    }]
    const wrapper = await mountPage()
    await settle()
    await choose('deploy-target-service', 'aaaaaaaa-0000-4000-8000-000000000001')
    expect(byTestId('replica-entry-1')).not.toBeNull()
    await choose('deploy-target-service', 'new')
    expect(byTestId('replica-entry-1')).toBeNull()
    expect(byTestId('deploy-disabled-reason')!.textContent).toContain('Add at least one replica')
    wrapper.unmount()
  })

  it('goes back to a new service when the chosen one stops running', async () => {
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
    }]
    const wrapper = await mountPage()
    await settle()
    await choose('deploy-target-service', 'aaaaaaaa-0000-4000-8000-000000000001')
    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value)
      .toBe('aaaaaaaa-0000-4000-8000-000000000001')

    existingServices = []
    await addByCount(1)
    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value).toBe('new')
    expect(byTestId<HTMLButtonElement>('deploy-submit')!.textContent).toContain('Deploy 1 replica')
    wrapper.unmount()
  })

  it('deploys a named revision as a new service: every request names it and nothing is preselected', async () => {
    const REVISION = '5418bca'.padEnd(40, '0')
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
    }]
    const wrapper = await mountPage({ catalog: config.model_catalog_id, profile: config.id, revision: REVISION })
    await settle()

    expect(byTestId('deploy-revision-stub')!.getAttribute('data-revision')).toBe(REVISION)
    // A running service exists, and the form still stays on a new one.
    expect(byTestId<HTMLSelectElement>('deploy-target-service')!.value).toBe('new')
    expect(vi.mocked(proposeReplicaPlacement).mock.calls.at(-1)![0]).toMatchObject({ model_catalog_revision_id: REVISION })

    await addByCount(1)
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()

    expect(deployInferenceService).toHaveBeenCalledTimes(1)
    expect(vi.mocked(deployInferenceService).mock.calls[0][0]).toMatchObject({
      deploy_profile_path: config.id,
      model_catalog_revision_id: REVISION,
    })
    wrapper.unmount()
  })

  it('names no revision and shows no revision notice when the link names none', async () => {
    const wrapper = await mountPage()
    await settle()
    await addByCount(1)
    byTestId<HTMLButtonElement>('deploy-submit')!.click()
    await settle()

    expect(byTestId('deploy-revision-stub')).toBeNull()
    expect(vi.mocked(proposeReplicaPlacement).mock.calls.at(-1)![0]).not.toHaveProperty('model_catalog_revision_id')
    expect(vi.mocked(deployInferenceService).mock.calls[0][0]).not.toHaveProperty('model_catalog_revision_id')
    wrapper.unmount()
  })

  it('does not name the revision for a running service the operator chose: it runs its own copy', async () => {
    const REVISION = '5418bca'.padEnd(40, '0')
    existingServices = [{
      inference_service_id: 'aaaaaaaa-0000-4000-8000-000000000001',
      routing_model_id: 'qwen3-32b',
      requested_at: '2026-09-01T09:00:00Z',
      replica_count: 1,
      inference_node_display_names: ['gpu-host-01'],
      replicas: [runningReplica('replica-a1', 'node-1', 'gpu-host-01', ['GPU-2', 'GPU-3'])],
    }]
    const wrapper = await mountPage({ catalog: config.model_catalog_id, profile: config.id, revision: REVISION })
    await settle()
    await choose('deploy-target-service', 'aaaaaaaa-0000-4000-8000-000000000001')

    const last = vi.mocked(proposeReplicaPlacement).mock.calls.at(-1)![0]
    expect(last.inference_service_id).toBe('aaaaaaaa-0000-4000-8000-000000000001')
    expect(last).not.toHaveProperty('model_catalog_revision_id')
    wrapper.unmount()
  })
})
