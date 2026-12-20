/**
 * A model card says what the deploy profile checker found the way DEVELOPMENT.md (UI,
 * "Compact inline, depth in a dialog") asks: a count behind an icon on the card, the
 * findings themselves one click away in the check report dialog. A finding's sentence
 * never sits on the card, whichever rule wrote it.
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { createPinia, setActivePinia } from 'pinia'
import ModelsPage from '@/pages/ModelsPage.vue'
import { RouteNames } from '@/router/route-names'
import { TooltipProvider } from '@/components/ui/tooltip'
import {
  fetchDeployProfileRecord,
  fetchModelCatalogDeployProfiles,
  type ModelCatalogBuildStatus,
} from '@/utils/modelCatalogDeployProfiles'
import { fetchDeployProfileCheck, type CheckReport } from '@/utils/deployProfileChecks'

const liveStats = reactive({
  modelArtifactInventory: null as unknown,
  inferenceServiceInventory: null as unknown,
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
// The catalog update check has its own test (useModelCatalogUpdates.test.ts).
const catalogUpdatesCheckNow = vi.hoisted(() => vi.fn())
vi.mock('@/composables/useModelCatalogUpdates', async () => {
  const { computed, ref } = await import('vue')
  return {
    useModelCatalogUpdates: () => ({
      catalogsWithUpdate: computed(() => []),
      checking: ref(false),
      applying: ref(false),
      applyUnavailableReason: computed(() => 'Every model catalog is up to date'),
      checkedAgo: computed(() => 'Checked just now'),
      applyUpdates: vi.fn(),
      checkUnavailableReason: computed(() => null),
      checkNow: catalogUpdatesCheckNow,
    }),
  }
})
vi.mock('@/utils/modelCatalogDeployProfiles', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogDeployProfiles')>()),
  fetchModelCatalogDeployProfiles: vi.fn(),
  fetchDeployProfileRecord: vi.fn(),
}))
// The check dialog's Investigate button reads the beta feature switch.
vi.mock('@/composables/useControlPlaneFacts', () => ({
  useControlPlaneFacts: () => ({ featureEnabled: () => false }),
}))
vi.mock('@/utils/deployProfileChecks', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/deployProfileChecks')>()),
  fetchDeployProfileCheck: vi.fn(),
}))

const PROFILE_PATH = 'rtx6k/___probe___-mismatch'

/** The sentence the checker's replica.engine-gpu-memory rule writes for this profile. */
const FINDING_MESSAGE =
  'the engine is set to take 79.3 GiB of each ___probe___ GPU (0.83 of its 95.6 GiB), ' +
  'but the profile allocates 88 GiB on each GPU, so memory booked for it stays unused'

/** One listed profile as the control plane answers it: the checker's counts, no text. */
function listedProfile(checkWarnings: number, throughput: Record<string, unknown> = {}) {
  return {
    deploy_profile_path: PROFILE_PATH,
    model_catalog_id: 'onprem-ai',
    display: {
      name: '___probe___ Model',
      subtitle: null,
      logo: null,
      logo_url: null,
      short_description: 'A ___probe___ model whose engine takes other memory than it allocates.',
      maturity: 'stable',
      author: '___probe___ author',
    },
    issue_description: null,
    check_errors: 0,
    check_warnings: checkWarnings,
    tested_on: ['nvidia-rtx-pro-6000-blackwell'],
    params_b: 6,
    active_params_b: null,
    moe: false,
    embedding: false,
    multimodal: false,
    image_input: false,
    image_output: false,
    passthrough_endpoints: [],
    reasoning: false,
    tool_use: false,
    mtp: false,
    speculative_decoding: null,
    shown_benchmark_file: null,
    tps_decode: null,
    tps_prefill: null,
    plateau_concurrency: null,
    shown_embedding_benchmark_file: null,
    embedding_query_latency_seconds: null,
    embedding_indexing_inputs_per_second: null,
    shown_ocr_benchmark_file: null,
    ocr_seconds_per_page: null,
    ocr_pages_per_minute: null,
    ocr_accuracy_score: null,
    decisions: false,
    capabilities: [],
    shown_decision_benchmark_file: null,
    decision_seconds_per_decision: null,
    decision_decisions_per_second: null,
    decision_accuracy_score: null,
    context_length: 32768,
    runtime: 'sglang',
    routing_model_id: '___probe___-model',
    weight_format: 'fp8',
    gpu_count: 1,
    release_date: null,
    license: null,
    ...throughput,
  }
}

/** A profile's benchmark file and the figures the control plane reads from it. */
const MEASURED = {
  shown_benchmark_file: {
    kind: 'performance',
    path: 'benchmarks/2026-11-08-1000Z-llmperfbench.yaml',
    measured_on: '2026-11-08',
    gpu_product: 'nvidia-rtx-pro-6000-blackwell',
    gpu_count: 1,
  },
  tps_decode: 30.7,
  tps_prefill: 2202,
  plateau_concurrency: 32,
}

