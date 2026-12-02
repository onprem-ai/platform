/**
 * The deploy profile overview: the profile's GPU memory, benchmarks, journal and check
 * results, each region filled by its own read, with a spinner until it answered.
 */

import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

// The chart library measures and animates in the browser; under the test DOM it leaves
// timers running past the test. The charts' drawing is not what these tests read.
vi.mock('@unovis/vue', () => ({
  VisXYContainer: { template: '<div data-testid="xy-chart"><slot /></div>' },
  VisSingleContainer: { template: '<div data-testid="donut-chart"><slot /></div>' },
  VisLine: { template: '<div />' },
  VisArea: { props: ['data'], template: '<div data-testid="band" :data-points="JSON.stringify(data)" />' },
  VisScatter: { template: '<div />' },
  VisDonut: { template: '<div />' },
  VisAxis: { template: '<div />' },
  VisCrosshair: { template: '<div />' },
  VisTooltip: { template: '<div />' },
}))
const reads = vi.hoisted(() => ({ detail: vi.fn(), check: vi.fn() }))
vi.mock('@/utils/deployProfileOverview', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/deployProfileOverview')>()),
  fetchDeployProfileDetail: reads.detail,
}))
vi.mock('@/utils/deployProfileChecks', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/deployProfileChecks')>()),
  fetchDeployProfileCheck: reads.check,
}))

import DeployProfileOverview from '@/components/DeployProfileOverview.vue'
import type {
  DeployProfileBenchmark,
  DeployProfileEmbeddingBenchmark,
  DeployProfileDecisionBenchmark,
  DeployProfileOcrBenchmark,
} from '@/utils/deployProfileOverview'

const GIB = 1 << 30

const DETAIL = {
  model_catalog_id: 'builtin',
  deploy_profile_path: 'rtx6k/qwen',
  deploy_profile: {
    model: { capabilities: { max_context_length: 262144 } },
    hardware: { gpu: { product: 'nvidia-rtx-pro-6000-blackwell', count: 1, memory_bytes_per_device: 88 * GIB } },
    runtime: {
      engine: 'vllm',
      engine_memory_booking_bytes_per_device: 84 * GIB,
      measured_gpu_memory_bytes_per_device: { model_weights: 22 * GIB, kv_cache: 58 * GIB, runtime_overhead: 6 * GIB },
      measured_kv_cache_tokens_per_replica: 1671168,
    },
  },
  journal: ['2026-08-15_first_deployment.md', '2026-11-09-gpu-memory.md'],
  licenses: [],
}

const REPORT = {
  deploy_profile_path: 'rtx6k/qwen',
  model_catalog_revision_id: 'a'.repeat(40),
  problems: [
    { rule_id: 'engine.a', severity: 'hint', file: null, line: null, message: 'a hint', next_step: null },
    { rule_id: 'engine.b', severity: 'warning', file: null, line: null, message: 'a warning', next_step: null },
  ],
  passed: [{ rule_id: 'x', title: 'x', reason: null }, { rule_id: 'y', title: 'y', reason: null }],
  not_checked: [],
  error_report_id: null,
}

const BENCHMARK: DeployProfileBenchmark = {
  path: 'benchmarks/2026-11-09-1000Z-llmperfbench.yaml',
  measured_on: '2026-11-09',
  subject: {
    hardware: { gpu: { product: 'nvidia-rtx-pro-6000-blackwell', count: 1 } },
    engine: { image: 'vllm/vllm-openai:v0.27.1' },
    compose_sha256: 'b'.repeat(64),
  },
  run: { load_generator: { image: 'load-generator', version: '5.3.0' } },
  results: [
    {
      workload: 'max-decode/1.0.0',
      stop_reason: 'plateau',
      plateau_concurrency: 4,
      levels: {
        concurrency: [1, 2, 4],
        decode_tokens_per_second: [60, 110, 180],
        decode_tokens_per_second_cv: [0.1, 0.05, 0.02],
        inter_token_latency_seconds_p50: [0.016, 0.018, 0.022],
        time_to_first_token_seconds_p50: [0.1, 0.12, 0.2],
        time_to_first_token_seconds_p95: [0.2, 0.3, 0.5],
      },
    },
  ],
  // As the control plane computes them from the results above (deploy_profile_benchmarks.peak_rates).
  peak_rates: {
    single_user_decode: { tokens_per_second: 62.5, concurrency: 1, workload: 'max-decode/1.0.0' },
    single_user_prefill: null,
    concurrent_decode: { tokens_per_second: 180, concurrency: 4, workload: 'max-decode/1.0.0' },
    concurrent_prefill: null,
  },
}

