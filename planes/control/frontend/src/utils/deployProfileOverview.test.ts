import { describe, expect, it } from 'vitest'
import { formatMeasuredOn, isDecisionBenchmark, isOcrBenchmark } from './deployProfileOverview'

describe("a benchmark's measured_on, as a reader sees it", () => {
  it('shows a UTC time to the minute, marked UTC', () => {
    expect(formatMeasuredOn('2026-11-08T10:00:59Z')).toBe('2026-11-08 10:00 UTC')
  })

  it('shows a day as it is: a file written before the time was recorded', () => {
    expect(formatMeasuredOn('2026-11-08')).toBe('2026-11-08')
  })
})

describe('which listed benchmark is an OCR benchmark', () => {
  const envelope = {
    path: 'benchmarks/x.yaml',
    measured_on: '2026-11-20',
    subject: {
      hardware: { gpu: { product: 'nvidia-h200-nvl', count: 1 } },
      engine: { image: 'vllm/vllm-openai:v0.28.0' },
      compose_sha256: '0'.repeat(64),
    },
    run: { load_generator: { image: 'load-generator' } },
  }

  it('is the one whose figures are pages', () => {
    expect(isOcrBenchmark({ ...envelope, results: [], peak_figures: { single_page: null, peak_throughput: null, accuracy: null } })).toBe(true)
    // A decision benchmark's figures are decisions: it is its own kind.
    const decisions = { ...envelope, results: [], peak_figures: { single_decision: null, peak_throughput: null, accuracy: null } }
    expect(isOcrBenchmark(decisions)).toBe(false)
    expect(isDecisionBenchmark(decisions)).toBe(true)
    expect(isDecisionBenchmark({ ...envelope, results: [], peak_figures: { single_page: null, peak_throughput: null, accuracy: null } })).toBe(false)
    expect(isOcrBenchmark({
      ...envelope,
      results: [],
      peak_figures: { query_latency: null, query_throughput: null, indexing_throughput: null },
    })).toBe(false)
    expect(isOcrBenchmark({
      ...envelope,
      results: [],
      peak_rates: { single_user_decode: null, concurrent_decode: null, single_user_prefill: null, concurrent_prefill: null },
    })).toBe(false)
  })
})