const REPORT: CheckReport = {
  deploy_profile_path: PROFILE_PATH,
  model_catalog_revision_id: '___probe___-revision',
  problems: [
    {
      rule_id: 'replica.engine-gpu-memory',
      severity: 'warning',
      file: 'compose.yaml',
      line: 7,
      message: FINDING_MESSAGE,
      next_step: "set the engine's memory share and memory_bytes_per_device to agree",
    },
  ],
  passed: [],
  not_checked: [],
  error_report_id: null,
}

let wrapper: VueWrapper | null = null

const FILTER_OPTIONS = {
  model_catalogs: [
    { model_catalog_id: 'onprem-ai', name: 'onprem-ai', draft_of_model_catalog_id: null, git_ref: 'main' },
    { model_catalog_id: '___probe___-acme', name: 'acme', draft_of_model_catalog_id: null, git_ref: 'main' },
  ],
  official_deployment_catalog_ids: ['onprem-ai'],
  gpu_counts: [1],
  hardware_products: [
    { hardware_product_id: 'nvidia-rtx-pro-6000-blackwell', display_name: 'NVIDIA RTX PRO 6000 Blackwell' },
  ],
  gpu_counts_that_fit_an_inference_node: [1],
  hardware_product_ids_on_inference_nodes: ['nvidia-rtx-pro-6000-blackwell'],
}

let router: ReturnType<typeof createRouter>

/** A catalog whose rows are built from its current revision. */
function catalogStatus(overrides: Partial<ModelCatalogBuildStatus> = {}): ModelCatalogBuildStatus {
  return {
    model_catalog_id: 'onprem-ai',
    status: 'current',
    rows_from_revision_id: 'a'.repeat(40),
    updating_to_revision_id: null,
    updating_since: null,
    updating_progress: null,
    failure: null,
    ...overrides,
  }
}

async function mountPage(
  checkWarnings: number,
  throughput: Record<string, unknown> = {},
  options: {
    profiles?: Record<string, unknown>[]
    filterOptions?: typeof FILTER_OPTIONS
    query?: Record<string, string>
    catalogs?: ModelCatalogBuildStatus[]
  } = {},
): Promise<void> {
  // The page reads the one shared deploy profile list (stores/deployProfiles.ts).
  const pinia = createPinia()
  setActivePinia(pinia)
  vi.mocked(fetchModelCatalogDeployProfiles).mockResolvedValue({
    deployProfiles: (options.profiles ?? [listedProfile(checkWarnings, throughput)]) as never,
    errors: [],
    catalogs: options.catalogs ?? [catalogStatus()],
    filterOptions: (options.filterOptions ?? FILTER_OPTIONS) as never,
  })
  // The check dialog shows the result stored with the profile's record.
  vi.mocked(fetchDeployProfileRecord).mockResolvedValue({
    stored_check_result: REPORT,
    checked_at: '2026-11-08T10:00:00Z',
    sources: [],
    images: [],
  } as never)
  vi.mocked(fetchDeployProfileCheck).mockResolvedValue(REPORT)
  router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/models', name: RouteNames.Models, component: ModelsPage },
      {
        path: '/models/:modelCatalogId/tree/:deployProfilePath+',
        name: RouteNames.DeployProfile,
        component: { template: '<div />' },
      },
      { path: '/:other(.*)*', name: 'other', component: { template: '<div />' } },
    ],
  })
  await router.push({ name: RouteNames.Models, query: options.query ?? {} })
  await router.isReady()
  // The page is kept alive in the app, so it loads on activation.
  // Inside the app's TooltipProvider (App.vue), which the menus' disabled-reason icons need.
  wrapper = mount({
    components: { TooltipProvider },
    template: '<TooltipProvider><RouterView v-slot="{ Component }"><KeepAlive><component :is="Component" /></KeepAlive></RouterView></TooltipProvider>',
  }, {
    attachTo: document.body,
    global: { plugins: [router, pinia] },
  })
  await flushPromises()
}

const triangle = () =>
  document.body.querySelector<HTMLButtonElement>(
    `[data-testid="deploy-profile-check-triangle-${PROFILE_PATH}"]`,
  )

afterEach(() => {
  sessionStorage.clear()
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  vi.clearAllMocks()
})