const EMBEDDING_BENCHMARK: DeployProfileEmbeddingBenchmark = {
  path: 'benchmarks/2026-11-20-1040Z-embedperfbench.yaml',
  measured_on: '2026-11-20T10:40:00Z',
  subject: BENCHMARK.subject,
  run: BENCHMARK.run,
  results: [
    {
      workload: 'embed-text-indexing/1.0.0',
      vector_dimensions: 1024,
      stop_reason: 'plateau',
      plateau_concurrency: 8,
      levels: { concurrency: [1, 8], inputs_per_second: [610, 2390], request_latency_seconds_p50: [0.052, 0.107] },
    },
    {
      workload: 'embed-text-query/1.0.0',
      vector_dimensions: 1024,
      stop_reason: 'plateau',
      plateau_concurrency: 32,
      levels: {
        concurrency: [1, 32],
        inputs_per_second: [88, 1904],
        request_latency_seconds_p50: [0.011, 0.017],
        request_latency_seconds_p95: [0.014, 0.03],
      },
    },
  ],
  // As the control plane computes them (deploy_profile_benchmarks.embedding_peak_figures).
  peak_figures: {
    query_latency: { seconds_p50: 0.011, seconds_p95: 0.014, workload: 'embed-text-query/1.0.0' },
    query_throughput: { inputs_per_second: 1904, concurrency: 32, workload: 'embed-text-query/1.0.0' },
    indexing_throughput: { inputs_per_second: 2390, concurrency: 8, workload: 'embed-text-indexing/1.0.0' },
  },
}

const DECISION_BENCHMARK: DeployProfileDecisionBenchmark = {
  path: 'benchmarks/2026-12-02-0912Z-decisionperfbench.yaml',
  measured_on: '2026-12-02T09:12:00Z',
  subject: BENCHMARK.subject,
  run: BENCHMARK.run,
  results: [
    {
      workload: 'decide-text/1.0.0',
      stop_reason: 'plateau',
      plateau_concurrency: 8,
      levels: {
        concurrency: [1, 8],
        requests: [200, 200],
        decisions_correct: [181, 180],
        decisions_per_second: [11.9, 17.04],
        seconds_per_decision_p50: [0.083, 0.34],
        seconds_per_decision_p95: [0.09, 0.41],
      },
      full_pass: {
        concurrency: 8,
        requests: 7516,
        requests_failed: 0,
        decisions_per_second: 16.2,
        accuracy: { score: 0.8421, expected_calibration_error: 0.021, groups: [{ name: 'aegis2', cases: 500, score: 0.8 }] },
      },
    },
  ],
  // As the control plane computes them (deploy_profile_benchmarks.decision_peak_figures).
  peak_figures: {
    single_decision: { seconds_p50: 0.083, workload: 'decide-text/1.0.0' },
    peak_throughput: { decisions_per_second: 17.04, concurrency: 8, workload: 'decide-text/1.0.0' },
    accuracy: { score: 0.8421, workload: 'decide-text/1.0.0' },
  },
}

