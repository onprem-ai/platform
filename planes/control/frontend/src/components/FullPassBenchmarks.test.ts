/**
 * The OCR and decision sections of a deploy profile: the control plane's peak figures
 * in a line, one line per workload's full pass, the accuracy by group as a radar (with
 * its table for screen readers), and the dialog with every level and group.
 */

import { describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

import FullPassBenchmarks from '@/components/FullPassBenchmarks.vue'
import type { DeployProfileDecisionBenchmark, DeployProfileOcrBenchmark } from '@/utils/deployProfileOverview'
import { benchmarkFileEntry, benchmarkFilesFake } from '@/testing/deployProfileBenchmarkFilesFake'

const SUBJECT = {
  hardware: { gpu: { product: 'nvidia-rtx-pro-6000-blackwell', count: 1 } },
  engine: { image: 'vllm/vllm-openai:v0.27.1' },
  compose_sha256: 'b'.repeat(64),
}
const RUN = { load_generator: { image: 'load-generator', version: '5.3.0' } }

const DECISIONS: DeployProfileDecisionBenchmark = {
  path: 'benchmarks/2026-12-02-0912Z-decisionperfbench.yaml',
  measured_on: '2026-12-02T09:12:00Z',
  subject: SUBJECT,
  run: RUN,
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
        requests_failed: 2,
        decisions_per_second: 16.2,
        accuracy: {
          score: 0.8421,
          expected_calibration_error: 0.021,
          groups: [
            { name: 'aegis2', cases: 500, score: 0.8 },
            { name: 'boolq', cases: 3270, score: 0.9 },
            { name: 'toxic', cases: 1000, score: 0.7 },
          ],
        },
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

const OCR: DeployProfileOcrBenchmark = {
  path: 'benchmarks/2026-11-20-1100Z-ocrperfbench.yaml',
  measured_on: '2026-11-20T11:00:00Z',
  subject: SUBJECT,
  run: RUN,
  results: [
    {
      workload: 'ocr-pages/1.0.0',
      stop_reason: 'plateau',
      plateau_concurrency: 128,
      levels: { concurrency: [1, 128], pages_per_minute: [11.2, 452], seconds_per_page_p50: [5.1, 16.2] },
    },
  ],
  // As the control plane computes them (deploy_profile_benchmarks.ocr_peak_figures).
  peak_figures: {
    single_page: { seconds_p50: 5.1, workload: 'ocr-pages/1.0.0' },
    peak_throughput: { pages_per_minute: 452, concurrency: 128, workload: 'ocr-pages/1.0.0' },
    accuracy: null,
  },
}

function decisionProps() {
  return {
    kind: 'decisions' as const,
    entries: [benchmarkFileEntry('decision', DECISIONS)],
    shownPath: DECISIONS.path,
    benchmarkFiles: benchmarkFilesFake({ decision: [DECISIONS] }),
  }
}

function ocrProps() {
  return {
    kind: 'ocr' as const,
    entries: [benchmarkFileEntry('ocr', OCR)],
    shownPath: OCR.path,
    benchmarkFiles: benchmarkFilesFake({ ocr: [OCR] }),
  }
}

describe('FullPassBenchmarks', () => {
  it("shows the control plane's decision figures and each workload's full pass in a line", () => {
    const wrapper = mount(FullPassBenchmarks, { props: decisionProps() })
    expect(wrapper.get('h2').text()).toBe('Decisions')
    const figures = wrapper.get('[data-testid="decisions-benchmarks-figures"]').text()
    expect(figures).toContain('83 ms')
    expect(figures).toContain('17 at 8 concurrent')
    expect(figures).toContain('84.2%')
    const workloads = wrapper.get('[data-testid="decisions-benchmarks-workloads"]').text()
    expect(workloads).toContain('decide-text/1.0.0')
    expect(workloads).toContain('over 7516 cases, 2 failed, at 8 concurrent')
  })

  it('draws one radar point per accuracy group with its count, and the same in a table', () => {
    const wrapper = mount(FullPassBenchmarks, { props: decisionProps() })
    const radar = wrapper.get('[data-testid="decisions-benchmarks-radar"]')
    expect(radar.findAll('circle')).toHaveLength(3)
    expect(radar.findAll('svg text').map((label) => label.text())).toEqual(['aegis2 n=500', 'boolq n=3270', 'toxic n=1000'])
    expect(radar.findAll('table tbody tr').map((row) => row.text())).toEqual(['aegis2n=50080 %', 'boolqn=327090 %', 'toxicn=100070 %'])
  })

  it('marks the accuracy absent for an OCR file whose workload makes no full pass', () => {
    const wrapper = mount(FullPassBenchmarks, { props: ocrProps() })
    expect(wrapper.get('h2').text()).toBe('OCR')
    const figures = wrapper.get('[data-testid="ocr-benchmarks-figures"]').text()
    expect(figures).toContain('5.1 s')
    expect(figures).toContain('452 at 128 concurrent')
    expect(figures).toContain('N/A')
    expect(wrapper.find('[data-testid="ocr-benchmarks-radar"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="ocr-benchmarks-no-accuracy"]').text()).toContain('N/A')
    expect(wrapper.get('[data-testid="ocr-benchmarks-workloads"]').text()).toContain('No full pass')
    // One file: nothing to choose.
    expect(wrapper.get('[data-testid="ocr-benchmarks-select"]').attributes('disabled')).toBeDefined()
  })

  it('opens the details with the full pass, the groups and every level', async () => {
    const wrapper = mount(FullPassBenchmarks, {
      props: decisionProps(),
      attachTo: document.body,
    })
    await wrapper.get('[data-testid="decisions-benchmarks-details"]').trigger('click')
    await flushPromises()
    const dialog = document.body.querySelector('[data-testid="decisions-benchmarks-dialog"]')
    expect(dialog).not.toBeNull()
    const text = dialog?.textContent ?? ''
    expect(text).toContain('7516 (2 failed)')
    expect(text).toContain('0.021')
    expect(text).toContain('boolq')
    expect(text).toContain('410 ms')
    wrapper.unmount()
  })

  it('reads the selected file and shows a spinner until it answered', () => {
    const benchmarkFiles = benchmarkFilesFake({})
    const wrapper = mount(FullPassBenchmarks, { props: { ...decisionProps(), benchmarkFiles } })
    expect(benchmarkFiles.requested).toEqual([`decision:${DECISIONS.path}`])
    expect(wrapper.find('[data-testid="decisions-benchmarks-loading"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="decisions-benchmarks-figures"]').exists()).toBe(false)
  })

  it("shows the control plane's reason when the selected file could not be read", () => {
    const benchmarkFiles = benchmarkFilesFake({}, {
      [DECISIONS.path]: { message: 'The benchmark file could not be read: HTTP 404', errorReportId: 'er-1' },
    })
    const wrapper = mount(FullPassBenchmarks, { props: { ...decisionProps(), benchmarkFiles }, global: { stubs: { RouterLink: true } } })
    const error = wrapper.get('[data-testid="decisions-benchmarks-error"]').text()
    expect(error).toContain('HTTP 404')
    expect(error).toContain('er-1')
  })
})