describe('a model card and the deploy profile checker', () => {
  it('shows a finding as a count behind an icon, never as its sentence', async () => {
    await mountPage(1)

    expect(document.body.textContent).toContain('___probe___ Model')
    const button = triangle()
    expect(button).not.toBeNull()
    expect(button!.getAttribute('aria-label')).toContain('1 warning')
    // The card holds no finding's text: not the message, not a fragment of it.
    expect(document.body.textContent).not.toContain(FINDING_MESSAGE)
    expect(document.body.textContent).not.toContain('allocates 88 GiB')
    // The report is read only when it is opened, and the checker never runs on its own.
    expect(fetchDeployProfileRecord).not.toHaveBeenCalled()
    expect(fetchDeployProfileCheck).not.toHaveBeenCalled()
  })

  it('opens the finding in the check report dialog, one click away', async () => {
    await mountPage(1)

    triangle()!.click()
    await flushPromises()

    // The stored result, from the profile's record; no check runs.
    expect(fetchDeployProfileRecord).toHaveBeenCalledWith('onprem-ai', PROFILE_PATH)
    expect(fetchDeployProfileCheck).not.toHaveBeenCalled()
    const dialog = document.body.querySelector('[role="dialog"]')
    expect(dialog).not.toBeNull()
    expect(dialog!.textContent).toContain(FINDING_MESSAGE)
  })

  it('gives each model card Deploy, Download and Edit, and Edit opens the definition page', async () => {
    await mountPage(0)
    const card = document.body.querySelector('[data-testid^="model-actions-"]')!
    expect(card.querySelector('[data-testid="model-action-deploy"]')).not.toBeNull()
    expect(card.querySelector('[data-testid="model-action-download"]')).not.toBeNull()
    const edit = card.querySelector('[data-testid="model-action-edit"]') as HTMLAnchorElement
    // The definition page opens on its overview, not on one of its files.
    expect(edit.getAttribute('href')).toBe(`/models/onprem-ai/tree/${PROFILE_PATH}`)
    // The actions menu lives on the definition page, not on the card.
    expect(card.querySelector('[aria-label^="More"]')).toBeNull()
  })
})

/** An embedding model's embeddings benchmark file and the figures the control plane reads from it. */
const EMBEDDINGS_MEASURED = {
  embedding: true,
  shown_embedding_benchmark_file: {
    kind: 'embedding',
    path: 'benchmarks/2026-11-20-1040Z-embedperfbench.yaml',
    measured_on: '2026-11-20T10:40:00Z',
    gpu_product: 'nvidia-rtx-pro-6000-blackwell',
    gpu_count: 1,
  },
  embedding_query_latency_seconds: 0.011,
  embedding_indexing_inputs_per_second: 2390,
}

describe("an embedding model card's measured speed", () => {
  const speed = () =>
    document.body.querySelector<HTMLElement>(`[data-testid="deploy-profile-embedding-speed-${PROFILE_PATH}"]`)!

  it('shows the query latency and the indexing throughput, never tokens per second', async () => {
    await mountPage(0, EMBEDDINGS_MEASURED)

    expect(speed().querySelector('[data-testid="deploy-profile-embedding-query-latency"]')!.textContent).toBe('11 ms')
    expect(speed().querySelector('[data-testid="deploy-profile-embedding-indexing"]')!.textContent).toBe('2,390/s')
    expect(speed().title).toContain('measured 2026-11-20 10:40 UTC on 1 x nvidia-rtx-pro-6000-blackwell')
    expect(document.body.querySelector(`[data-testid="deploy-profile-tps-${PROFILE_PATH}"]`)).toBeNull()
  })

  it('shows the absence marker and its reason without an embeddings benchmark', async () => {
    await mountPage(0, { embedding: true })

    expect(speed().querySelector('[data-testid="deploy-profile-embedding-query-latency"]')!.textContent).toBe('N/A')
    expect(speed().querySelector('[data-testid="deploy-profile-embedding-indexing"]')!.textContent).toBe('N/A')
    expect(speed().title).toContain('has no embeddings benchmark file')
  })
})

/** A model that reads images, its OCR benchmark file and the figures the control plane reads from it. */
const OCR_MEASURED = {
  multimodal: true,
  image_input: true,
  shown_ocr_benchmark_file: {
    kind: 'ocr',
    path: 'benchmarks/2026-11-20-1100Z-ocrperfbench.yaml',
    measured_on: '2026-11-20T11:00:00Z',
    gpu_product: 'nvidia-h200-nvl',
    gpu_count: 1,
  },
  ocr_seconds_per_page: 5.1,
  ocr_pages_per_minute: 452,
  ocr_accuracy_score: 0.7634,
}