const OCR_BENCHMARK: DeployProfileOcrBenchmark = {
  path: 'benchmarks/2026-11-20-1100Z-ocrperfbench.yaml',
  measured_on: '2026-11-20T11:00:00Z',
  subject: BENCHMARK.subject,
  run: BENCHMARK.run,
  results: [
    {
      workload: 'ocr-pages/1.0.0',
      stop_reason: 'plateau',
      plateau_concurrency: 128,
      levels: {
        concurrency: [1, 128],
        pages_per_minute: [11.2, 452],
        seconds_per_page_p50: [5.1, 16.2],
        seconds_per_page_p95: [7.0, 24.6],
      },
    },
  ],
  // As the control plane computes them (deploy_profile_benchmarks.ocr_peak_figures).
  peak_figures: {
    single_page: { seconds_p50: 5.1, workload: 'ocr-pages/1.0.0' },
    peak_throughput: { pages_per_minute: 452, concurrency: 128, workload: 'ocr-pages/1.0.0' },
    accuracy: null,
  },
}

function mountOverview(props: Partial<InstanceType<typeof DeployProfileOverview>['$props']> = {}) {
  return mount(DeployProfileOverview, {
    props: {
      modelCatalogId: 'builtin',
      deployProfilePath: 'rtx6k/qwen',
      benchmarks: [BENCHMARK],
      benchmarksFailure: null,
      shownBenchmarkPath: BENCHMARK.path,
      ...props,
    },
    global: { stubs: { InfoHint: { template: '<span />' } } },
  })
}

afterEach(() => {
  reads.detail.mockReset()
  reads.check.mockReset()
})

