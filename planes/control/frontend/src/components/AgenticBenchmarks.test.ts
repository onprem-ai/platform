/**
 * The agentic benchmarks of a deploy profile: one block per suite with each benchmark's
 * pass rate and cost per solved task, the radar of pass rates by task group (with its
 * table for screen readers), and the details dialog with every task.
 */

import { describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

import AgenticBenchmarks from '@/components/AgenticBenchmarks.vue'
import type {
  AgenticBenchmarkResult,
  AgenticBenchmarkTask,
  AgenticMeasureFigures,
  AgenticResultFigures,
  AgenticTaskGroupFigures,
  DeployProfileAgenticBenchmark,
  ShownAgenticResult,
} from '@/utils/deployProfileOverview'
import { benchmarkFilesFake } from '@/testing/deployProfileBenchmarkFilesFake'

const PATH = 'benchmarks/2026-11-27-2122Z-agentbench-coding.yaml'

function task(name: string, group: string | null, outcome: AgenticBenchmarkTask['outcome']): AgenticBenchmarkTask {
  return {
    task: name, group, attempt: 1, harness_retries: 0, outcome,
    started_at: '2026-11-27T21:22:56Z', finished_at: '2026-11-27T21:30:00Z', agent_seconds: 120,
    model_calls: 10, input_tokens: 100_000, cached_input_tokens: null, output_tokens: 5_000, reasoning_tokens: null,
  }
}

function result(benchmark: string, tasks: AgenticBenchmarkTask[], deviation = false): AgenticBenchmarkResult {
  return {
    benchmark,
    harness: { name: 'harness', version: '1.0.0', agent_timeout_seconds: 1800, max_model_calls: null },
    dataset: { name: 'dataset', revision: 'abc1234' },
    tasks_total: tasks.length,
    attempts_per_task: 1,
    duration: { started_at: '2026-11-27T21:22:56Z', finished_at: '2026-11-27T22:22:56Z' },
    grouped_by: 'language',
    settings_deviation: deviation
      ? { temperature: 0, top_p: null, reasoning_effort: null, reason: 'the harness sent its own defaults' }
      : null,
    tasks,
  }
}

const ABSENT: AgenticMeasureFigures = { per_task: null, tasks_counted: 0, passed_counted: 0, total: null, total_per_passed: null }

/** A benchmark's figures as the control plane computes them from its task lines. */
/** A group as the control plane computes it, from its passed attempts and tasks. */
function group(benchmark: string, displayName: string, name: string, passed: number, tasks: number): AgenticTaskGroupFigures {
  return {
    benchmark, display_name: displayName, group: name, label: `${displayName}: ${name}`, task_groups: [name],
    tasks_total: tasks, passed, pass_rate: passed / tasks,
  }
}

function figuresOf(
  benchmark: string, displayName: string, taskLines: number, passed: number, groupedBy: string,
  groups: AgenticTaskGroupFigures[], radar: boolean,
): AgenticResultFigures {
  const all = (perTask: number, perPassed: number, counted = taskLines): AgenticMeasureFigures => ({
    per_task: perTask, tasks_counted: counted, passed_counted: passed, total: perTask * counted, total_per_passed: perPassed,
  })
  return {
    benchmark, display_name: displayName, tasks_total: taskLines, attempts_per_task: 1,
    task_lines_expected: taskLines, task_lines: taskLines, attempts_without_line: 0,
    passed, pass_rate: passed / taskLines,
    outcomes: {
      passed, wrong_answer: taskLines - passed, timeout: 0, context_exceeded: 0,
      tool_call_parse_error: 0, compile_error: 0, harness_error: 0,
    },
    efficiency: {
      input_tokens: all(100_000, 200_000),
      cached_input_tokens: ABSENT,
      output_tokens: all(5_000, 10_000),
      reasoning_tokens: ABSENT,
      // One task line without its model calls: the mean is over the others.
      model_calls: all(10, 40, taskLines - 1),
      agent_seconds: all(120, 240),
      engine_queue_seconds: ABSENT,
      trial_seconds: all(300, 600),
    },
    wall_seconds: 3600,
    grouped_by: groupedBy,
    groups,
    tasks_without_group: 0,
    radar_axes: radar ? groups : [],
  }
}

function benchmark(): DeployProfileAgenticBenchmark {
  const aider = [task('polyglot_python_a', 'python', 'passed'), task('polyglot_python_b', 'python', 'wrong_answer'),
    task('polyglot_go_a', 'go', 'passed'), task('polyglot_rust_a', 'rust', 'passed')]
  const swe = [task('django__django-1', 'django', 'passed'), task('sphinx-doc__sphinx-1', 'sphinx-doc', 'wrong_answer')]
  const SWE = 'SWE-bench Verified Mini'
  const AIDER = 'Aider Polyglot (pass@1)'

  return {
    path: PATH,
    measured_on: '2026-11-27T21:22:56Z',
    suite: 'coding',
    model: { routing_model_id: 'test-model', deploy_profile_path: 'rtx6k/test-model' },
    subject: { hardware: { gpu: { product: 'nvidia-rtx-pro-6000-blackwell', count: 2 } }, engine: { image: 'engine:1' }, compose_sha256: 'a'.repeat(64) },
    run: {
      settings: { temperature: 1, top_p: 0.95, reasoning_effort: 'high' },
      concurrency: {
        agents_configured: 10, replica_agents_observed_max: 10, replica_request_limit: 8,
      },
      retry_policy: 'harness-errors-once',
      token_source: 'harness',
    },
    results: [result('swe-bench-verified-mini/1.0.0', swe), result('aider-polyglot-pass1/1.0.0', aider, true)],
    figures: {
      results: [
        // Two repositories: no radar.
        figuresOf('swe-bench-verified-mini/1.0.0', SWE, 2, 1, 'repository', [
          group('swe-bench-verified-mini/1.0.0', SWE, 'django', 1, 1), group('swe-bench-verified-mini/1.0.0', SWE, 'sphinx-doc', 0, 1),
        ], false),
        figuresOf('aider-polyglot-pass1/1.0.0', AIDER, 4, 3, 'language', [
          group('aider-polyglot-pass1/1.0.0', AIDER, 'go', 1, 1),
          group('aider-polyglot-pass1/1.0.0', AIDER, 'python', 1, 2),
          group('aider-polyglot-pass1/1.0.0', AIDER, 'rust', 1, 1),
        ], true),
      ],
      agents_observed_max: 7,
      problems: [],
    },
  }
}

/** Every result of a file, as the control plane names them when the file is the newest. */
function shownFrom(file: DeployProfileAgenticBenchmark): ShownAgenticResult[] {
  return file.results.map((entry) => ({ benchmark: entry.benchmark, path: file.path }))
}

function view() {
  const file = benchmark()
  return mount(AgenticBenchmarks, {
    props: { benchmarkFiles: benchmarkFilesFake({ agentic: [file] }), shownResultsBySuite: { coding: shownFrom(file) } },
    attachTo: document.body,
  })
}

describe('AgenticBenchmarks', () => {
  it('shows one line per benchmark with the pass rate and the cost per solved task the control plane computed', () => {
    const wrapper = view()
    const aider = wrapper.get('[data-testid="agentic-result-aider-polyglot-pass1"]').text()
    expect(aider).toContain('Aider Polyglot (pass@1)')
    expect(aider).toContain('75 %')
    expect(aider).toContain('3 / 4 passed')
    expect(aider).toContain('200K in')
    expect(aider).toContain('10K out per solved task')
    expect(aider).toContain('4 min per solved task')
    expect(wrapper.get('[data-testid="agentic-result-swe-bench-verified-mini"]').text()).toContain('50 %')
  })

  it('says what a settings deviation sent, a null as not sent with the engine default', () => {
    const hint = view().get('[data-testid="agentic-result-aider-polyglot-pass1-deviation"]')
    expect(hint.attributes('aria-label') ?? hint.html()).toContain("top_p not sent (the engine's default applied)")
  })

  it('marks only a benchmark that did not use the run settings, and no verdict on the concurrency', () => {
    const wrapper = view()
    expect(wrapper.find('[data-testid="agentic-result-aider-polyglot-pass1-deviation"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="agentic-result-swe-bench-verified-mini-deviation"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="agentic-coding-timing-note"]').exists()).toBe(false)
  })

  it('draws one radar per benchmark with three or more groups, each axis with its n, and the same in a table', () => {
    const wrapper = view()
    // Aider Polyglot by language; SWE-bench with two repositories has none.
    expect(wrapper.find('[data-testid="agentic-radar-swe-bench-verified-mini"]').exists()).toBe(false)
    const radar = wrapper.get('[data-testid="agentic-radar-aider-polyglot-pass1"]')
    expect(radar.findAll('circle')).toHaveLength(3)
    expect(radar.get('svg').attributes('role')).toBe('img')
    expect(radar.findAll('svg text').map((label) => label.text())).toEqual(['go 1/1', 'python 1/2', 'rust 1/1'])
    expect(radar.findAll('table tbody tr').map((row) => row.text())).toEqual([
      'Aider Polyglot (pass@1): go1/1100 %',
      'Aider Polyglot (pass@1): python1/250 %',
      'Aider Polyglot (pass@1): rust1/1100 %',
    ])
  })

  it("shows the groups of a benchmark without a radar as numbers in its line", () => {
    const wrapper = view()
    expect(wrapper.get('[data-testid="agentic-result-swe-bench-verified-mini-groups"]').text()).toBe('django 1/1 · sphinx-doc 0/1')
    expect(wrapper.find('[data-testid="agentic-result-aider-polyglot-pass1-groups"]').exists()).toBe(false)
  })

  it('opens the details with the outcomes and every task of the selected benchmark', async () => {
    const wrapper = view()
    await wrapper.get('[data-testid="agentic-coding-details"]').trigger('click')
    await flushPromises()
    const dialog = document.body.querySelector('[data-testid="agentic-details"]')
    expect(dialog).not.toBeNull()
    const outcomes = dialog?.querySelector('[data-testid="agentic-details-outcomes"]')
    expect(outcomes?.textContent).toContain('aider-polyglot-pass1/1.0.0')
    const aiderRow = [...(outcomes?.querySelectorAll('tbody tr') ?? [])].map((row) => [...row.children].map((cell) => cell.textContent))[1]
    // Outcomes and cost as the control plane computed them: a value no line has is not
    // reported, a mean over fewer lines says over how many.
    expect(aiderRow).toEqual(['aider-polyglot-pass1/1.0.0', '3', '1', '0', '0', '0', '0', '0', '200K', '10K', 'not reported', '10 (3 of 4)', '4 min'])
    expect(dialog?.querySelector('[data-testid="agentic-task-count"]')?.textContent).toBe('2 tasks')
    // The concurrency counts as the file states them, without a verdict.
    const concurrency = dialog?.querySelector('[data-testid="agentic-details-concurrency"]')?.textContent ?? ''
    expect(concurrency).toContain('Agents configured10')
    // The run's own agents at once, computed from its task lines.
    expect(concurrency).toContain('Agents of this run at once, at most7')
    expect(concurrency).toContain('Agents on the replica at once, at most10')
    expect(concurrency).toContain('Replica request limit8')
    expect(concurrency).not.toContain('comparable')
    // The first benchmark's groups, with the file's task groups each takes.
    const groups = [...(dialog?.querySelectorAll('[data-testid="agentic-details-groups"] tbody tr') ?? [])].map((row) => row.textContent)
    expect(groups).toEqual(['django1/1100 %django 1/1', 'sphinx-doc0/10 %sphinx-doc 0/1'])
    wrapper.unmount()
  })
})

describe('AgenticBenchmarks, a file with gaps', () => {
  it('marks a result with missing task lines, a radar with tasks without a group, and shows the checker problems', () => {
    const gaps = benchmark()
    const aider = gaps.figures.results[1]
    gaps.figures.results[1] = { ...aider, task_lines: 3, attempts_without_line: 1, tasks_without_group: 1 }
    gaps.figures.problems = [{
      rule_id: 'benchmark.agentic-task-lines', benchmark: aider.benchmark,
      message: 'aider-polyglot-pass1/1.0.0: 1 of its 4 tasks have no line', next_step: 'write one task line per attempt',
    }]
    const wrapper = mount(AgenticBenchmarks, { props: { benchmarkFiles: benchmarkFilesFake({ agentic: [gaps] }), shownResultsBySuite: { coding: shownFrom(gaps) } } })
    expect(wrapper.get('[data-testid="agentic-result-aider-polyglot-pass1-incomplete"]').text()).toBe('incomplete (3 of 4 task lines)')
    expect(wrapper.find('[data-testid="agentic-result-swe-bench-verified-mini-incomplete"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="agentic-radar-aider-polyglot-pass1-without-group"]').text()).toBe('· 1 task without a group')
    const problems = wrapper.get('[data-testid="agentic-coding-problems"]').text()
    expect(problems).toContain('benchmark.agentic-task-lines')
    expect(problems).toContain('1 of its 4 tasks have no line')
    // A file without problems draws no problem list.
    expect(view().find('[data-testid="agentic-coding-problems"]').exists()).toBe(false)
  })
})

describe('AgenticBenchmarks, results from two runs', () => {
  const LATER_PATH = 'benchmarks/2026-11-29-1419Z-agentbench-coding.yaml'
  const POLYGLOT = 'swe-bench-polyglot60/1.0.0'

  /** A later run that holds only SWE-bench polyglot, with its own agents and tokens. */
  function laterRun(): DeployProfileAgenticBenchmark {
    const earlier = benchmark()
    const swe = earlier.results[0]
    const figures = earlier.figures.results[0]
    return {
      ...earlier,
      path: LATER_PATH,
      measured_on: '2026-11-29T14:19:00Z',
      run: {
        ...earlier.run,
        concurrency: { agents_configured: 6, replica_agents_observed_max: 6, replica_request_limit: 8 },
        token_source: 'gateway',
      },
      results: [{ ...swe, benchmark: POLYGLOT }],
      figures: {
        results: [{ ...figures, benchmark: POLYGLOT, display_name: 'SWE-bench polyglot' }],
        agents_observed_max: 6,
        problems: [],
      },
    }
  }

  function twoRuns(earlier = benchmark()) {
    return mount(AgenticBenchmarks, {
      props: {
        benchmarkFiles: benchmarkFilesFake({ agentic: [laterRun(), earlier] }),
        shownResultsBySuite: { coding: [{ benchmark: POLYGLOT, path: LATER_PATH }, ...shownFrom(earlier)] },
      },
      attachTo: document.body,
    })
  }

  it('shows the newest result of each benchmark, each with the run it comes from', () => {
    const wrapper = twoRuns()
    expect(wrapper.findAll('[data-testid^="agentic-result-"][data-testid$="-run"]')).toHaveLength(3)
    expect(wrapper.get('[data-testid="agentic-result-swe-bench-polyglot60-run"]').text()).toBe(
      'measured on 2026-11-29 14:19 UTC · tokens from the gateway',
    )
    expect(wrapper.get('[data-testid="agentic-result-aider-polyglot-pass1-run"]').text()).toBe(
      'measured on 2026-11-27 21:22 UTC · tokens from the harness',
    )
    expect(wrapper.get('[data-testid="agentic-coding-subject"]').text()).toContain(
      'newest result of each benchmark, from 2 runs (2026-11-29 14:19 UTC, 2026-11-27 21:22 UTC)',
    )
    // The earlier run's radar is still drawn.
    expect(wrapper.find('[data-testid="agentic-radar-aider-polyglot-pass1"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('names no run per line in a section from one run', () => {
    expect(view().find('[data-testid="agentic-result-aider-polyglot-pass1-run"]').exists()).toBe(false)
  })

  it("shows a file's checker problems only for the results the section takes from it", () => {
    const earlier = benchmark()
    earlier.figures.problems = [
      { rule_id: 'benchmark.agentic-task-groups', benchmark: 'aider-polyglot-pass1/1.0.0', message: 'aider problem', next_step: 'fix it' },
      { rule_id: 'benchmark.agentic-task-groups', benchmark: POLYGLOT, message: 'replaced problem', next_step: 'fix it' },
    ]
    const wrapper = twoRuns(earlier)
    const problems = wrapper.get('[data-testid="agentic-coding-problems"]').text()
    expect(problems).toContain('aider problem')
    expect(problems).not.toContain('replaced problem')
    wrapper.unmount()
  })

  it("shows the settings and the agents of the selected benchmark's run in the details", async () => {
    const wrapper = twoRuns()
    await wrapper.get('[data-testid="agentic-coding-details"]').trigger('click')
    await flushPromises()
    const dialog = document.body.querySelector('[data-testid="agentic-details"]')
    // The first result is the later run's polyglot result.
    expect(dialog?.querySelector('[data-testid="agentic-details-run"]')?.textContent).toContain(
      'Run of swe-bench-polyglot60/1.0.0: measured on 2026-11-29 14:19 UTC · tokens from the gateway',
    )
    expect(dialog?.querySelector('[data-testid="agentic-details-concurrency"]')?.textContent).toContain('Agents configured6')
    const rows = [...(dialog?.querySelectorAll('[data-testid="agentic-details-outcomes"] tbody tr') ?? [])]
    expect(rows.map((row) => row.querySelector('th')?.textContent)).toEqual([
      POLYGLOT, 'swe-bench-verified-mini/1.0.0', 'aider-polyglot-pass1/1.0.0',
    ])
    wrapper.unmount()
  })
})

describe('AgenticBenchmarks, files not read yet', () => {
  it('reads each shown file once and shows a spinner in the section until it answered', () => {
    const file = benchmark()
    const benchmarkFiles = benchmarkFilesFake({})
    const wrapper = mount(AgenticBenchmarks, {
      props: { benchmarkFiles, shownResultsBySuite: { coding: shownFrom(file) } },
    })
    expect(benchmarkFiles.requested).toEqual([`agentic:${PATH}`])
    expect(wrapper.find('[data-testid="agentic-coding-loading"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="agentic-coding-details"]').attributes('disabled')).toBeDefined()
  })

  it("shows the control plane's reason in the section when a file could not be read", () => {
    const file = benchmark()
    const benchmarkFiles = benchmarkFilesFake({}, {
      [PATH]: { message: 'The benchmark file could not be read: HTTP 404', errorReportId: 'er-2' },
    })
    const wrapper = mount(AgenticBenchmarks, {
      props: { benchmarkFiles, shownResultsBySuite: { coding: shownFrom(file) } },
      global: { stubs: { RouterLink: true } },
    })
    const error = wrapper.get('[data-testid="agentic-coding-error"]').text()
    expect(error).toContain('HTTP 404')
    expect(error).toContain('er-2')
  })
})