describe("an OCR model card's measured speed", () => {
  const ocr = () =>
    document.body.querySelector<HTMLElement>(`[data-testid="deploy-profile-ocr-speed-${PROFILE_PATH}"]`)

  it('shows one page alone and the most pages per minute beside the tokens per second', async () => {
    await mountPage(0, OCR_MEASURED)

    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-seconds-per-page"]')!.textContent).toBe('5.1 s')
    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-pages-per-minute"]')!.textContent).toBe('452 pages/min')
    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-accuracy"]')!.textContent).toBe('76.3% olmOCR-Bench')
    expect(ocr()!.textContent).toContain('Page:')
    expect(ocr()!.title).toContain('measured 2026-11-20 11:00 UTC on 1 x nvidia-h200-nvl')
    // The model's text generation speed stays drawn beside it.
    expect(document.body.querySelector(`[data-testid="deploy-profile-tps-${PROFILE_PATH}"]`)).not.toBeNull()
  })

  it('shows the absence marker and its reason for a model that reads images without an OCR benchmark', async () => {
    await mountPage(0, { multimodal: true, image_input: true })

    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-seconds-per-page"]')!.textContent).toBe('N/A')
    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-pages-per-minute"]')!.textContent).toBe('N/A')
    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-accuracy"]')!.textContent).toBe('N/A')
    expect(ocr()!.title).toContain('has no OCR benchmark file')
  })

  it('names the missing full pass when the OCR benchmark measured speed only', async () => {
    await mountPage(0, { ...OCR_MEASURED, ocr_accuracy_score: null })

    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-accuracy"]')!.textContent).toBe('N/A')
    expect(ocr()!.title).toContain('the run made no full pass over every page')
    expect(ocr()!.querySelector('[data-testid="deploy-profile-ocr-pages-per-minute"]')!.textContent).toBe('452 pages/min')
  })

  it('draws no OCR figure for a model that takes no image', async () => {
    await mountPage(0)

    expect(ocr()).toBeNull()
  })
})

/** A model that answers typed decisions, its decision benchmark file and the figures the control plane reads from it. */
const DECISIONS_MEASURED = {
  decisions: true,
  shown_decision_benchmark_file: {
    kind: 'decision',
    path: 'benchmarks/2026-12-02-0912Z-decisionperfbench.yaml',
    measured_on: '2026-12-02T09:12:00Z',
    gpu_product: 'nvidia-rtx-pro-6000-blackwell',
    gpu_count: 1,
  },
  decision_seconds_per_decision: 0.083,
  decision_decisions_per_second: 17.04,
  decision_accuracy_score: 0.8421,
}

describe("a decision model card's measured speed", () => {
  const decision = () =>
    document.body.querySelector<HTMLElement>(`[data-testid="deploy-profile-decision-speed-${PROFILE_PATH}"]`)

  it('shows one decision alone, the most decisions per second and the correct answers beside the tokens per second', async () => {
    await mountPage(0, DECISIONS_MEASURED)

    expect(decision()!.querySelector('[data-testid="deploy-profile-decision-seconds-per-decision"]')!.textContent).toBe('83 ms')
    expect(decision()!.querySelector('[data-testid="deploy-profile-decision-decisions-per-second"]')!.textContent).toBe('17/s')
    expect(decision()!.querySelector('[data-testid="deploy-profile-decision-accuracy"]')!.textContent).toBe('84.2% correct')
    expect(decision()!.textContent).toContain('Decision:')
    expect(decision()!.title).toContain('measured 2026-12-02 09:12 UTC on 1 x nvidia-rtx-pro-6000-blackwell')
    // The model's text generation speed stays drawn beside it.
    expect(document.body.querySelector(`[data-testid="deploy-profile-tps-${PROFILE_PATH}"]`)).not.toBeNull()
  })

  it('shows the absence marker and its reason for a decision model without a decision benchmark', async () => {
    await mountPage(0, { decisions: true })

    expect(decision()!.querySelector('[data-testid="deploy-profile-decision-seconds-per-decision"]')!.textContent).toBe('N/A')
    expect(decision()!.querySelector('[data-testid="deploy-profile-decision-decisions-per-second"]')!.textContent).toBe('N/A')
    expect(decision()!.querySelector('[data-testid="deploy-profile-decision-accuracy"]')!.textContent).toBe('N/A')
    expect(decision()!.title).toContain('has no decision benchmark file')
  })

  it('names the missing full pass when the benchmark measured speed only', async () => {
    await mountPage(0, { ...DECISIONS_MEASURED, decision_accuracy_score: null })

    expect(decision()!.querySelector('[data-testid="deploy-profile-decision-accuracy"]')!.textContent).toBe('N/A')
    expect(decision()!.title).toContain('the run made no full pass over every case')
  })

  it('draws no decision figure for a model that answers no typed decisions', async () => {
    await mountPage(0)

    expect(decision()).toBeNull()
  })
})