describe('the deploy profile overview', () => {
  it('shows a spinner in each region until its read answered, never a value', async () => {
    reads.detail.mockReturnValue(new Promise(() => {}))
    reads.check.mockReturnValue(new Promise(() => {}))
    const wrapper = mountOverview({ benchmarks: null })
    await flushPromises()

    expect(wrapper.find('[data-testid="overview-gpu-memory-loading"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="overview-performance-loading"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="overview-fact-journal"]').text()).not.toMatch(/\d/)
    expect(wrapper.get('[data-testid="overview-fact-passed"]').text()).not.toMatch(/\d/)
  })

  it('counts the journal entries and what the checker found', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    expect(reads.detail).toHaveBeenCalledWith('builtin', 'rtx6k/qwen')
    expect(reads.check).toHaveBeenCalledWith('builtin', 'rtx6k/qwen')
    expect(wrapper.get('[data-testid="overview-fact-journal"]').text()).toContain('2')
    expect(wrapper.get('[data-testid="overview-fact-passed"]').text()).toContain('2')
    expect(wrapper.get('[data-testid="overview-fact-errors"]').text()).toContain('0')
    expect(wrapper.get('[data-testid="overview-fact-warnings"]').text()).toContain('1')
    expect(wrapper.get('[data-testid="overview-fact-hints"]').text()).toContain('1')

    await wrapper.get('[data-testid="overview-fact-journal"] button').trigger('click')
    expect(wrapper.emitted('open-journal')).toEqual([['journal/2026-11-09-gpu-memory.md']])
    await wrapper.get('[data-testid="overview-fact-warnings"] button').trigger('click')
    expect(wrapper.emitted('open-check')).toHaveLength(1)
  })

  it('breaks the GPU memory into its measured parts and the headroom of the booking', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    const parts = wrapper.get('[data-testid="overview-gpu-memory-parts"]').text()
    expect(parts).toContain('Model weights')
    expect(parts).toContain('KV cache')
    expect(parts).toContain('Runtime overhead')
    expect(parts).not.toContain('Drafters')
    // 88 GiB booked, 86 GiB measured at the peak.
    expect(parts).toMatch(/Headroom\s*2\.0 GiB/)
    // Largest first: KV cache 58, model weights 22, runtime overhead 6, headroom 2 GiB.
    const labels = wrapper.findAll('[data-testid="overview-gpu-memory-parts"] li').map((item) => item.findAll('span')[1].text())
    expect(labels).toEqual(['KV cache', 'Model weights', 'Runtime overhead', 'Headroom'])
    const bookings = wrapper.get('[data-testid="overview-gpu-memory-bookings"]').text()
    expect(bookings).toContain('88 GiB')
    expect(bookings).toContain('84 GiB')
    expect(bookings).toContain('86 GiB')
    expect(bookings).toContain((1671168).toLocaleString())
    // 1671168 KV cache tokens hold 6.4 requests of the full 256K context.
    expect(bookings).toMatch(/Max-context requests\s*6\.4/)
    expect(wrapper.get('[data-testid="overview-capacity-context"]').text()).toContain('256K')
  })

  it('says the memory was not measured when the profile has no measurement', async () => {
    reads.detail.mockResolvedValue({
      ...DETAIL,
      deploy_profile: { ...DETAIL.deploy_profile, runtime: { engine: 'vllm' } },
    })
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    expect(wrapper.get('[data-testid="overview-gpu-memory-parts"]').text()).toContain('Not measured yet')
    expect(wrapper.get('[data-testid="overview-gpu-memory-bookings"]').text()).toContain('N/A')
  })

  it('states the monthly throughput and the sessions the KV cache holds', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    // 180 tokens/s at 4 concurrent requests, for 30 days: 466,560,000 tokens.
    const decode = wrapper.get('[data-testid="overview-capacity-decode-month"]').text()
    expect(decode).toContain('467M tokens')
    expect(decode).toContain('180 tokens/s at 4 concurrent requests')
    expect(decode).toContain('(max-decode)')
    // No workload measured prefill: the absence marker, with why.
    const prefill = wrapper.get('[data-testid="overview-capacity-prefill-month"]').text()
    expect(prefill).toContain('N/A')
    expect(prefill).toContain('No workload of the selected benchmark measured it')
    // 1,671,168 KV cache tokens: 17 sessions of 96K, 51 of 32K.
    expect(wrapper.get('[data-testid="overview-capacity-agentic-sessions"]').text()).toContain('17 sessions')
    expect(wrapper.get('[data-testid="overview-capacity-office-sessions"]').text()).toContain('51 sessions')
  })

  it('lists mixed-load first in the legend, and a click shows only that workload until clicked again', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const mixed = {
      workload: 'mixed-load/1.0.0',
      stop_reason: 'plateau',
      plateau_concurrency: 2,
      levels: { concurrency: [1, 2], decode_tokens_per_second: [50, 90] },
    }
    const wrapper = mountOverview({ benchmarks: [{ ...BENCHMARK, results: [...BENCHMARK.results, mixed] }] })
    await flushPromises()

    const legend = wrapper.findAll('[data-testid="overview-workloads"] button')
    expect(legend.map((item) => item.attributes('data-testid'))).toEqual([
      'overview-workload-mixed-load',
      'overview-workload-max-decode',
    ])

    const decode = wrapper.get('[data-testid="overview-workload-max-decode"]')
    await decode.trigger('mouseenter')
    expect(wrapper.get('[data-testid="overview-workload-mixed-load"]').classes()).toContain('opacity-50')
    expect(decode.classes()).not.toContain('opacity-50')

    await decode.trigger('click')
    expect(decode.attributes('aria-pressed')).toBe('true')
    await decode.trigger('mouseleave')
    await wrapper.get('[data-testid="overview-workloads"]').trigger('mouseleave')
    // Hidden, the other workload stays in the legend, faded, to be clicked.
    expect(wrapper.get('[data-testid="overview-workload-mixed-load"]').classes()).toContain('opacity-50')

    await decode.trigger('click')
    expect(decode.attributes('aria-pressed')).toBe('false')
    expect(wrapper.get('[data-testid="overview-workload-mixed-load"]').classes()).not.toContain('opacity-50')
  })

  it('draws the four performance charts for the selected benchmark', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    expect(wrapper.get('[data-testid="overview-benchmark-subject"]').text()).toContain('vllm/vllm-openai:v0.27.1')
    expect(wrapper.get('[data-testid="overview-workloads"]').text()).toContain('plateau at 4')
    for (const key of ['decode', 'decode-per-request', 'prefill', 'ttft']) {
      expect(wrapper.find(`[data-testid="overview-chart-${key}"]`).exists()).toBe(true)
    }
    // The decode band is one standard deviation around the mean: 60 tokens/s with a
    // coefficient of variation of 0.1 spans 54 to 66.
    const decodeBand = JSON.parse(wrapper.get('[data-testid="overview-chart-decode"] [data-testid="band"]').attributes('data-points')!)
    expect(decodeBand[0].concurrency).toBe(1)
    expect(decodeBand[0].low).toBeCloseTo(54)
    expect(decodeBand[0].high).toBeCloseTo(66)
    // Time to first token spans p50 to p95; prefill has no spread, so no band.
    const ttftBand = JSON.parse(wrapper.get('[data-testid="overview-chart-ttft"] [data-testid="band"]').attributes('data-points')!)
    expect(ttftBand[2]).toEqual({ concurrency: 4, low: 0.2, high: 0.5 })
    expect(wrapper.find('[data-testid="overview-chart-prefill"] [data-testid="band"]').exists()).toBe(false)
  })

  it('states the rates of one request alone and of all requests together', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    // max-decode: inter-token latency p50 of 0.016 s at concurrency 1 is 62.5 tokens/s, shown as 63.
    const singleDecode = wrapper.get('[data-testid="overview-capacity-single-user-decode"]').text()
    expect(singleDecode).toContain('63 tokens/s')
    expect(singleDecode).toContain('One request alone (max-decode)')
    // Its peak: 180 tokens/s at 4 concurrent requests.
    const concurrentDecode = wrapper.get('[data-testid="overview-capacity-concurrent-decode"]').text()
    expect(concurrentDecode).toContain('180 tokens/s')
    expect(concurrentDecode).toContain('At 4 concurrent requests (max-decode)')
    // No workload measured prefill: the absence marker, with why.
    for (const key of ['single-user-prefill', 'concurrent-prefill']) {
      const tile = wrapper.get(`[data-testid="overview-capacity-${key}"]`).text()
      expect(tile).toContain('N/A')
      expect(tile).toContain('No workload of the selected benchmark measured it')
    }
  })

  it('shows the peak rates the control plane computed, each with its workload', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    // The page computes nothing: it shows what the control plane answered, so the model
    // card and this page show the same figures.
    const benchmark = {
      ...BENCHMARK,
      peak_rates: {
        single_user_decode: { tokens_per_second: 490, concurrency: 1, workload: 'mixed-load/1.0.0' },
        single_user_prefill: { tokens_per_second: 9000, concurrency: 1, workload: 'mixed-load/1.0.0' },
        concurrent_decode: { tokens_per_second: 180, concurrency: 4, workload: 'max-decode/1.0.0' },
        concurrent_prefill: { tokens_per_second: 40000, concurrency: 8, workload: 'max-prefill/1.0.0' },
      },
    }
    const wrapper = mountOverview({ benchmarks: [benchmark] })
    await flushPromises()

    const tile = (key: string) => wrapper.get(`[data-testid="overview-capacity-${key}"]`).text()
    expect(tile('single-user-decode')).toContain('490 tokens/s')
    expect(tile('single-user-decode')).toContain('(mixed-load)')
    expect(tile('concurrent-decode')).toContain('At 4 concurrent requests (max-decode)')
    expect(tile('single-user-prefill')).toContain('(mixed-load)')
    expect(tile('concurrent-prefill')).toContain('At 8 concurrent requests (max-prefill)')
    expect(tile('prefill-month')).toContain('(max-prefill)')
    expect(tile('decode-month')).toContain('(max-decode)')
  })

  it('draws the max context and the rates above the charts: decode alone and together, then prefill', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    const rates = wrapper.get('[data-testid="overview-rates"]')
    expect(rates.findAll('[data-testid^="overview-capacity-"]').map((tile) => tile.attributes('data-testid'))).toEqual([
      'overview-capacity-context',
      'overview-capacity-single-user-decode',
      'overview-capacity-concurrent-decode',
      'overview-capacity-single-user-prefill',
      'overview-capacity-concurrent-prefill',
    ])
    const html = wrapper.html()
    expect(html.indexOf('data-testid="overview-rates"')).toBeLessThan(html.indexOf('data-testid="overview-performance"'))
    // The checker's facts come last, below the capacity tiles.
    expect(html.indexOf('data-testid="overview-capacity"')).toBeLessThan(html.indexOf('data-testid="overview-fact-passed"'))
  })

  it('shows a spinner in the rate tiles until the benchmarks answered', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({ benchmarks: null })
    await flushPromises()

    for (const key of ['single-user-decode', 'single-user-prefill', 'concurrent-decode', 'concurrent-prefill']) {
      const tile = wrapper.get(`[data-testid="overview-capacity-${key}"]`)
      expect(tile.find('svg.animate-spin').exists()).toBe(true)
      expect(tile.text()).not.toContain('N/A')
    }
  })

  it('names the shown benchmark by when it ran and its GPU', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({ benchmarks: [{ ...BENCHMARK, measured_on: '2026-11-09T10:00:00Z' }] })
    await flushPromises()

    const select = wrapper.get('[data-testid="overview-benchmark-select"]')
    expect(select.text()).toContain('2026-11-09 10:00 UTC · nvidia-rtx-pro-6000-blackwell')
    // One benchmark: nothing to choose.
    expect(select.attributes('disabled')).toBeDefined()
  })

  it('shows the absence marker when the profile has no benchmark', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({ benchmarks: [], shownBenchmarkPath: null })
    await flushPromises()

    expect(wrapper.get('[data-testid="overview-no-benchmark"]').text()).toContain('N/A')
    expect(wrapper.get('[data-testid="overview-benchmark-select"]').attributes('disabled')).toBeDefined()
  })

  it('shows the control plane reason when the check could not run', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockRejectedValue(new Error('The catalog is still importing; retry in a minute'))
    const wrapper = mountOverview()
    await flushPromises()

    expect(wrapper.get('[data-testid="overview-fact-passed"]').text()).toContain('Could not be read')
    expect(wrapper.get('[data-testid="overview-check-error"]').text()).toContain('retry in a minute')
  })

  it('opens each performance chart in a large view and closes it again', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    expect(document.body.querySelector('[data-testid="overview-large-view"]')).toBeNull()
    await wrapper.get('[data-testid="overview-large-view-ttft"]').trigger('click')
    await flushPromises()

    const dialog = document.body.querySelector('[data-testid="overview-large-view"]')
    expect(dialog?.textContent).toContain('Time to first token')
    expect(dialog?.textContent).toContain('vllm/vllm-openai:v0.27.1')
    // The same chart, with its bands, and the workload legend to filter it.
    expect(dialog?.querySelector('[data-testid="overview-large-chart-ttft"] [data-testid="band"]')).not.toBeNull()
    expect(dialog?.querySelector('[data-testid="overview-large-workload-max-decode"]')).not.toBeNull()

    ;(document.body.querySelector('[data-testid="overview-large-view-close"]') as HTMLElement).click()
    await flushPromises()
    expect(document.body.querySelector('[data-testid="overview-large-view"]')).toBeNull()
    wrapper.unmount()
  })

  it('opens the GPU memory chart in a large view once the profile was read', async () => {
    let answer: (value: typeof DETAIL) => void = () => {}
    reads.detail.mockReturnValue(new Promise((resolve) => { answer = resolve }))
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview()
    await flushPromises()

    // Until the profile answered there is nothing to enlarge: drawn, disabled, with the reason.
    const button = wrapper.get('[data-testid="overview-large-view-gpu-memory"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.attributes('title')).toContain('Waiting')

    answer(DETAIL)
    await flushPromises()
    expect(button.attributes('disabled')).toBeUndefined()
    await button.trigger('click')
    await flushPromises()

    const parts = document.body.querySelector('[data-testid="overview-large-gpu-memory-parts"]')
    expect(parts?.textContent).toContain('KV cache')
    wrapper.unmount()
  })

  it("shows an embedding model's query latency, query and indexing throughput, never tokens per second", async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({
      embeddingModel: true,
      embeddingBenchmarks: [EMBEDDING_BENCHMARK],
      shownEmbeddingBenchmarkPath: EMBEDDING_BENCHMARK.path,
    })
    await flushPromises()

    const tile = (key: string) => wrapper.get(`[data-testid="overview-capacity-${key}"]`).text()
    expect(tile('query-latency')).toContain('11 ms')
    expect(tile('query-latency')).toContain('p95 14 ms')
    expect(tile('query-throughput')).toContain('1.9k /s')
    expect(tile('query-throughput')).toContain('At 32 concurrent requests')
    expect(tile('indexing-throughput')).toContain('2.4k chunks/s')
    expect(tile('indexing-month')).toContain('chunks')
    expect(wrapper.find('[data-testid="overview-capacity-single-user-decode"]').exists()).toBe(false)
    for (const key of ['inputs', 'request-latency']) {
      expect(wrapper.find(`[data-testid="overview-chart-${key}"]`).exists()).toBe(true)
    }
    expect(wrapper.find('[data-testid="overview-chart-decode"]').exists()).toBe(false)
    // The query a user waits on is listed first.
    expect(wrapper.findAll('[data-testid="overview-workloads"] button').map((item) => item.attributes('data-testid'))).toEqual([
      'overview-workload-embed-text-query',
      'overview-workload-embed-text-indexing',
    ])
  })

  it("marks an embedding model's figure absent with its reason when its workload was not measured", async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({
      embeddingModel: true,
      embeddingBenchmarks: [{ ...EMBEDDING_BENCHMARK, peak_figures: { ...EMBEDDING_BENCHMARK.peak_figures, indexing_throughput: null } }],
      shownEmbeddingBenchmarkPath: EMBEDDING_BENCHMARK.path,
    })
    await flushPromises()

    const indexing = wrapper.get('[data-testid="overview-capacity-indexing-throughput"]').text()
    expect(indexing).toContain('N/A')
    expect(indexing).toContain('No workload of the selected benchmark measured it')
  })

  it('keeps OCR and decision files out of the performance view: its selector lists the text generation benchmarks only', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({
      ocrBenchmarks: [OCR_BENCHMARK],
      shownOcrBenchmarkPath: OCR_BENCHMARK.path,
      decisionBenchmarks: [DECISION_BENCHMARK],
      shownDecisionBenchmarkPath: DECISION_BENCHMARK.path,
    })
    await flushPromises()

    // One text generation benchmark: nothing to choose, and its charts are drawn.
    expect(wrapper.get('[data-testid="overview-benchmark-select"]').attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="overview-chart-decode"]').exists()).toBe(true)
    for (const key of ['pages', 'seconds-per-page', 'decisions', 'seconds-per-decision', 'decisions-correct']) {
      expect(wrapper.find(`[data-testid="overview-chart-${key}"]`).exists()).toBe(false)
    }
    expect(wrapper.find('[data-testid="overview-capacity-single-page"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="overview-capacity-single-decision"]').exists()).toBe(false)
  })

  it('says where the OCR and decision files are when the profile has no text generation benchmark', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({
      benchmarks: [],
      shownBenchmarkPath: null,
      ocrBenchmarks: [OCR_BENCHMARK],
      shownOcrBenchmarkPath: OCR_BENCHMARK.path,
    })
    await flushPromises()

    expect(wrapper.get('[data-testid="overview-no-benchmark"]').text()).toContain('OCR and decision benchmark files show in their own sections')
    expect(wrapper.get('[data-testid="ocr-benchmarks-figures"]').text()).toContain('5.1 s')
  })

  it("draws an OCR file's curves over concurrency in its section's dialog, with the performance view's charts", async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const attached = mount(DeployProfileOverview, {
      props: {
        modelCatalogId: 'builtin', deployProfilePath: 'rtx6k/qwen', benchmarks: [BENCHMARK], benchmarksFailure: null,
        shownBenchmarkPath: BENCHMARK.path, ocrBenchmarks: [OCR_BENCHMARK], shownOcrBenchmarkPath: OCR_BENCHMARK.path,
      },
      global: { stubs: { InfoHint: { template: '<span />' } } },
      attachTo: document.body,
    })
    await flushPromises()
    await attached.get('[data-testid="ocr-benchmarks-details"]').trigger('click')
    await flushPromises()

    const curves = document.body.querySelector('[data-testid="ocr-benchmarks-curves"]')
    expect(curves).not.toBeNull()
    for (const key of ['pages', 'seconds-per-page']) {
      expect(curves?.querySelector(`[data-testid="ocr-benchmarks-curves-chart-${key}"] [data-testid="xy-chart"]`)).not.toBeNull()
    }
    expect(curves?.querySelector('[data-testid="ocr-benchmarks-curves-workload-ocr-pages"]')).not.toBeNull()
    attached.unmount()
  })

  it("draws a decision file's curves, the correct answers included, in its section's dialog", async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const attached = mount(DeployProfileOverview, {
      props: {
        modelCatalogId: 'builtin', deployProfilePath: 'rtx6k/qwen', benchmarks: [BENCHMARK], benchmarksFailure: null,
        shownBenchmarkPath: BENCHMARK.path, decisionBenchmarks: [DECISION_BENCHMARK], shownDecisionBenchmarkPath: DECISION_BENCHMARK.path,
      },
      global: { stubs: { InfoHint: { template: '<span />' } } },
      attachTo: document.body,
    })
    await flushPromises()
    await attached.get('[data-testid="decisions-benchmarks-details"]').trigger('click')
    await flushPromises()

    const curves = document.body.querySelector('[data-testid="decisions-benchmarks-curves"]')
    for (const key of ['decisions', 'seconds-per-decision', 'decisions-correct']) {
      expect(curves?.querySelector(`[data-testid="decisions-benchmarks-curves-chart-${key}"]`)).not.toBeNull()
    }
    attached.unmount()
  })

  it("marks a decision file's accuracy absent in its section when it made no full pass", async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({
      decisionBenchmarks: [{ ...DECISION_BENCHMARK, peak_figures: { ...DECISION_BENCHMARK.peak_figures, accuracy: null } }],
      shownDecisionBenchmarkPath: DECISION_BENCHMARK.path,
    })
    await flushPromises()

    expect(wrapper.get('[data-testid="decisions-benchmarks-figures"]').text()).toContain('N/A')
  })

  it('draws a section per benchmark kind only when the profile has a file of that kind', async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const without = mountOverview()
    await flushPromises()
    expect(without.find('[data-testid="ocr-benchmarks"]').exists()).toBe(false)
    expect(without.find('[data-testid="decisions-benchmarks"]').exists()).toBe(false)

    const withFiles = mountOverview({
      ocrBenchmarks: [OCR_BENCHMARK],
      shownOcrBenchmarkPath: OCR_BENCHMARK.path,
      decisionBenchmarks: [DECISION_BENCHMARK],
      shownDecisionBenchmarkPath: DECISION_BENCHMARK.path,
    })
    await flushPromises()
    expect(withFiles.get('[data-testid="ocr-benchmarks"] h2').text()).toBe('OCR')
    expect(withFiles.get('[data-testid="decisions-benchmarks"] h2').text()).toBe('Decisions')
  })

  it("shows a spinner in an embedding model's tiles until the listing answered", async () => {
    reads.detail.mockResolvedValue(DETAIL)
    reads.check.mockResolvedValue(REPORT)
    const wrapper = mountOverview({ embeddingModel: true, embeddingBenchmarks: null, benchmarks: null })
    await flushPromises()

    const tile = wrapper.get('[data-testid="overview-capacity-query-latency"]')
    expect(tile.find('svg.animate-spin').exists()).toBe(true)
    expect(tile.text()).not.toContain('N/A')
  })
})