describe("a model card's measured throughput", () => {
  const tps = () =>
    document.body.querySelector<HTMLElement>(`[data-testid="deploy-profile-tps-${PROFILE_PATH}"]`)!

  it('shows decode and prefill tokens per second from the profile benchmark', async () => {
    await mountPage(0, MEASURED)

    expect(tps().querySelector('[data-testid="deploy-profile-tps-decode"]')!.textContent).toBe('31')
    expect(tps().querySelector('[data-testid="deploy-profile-tps-prefill"]')!.textContent).toBe('2,202')
    expect(tps().title).toContain('measured 2026-11-08 on 1 x nvidia-rtx-pro-6000-blackwell')
    expect(tps().title).toContain('stops growing at 32 concurrent requests')
  })

  it('stays drawn with an absence marker and its reason when the profile records no benchmark', async () => {
    await mountPage(0)

    expect(tps()).not.toBeNull()
    expect(tps().querySelector('[data-testid="deploy-profile-tps-decode"]')!.textContent).toBe('N/A')
    expect(tps().querySelector('[data-testid="deploy-profile-tps-prefill"]')!.textContent).toBe('N/A')
    expect(tps().title).toContain('has no benchmark file')
  })

  it('marks only the figure the benchmark did not measure as absent', async () => {
    await mountPage(0, {
      ...MEASURED,
      tps_decode: null,
      tps_prefill: 2202,
    })

    expect(tps().querySelector('[data-testid="deploy-profile-tps-decode"]')!.textContent).toBe('N/A')
    expect(tps().querySelector('[data-testid="deploy-profile-tps-prefill"]')!.textContent).toBe('2,202')
    expect(tps().title).toContain('decode N/A (no workload measured one request alone)')
  })
})

/** A profile of the list, by its path, GPU count and hardware product. */
function profileOn(path: string, gpuCount: number, product: string) {
  return { ...listedProfile(0), deploy_profile_path: path, gpu_count: gpuCount, tested_on: [product], display: { ...listedProfile(0).display, name: path } }
}

const FOUR_GPU_NODE_OPTIONS = {
  model_catalogs: [
    { model_catalog_id: 'onprem-ai', name: 'onprem-ai', draft_of_model_catalog_id: null, git_ref: 'main' },
    { model_catalog_id: '___probe___-acme', name: 'acme', draft_of_model_catalog_id: null, git_ref: 'main' },
  ],
  official_deployment_catalog_ids: ['onprem-ai'],
  gpu_counts: [1, 2, 4, 8],
  hardware_products: [
    { hardware_product_id: 'nvidia-h200', display_name: 'NVIDIA H200' },
    { hardware_product_id: 'nvidia-rtx-pro-6000-blackwell', display_name: 'NVIDIA RTX PRO 6000 Blackwell' },
  ],
  gpu_counts_that_fit_an_inference_node: [1, 2, 4],
  hardware_product_ids_on_inference_nodes: ['nvidia-rtx-pro-6000-blackwell'],
}

const MIXED_PROFILES = [
  profileOn('rtx6k/___probe___-one', 1, 'nvidia-rtx-pro-6000-blackwell'),
  profileOn('rtx6k/___probe___-four', 4, 'nvidia-rtx-pro-6000-blackwell'),
  profileOn('rtx6k/___probe___-eight', 8, 'nvidia-rtx-pro-6000-blackwell'),
  profileOn('h200/___probe___-one', 1, 'nvidia-h200'),
]

describe('the GPU and hardware filters', () => {
  it('preselect what the inference nodes have and write it into the address', async () => {
    await mountPage(0, {}, { profiles: MIXED_PROFILES, filterOptions: FOUR_GPU_NODE_OPTIONS })

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-one')
    expect(text).toContain('rtx6k/___probe___-four')
    expect(text).not.toContain('rtx6k/___probe___-eight')
    expect(text).not.toContain('h200/___probe___-one')
    expect(router.currentRoute.value.query.gpus).toBe('1,2,4')
    expect(router.currentRoute.value.query.hardware).toBe('nvidia-rtx-pro-6000-blackwell')
  })

  it('takes the filters from the address over the preselection', async () => {
    await mountPage(0, {}, {
      profiles: MIXED_PROFILES,
      filterOptions: FOUR_GPU_NODE_OPTIONS,
      query: { gpus: '1', hardware: 'nvidia-h200' },
    })

    const text = document.body.textContent!
    expect(text).toContain('h200/___probe___-one')
    expect(text).not.toContain('rtx6k/___probe___-one')
    expect(router.currentRoute.value.query.gpus).toBe('1')
  })

  it('name their selection on the icon button and mark only a filter changed from its default', async () => {
    await mountPage(0, {}, {
      profiles: MIXED_PROFILES,
      filterOptions: FOUR_GPU_NODE_OPTIONS,
      query: { hardware: 'nvidia-h200' },
    })

    const gpus = document.body.querySelector<HTMLButtonElement>('[data-testid="models-filter-gpus"]')!
    const hardware = document.body.querySelector<HTMLButtonElement>('[data-testid="models-filter-hardware"]')!
    expect(gpus.getAttribute('aria-label')).toBe('GPUs: 1, 2, 4')
    expect(hardware.getAttribute('aria-label')).toBe('Hardware: NVIDIA H200')
    expect(gpus.textContent!.trim()).toBe('')
    expect(document.body.querySelector('[data-testid="models-filter-gpus-changed"]')).toBeNull()
    expect(document.body.querySelector('[data-testid="models-filter-hardware-changed"]')).not.toBeNull()
  })

  it('keeps the filters when the operator leaves the page and comes back', async () => {
    await mountPage(0, {}, {
      profiles: MIXED_PROFILES,
      filterOptions: FOUR_GPU_NODE_OPTIONS,
      query: { gpus: '8', search: 'eight' },
    })
    await router.push('/servers')
    await flushPromises()
    await router.push({ name: RouteNames.Models })
    await flushPromises()

    expect(router.currentRoute.value.query.gpus).toBe('8')
    expect(router.currentRoute.value.query.search).toBe('eight')
    expect(document.body.textContent).toContain('rtx6k/___probe___-eight')
  })
})

describe('a model row in the list view', () => {
  it('offers Deploy, Download and Edit behind its actions menu', async () => {
    await mountPage(0, {}, { query: { view: 'list' } })

    const trigger = document.body.querySelector<HTMLButtonElement>(
      `[data-testid="model-row-actions-${PROFILE_PATH}"]`,
    )!
    expect(trigger.getAttribute('aria-label')).toBe('Actions for ___probe___ Model')
    trigger.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await flushPromises()

    expect(document.body.querySelector('[data-testid="model-row-action-deploy"]')).not.toBeNull()
    expect(document.body.querySelector('[data-testid="model-row-action-download"]')).not.toBeNull()
    const edit = document.body.querySelector<HTMLElement>('[data-testid="model-row-action-edit"]')!
    edit.click()
    await flushPromises()
    expect(router.currentRoute.value.path).toBe(`/models/onprem-ai/tree/${PROFILE_PATH}`)
  })
})

describe('the capability filter', () => {
  it('shows only the models that call tools when Tools is ticked', async () => {
    await mountPage(0, {}, {
      profiles: [
        { ...profileOn('rtx6k/___probe___-tools', 1, 'nvidia-rtx-pro-6000-blackwell'), capabilities: ['tools'] },
        profileOn('rtx6k/___probe___-no-tools', 1, 'nvidia-rtx-pro-6000-blackwell'),
      ],
      query: { capability: 'tools' },
    })

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-tools')
    expect(text).not.toContain('rtx6k/___probe___-no-tools')
    expect(router.currentRoute.value.query.capability).toBe('tools')
  })

  it('lists a decision model under Decisions', async () => {
    await mountPage(0, {}, {
      profiles: [
        { ...profileOn('rtx6k/___probe___-decide', 1, 'nvidia-rtx-pro-6000-blackwell'), capabilities: ['vision', 'decisions'] },
        profileOn('rtx6k/___probe___-chat', 1, 'nvidia-rtx-pro-6000-blackwell'),
      ],
      query: { capability: 'decisions' },
    })

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-decide')
    expect(text).not.toContain('rtx6k/___probe___-chat')
  })

  it('filters by the capabilities the control plane sends, never by the name or the description', async () => {
    await mountPage(0, {}, {
      profiles: [
        {
          ...profileOn('rtx6k/___probe___-worded', 1, 'nvidia-rtx-pro-6000-blackwell'),
          display: { ...listedProfile(0).display, name: 'rtx6k/___probe___-worded OCR Rerank', short_description: 'OCR and transcription.' },
          runtime: 'paddleocr',
        },
        { ...profileOn('rtx6k/___probe___-declared', 1, 'nvidia-rtx-pro-6000-blackwell'), capabilities: ['vision', 'ocr'] },
      ],
      query: { capability: 'ocr' },
    })

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-declared')
    expect(text).not.toContain('rtx6k/___probe___-worded')
  })

  it('lists an image model under Image Gen, from the capabilities the control plane sends', async () => {
    await mountPage(0, {}, {
      profiles: [
        {
          ...profileOn('rtx6k/___probe___-image', 1, 'nvidia-rtx-pro-6000-blackwell'),
          runtime: 'sglang-diffusion',
          capabilities: ['vision', 'image-gen'],
        },
        profileOn('rtx6k/___probe___-text', 1, 'nvidia-rtx-pro-6000-blackwell'),
      ],
      query: { capability: 'image-gen' },
    })

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-image')
    expect(text).not.toContain('rtx6k/___probe___-text')
  })

  it('lists Tools first in the menu', async () => {
    await mountPage(0)

    document.body.querySelector<HTMLButtonElement>('[data-testid="models-filter-capability"]')!
      .dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await flushPromises()

    const items = Array.from(document.body.querySelectorAll('[data-testid^="models-filter-capability-"]'))
      .map((item) => item.getAttribute('data-testid'))
      .filter((testId) => testId !== 'models-filter-capability-changed' && testId !== 'models-filter-capability-reset')
    expect(items[0]).toBe('models-filter-capability-tools')
    expect(items).toHaveLength(11)
  })
})

describe("a model card's facts", () => {
  it('shows no weight format, speculative decoding, release date or maturity line under the name', async () => {
    await mountPage(0, {}, {
      profiles: [{
        ...listedProfile(0),
        weight_format: 'nvfp4',
        speculative_decoding: 'mtp',
        release_date: '2026-08-14',
        params_b: 27.781427952,
        active_params_b: 3.81,
        display: { ...listedProfile(0).display, maturity: 'experimental' },
      }],
      query: { maturity: 'all' },
    })

    expect(document.body.querySelector(`[data-testid="deploy-profile-facts-${PROFILE_PATH}"]`)).toBeNull()
    const card = document.body.querySelector<HTMLElement>(`[data-testid="deploy-profile-card-${PROFILE_PATH}"]`)!
    expect(card.textContent).not.toContain('NVFP4')
    expect(card.textContent).not.toContain('2026 08 14')
    expect(card.textContent).not.toContain('experimental')
    expect(card.textContent).toContain('28 / 3.8 B')
    expect(card.textContent).not.toContain('27.781427952')
  })

  it('lists a profile whose maturity this control plane does not know under All, and searches it', async () => {
    // A maturity of a later release reaches the page as null: the control plane reads
    // the profile without the label, and the profile deploys the same.
    await mountPage(0, {}, {
      profiles: [{ ...listedProfile(0), display: { ...listedProfile(0).display, maturity: null } }],
      query: { maturity: 'all', search: PROFILE_PATH },
    })

    expect(document.body.querySelector(`[data-testid="deploy-profile-card-${PROFILE_PATH}"]`)).not.toBeNull()
  })

  it('shows no maturity tag on a row of the list view', async () => {
    await mountPage(0, {}, {
      profiles: [{ ...listedProfile(0), display: { ...listedProfile(0).display, maturity: 'experimental' } }],
      query: { maturity: 'all', view: 'list' },
    })

    const row = document.body.querySelector<HTMLElement>(`[data-testid="model-row-actions-${PROFILE_PATH}"]`)!.closest('tr')!
    expect(row.textContent).toContain('___probe___ Model')
    expect(row.textContent).not.toContain('experimental')
  })
})

describe('putting the filters back to their defaults', () => {
  /** Open a menu from its trigger, the way the keyboard does. */
  async function openMenu(testId: string): Promise<void> {
    document.body.querySelector<HTMLButtonElement>(`[data-testid="${testId}"]`)!
      .dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await flushPromises()
  }

  function item(testId: string): HTMLElement {
    return document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)!
  }

  it('offers each filter\'s reset always, disabled with the reason while it is at its default', async () => {
    await mountPage(0, {}, { filterOptions: FOUR_GPU_NODE_OPTIONS, profiles: MIXED_PROFILES })

    await openMenu('models-filter-maturity')
    const reset = item('models-filter-maturity-reset')
    expect(reset.textContent).toContain('Reset to default')
    expect(reset.getAttribute('data-disabled')).not.toBeNull()
    expect(reset.querySelector('[aria-label="This filter is already at its default."]')).not.toBeNull()
  })

  it('puts one changed filter back to its default and drops its dot', async () => {
    await mountPage(0, {}, {
      filterOptions: FOUR_GPU_NODE_OPTIONS,
      profiles: MIXED_PROFILES,
      query: { maturity: 'all', gpus: '8' },
    })
    expect(item('models-filter-gpus-changed')).not.toBeNull()

    await openMenu('models-filter-gpus')
    const reset = item('models-filter-gpus-reset')
    expect(reset.getAttribute('data-disabled')).toBeNull()
    reset.click()
    await flushPromises()

    // Back to the GPU counts the registered inference nodes fit; the other filter keeps its choice.
    expect(document.body.querySelector('[data-testid="models-filter-gpus-changed"]')).toBeNull()
    expect(router.currentRoute.value.query.gpus).toBe('1,2,4')
    expect(document.body.querySelector('[data-testid="models-filter-maturity-changed"]')).not.toBeNull()
  })

  it('puts every filter back at once from the page menu', async () => {
    await mountPage(0, {}, {
      filterOptions: FOUR_GPU_NODE_OPTIONS,
      profiles: MIXED_PROFILES,
      query: { maturity: 'all', gpus: '8', hardware: 'nvidia-h200', capability: 'tools' },
    })

    await openMenu('models-menu')
    const resetAll = item('models-menu-reset-filters')
    expect(resetAll.getAttribute('data-disabled')).toBeNull()
    resetAll.click()
    await flushPromises()

    expect(document.body.querySelector('[data-testid$="-changed"]')).toBeNull()
    expect(router.currentRoute.value.query.maturity).toBe('stable')
    expect(router.currentRoute.value.query.capability).toBeUndefined()

    // Nothing left to reset: the item stays, disabled, with why.
    await openMenu('models-menu')
    expect(item('models-menu-reset-filters').getAttribute('data-disabled')).not.toBeNull()
    expect(item('models-menu-reset-filters').querySelector('[aria-label="Every filter is at its default."]')).not.toBeNull()
  })

  it('checks the model catalogs for updates from the page menu', async () => {
    catalogUpdatesCheckNow.mockClear()
    await mountPage(0, {}, { profiles: MIXED_PROFILES })

    await openMenu('models-menu')
    const check = item('models-menu-check-catalogs')
    expect(check.textContent).toContain('Check for updates')
    expect(check.getAttribute('data-disabled')).toBeNull()
    check.click()
    await flushPromises()

    expect(catalogUpdatesCheckNow).toHaveBeenCalledTimes(1)
  })
})

describe('the catalog filter', () => {
  const PROFILES = [
    { ...profileOn('rtx6k/___probe___-official', 1, 'nvidia-rtx-pro-6000-blackwell') },
    { ...profileOn('rtx6k/___probe___-acme', 1, 'nvidia-rtx-pro-6000-blackwell'), model_catalog_id: '___probe___-acme' },
  ]

  it('shows only the official deployment catalog by default and writes it into the address', async () => {
    await mountPage(0, {}, { profiles: PROFILES })

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-official')
    expect(text).not.toContain('rtx6k/___probe___-acme')
    expect(router.currentRoute.value.query.catalog).toBe('onprem-ai')
    const trigger = document.body.querySelector<HTMLButtonElement>('[data-testid="models-filter-catalogs"]')!
    expect(trigger.getAttribute('aria-label')).toBe('Catalogs: onprem-ai')
    expect(document.body.querySelector('[data-testid="models-filter-catalogs-changed"]')).toBeNull()
  })

  it('takes the catalogs from the address, as a link from a catalog page names one', async () => {
    await mountPage(0, {}, { profiles: PROFILES, query: { catalog: '___probe___-acme' } })

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-acme')
    expect(text).not.toContain('rtx6k/___probe___-official')
    expect(document.body.querySelector('[data-testid="models-filter-catalogs-changed"]')).not.toBeNull()
  })

  it('adds a catalog to the selection from its menu', async () => {
    await mountPage(0, {}, { profiles: PROFILES })

    document.body.querySelector<HTMLButtonElement>('[data-testid="models-filter-catalogs"]')!
      .dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await flushPromises()
    document.body.querySelector<HTMLElement>('[data-testid="models-filter-catalogs-___probe___-acme"]')!.click()
    await flushPromises()

    const text = document.body.textContent!
    expect(text).toContain('rtx6k/___probe___-official')
    expect(text).toContain('rtx6k/___probe___-acme')
    expect(router.currentRoute.value.query.catalog).toBe('___probe___-acme,onprem-ai')
  })
})

describe('the catalog status beside the catalog filter', () => {
  const status = () => document.body.querySelector<HTMLElement>('[data-testid="models-catalog-status"]')!

  it('says every catalog is current', async () => {
    await mountPage(0)

    expect(status().querySelector('[data-testid="models-catalog-status-label"]')!.textContent).toBe('Current')
  })

  it('shows the progress of a catalog being updated, and keeps its rows', async () => {
    await mountPage(0, {}, {
      catalogs: [catalogStatus({
        status: 'updating',
        updating_to_revision_id: 'b'.repeat(40),
        updating_since: '2026-12-03T10:00:00Z',
        updating_progress: { profiles_built: 3, profiles_total: 10 },
      })],
    })

    expect(status().querySelector('[data-testid="models-catalog-status-label"]')!.textContent).toBe('Updating 3/10')
    expect(status().querySelector('svg.animate-spin')).not.toBeNull()
    expect(document.body.textContent).toContain('___probe___ Model')
  })

  it("names a failed catalog, and its details give the reason and the error report", async () => {
    await mountPage(0, {}, {
      catalogs: [catalogStatus({
        status: 'failed',
        failure: { message: 'The catalog repository could not be read: HTTP 404', error_report_id: 'er-___probe___' },
      })],
    })

    expect(status().querySelector('[data-testid="models-catalog-status-label"]')!.textContent).toBe('1 catalog failed')
    status().dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await flushPromises()
    const failure = document.body.querySelector('[data-testid="models-catalog-status-failure-onprem-ai"]')
    expect(failure?.textContent).toContain('HTTP 404')
    expect(failure?.textContent).toContain('er-___probe___')
    expect(document.body.querySelector('[data-testid="models-catalog-status-onprem-ai"]')?.textContent)
      .toContain('Failed, showing the last good state')
  })
})
