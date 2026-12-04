/**
 * What the deploy profile overview reads: the profile's document and journal names
 * (`GET /api/v1/model-catalog/deploy-profiles/document/get`), and the shape of one
 * benchmark file in full as the page draws it: the file's content, with the figures the
 * control plane computed from it (`GET .../deploy-profiles/<kind>-benchmarks/get`, put
 * together by `composables/useDeployProfileBenchmarkFiles.ts`).
 *
 * Only the fields the overview draws are typed; the control plane is free to add more.
 */

import axios from 'axios'
import { smartRound } from '@/utils/formatTokenCount'

export type { ShownAgenticResult } from '@/utils/modelCatalogDeployProfiles'

export const DEPLOY_PROFILE_DOCUMENT_GET_PATH = '/api/v1/model-catalog/deploy-profiles/document/get'

/** The parts of `runtime.measured_gpu_memory_bytes_per_device`, in the format's order. */
export const MEASURED_GPU_MEMORY_PARTS = [
  'model_weights',
  'drafters',
  'cuda_graphs',
  'runtime_overhead',
  'kv_cache',
] as const

export type MeasuredGpuMemoryPart = (typeof MEASURED_GPU_MEMORY_PARTS)[number]

export interface DeployProfileDocument {
  model?: {
    capabilities?: {
      /** The longest context, prompt and completion together, the deployment accepts. */
      max_context_length?: number | null
    } | null
  } | null
  hardware?: {
    gpu?: {
      product?: string | null
      count?: number | null
      memory_bytes_per_device?: number | null
    } | null
  } | null
  runtime?: {
    engine?: string | null
    engine_memory_booking_bytes_per_device?: number | null
    measured_gpu_memory_bytes_per_device?: Partial<Record<MeasuredGpuMemoryPart, number>> | null
    measured_kv_cache_tokens_per_replica?: number | null
  } | null
}

/** The profile's own ai-deploy.yaml as written, its journal and its license names. */
export interface DeployProfileDocumentAnswer {
  model_catalog_id: string
  deploy_profile_path: string
  deploy_profile: DeployProfileDocument
  /** The file names under the profile's `journal/` directory, sorted. */
  journal: string[]
  /** The file names under the profile's `licenses/` directory, sorted. */
  licenses: string[]
}

export async function fetchDeployProfileDocument(
  modelCatalogId: string,
  deployProfilePath: string,
): Promise<DeployProfileDocumentAnswer> {
  const response = await axios.get<DeployProfileDocumentAnswer>(DEPLOY_PROFILE_DOCUMENT_GET_PATH, {
    params: { model_catalog_id: modelCatalogId, deploy_profile_path: deployProfilePath },
  })
  return response.data
}

/** One level series: one value per concurrency level, null where none was measured. */
export type BenchmarkSeries = (number | null)[]

export interface BenchmarkLevels {
  concurrency: number[]
  prefill_tokens_per_second?: BenchmarkSeries
  decode_tokens_per_second?: BenchmarkSeries
  /** The coefficient of variation of the decode throughput over the window's four
   * quarters: its standard deviation divided by its mean. */
  decode_tokens_per_second_cv?: BenchmarkSeries
  time_to_first_token_seconds_p50?: BenchmarkSeries
  time_to_first_token_seconds_p95?: BenchmarkSeries
  inter_token_latency_seconds_p50?: BenchmarkSeries
  inter_token_latency_seconds_p95?: BenchmarkSeries
}

export interface BenchmarkResult {
  /** `<name>/<version>`, for example `max-decode/1.0.0`. */
  workload: string
  stop_reason: string
  plateau_concurrency?: number | null
  levels: BenchmarkLevels
}

/** The highest rate a benchmark measured, and where. */
export interface PeakRate {
  tokens_per_second: number
  concurrency: number
  /** The workload id that measured it (`mixed-load/1.0.0`). */
  workload: string
}

/** A benchmark's highest rates over every workload and level, computed by the control
 * plane (the model card's figures come from the same function); null where no
 * workload measured the figure. Single-user rates are at concurrency 1. */
export interface BenchmarkPeakRates {
  single_user_decode: PeakRate | null
  single_user_prefill: PeakRate | null
  concurrent_decode: PeakRate | null
  concurrent_prefill: PeakRate | null
}

/** One benchmark file of the profile in full, with the figures the control plane computed. */
export interface DeployProfileBenchmark {
  path: string
  /** The UTC time the run started (`2026-11-08T10:00:00Z`), or only its day (`2026-11-08`). */
  measured_on: string
  measured_by?: string | null
  subject: {
    hardware: { gpu: { product: string; count: number } }
    engine: { image: string }
    compose_sha256: string
  }
  run: { load_generator: { image: string; version?: string | null } }
  results: BenchmarkResult[]
  journal?: string | null
  peak_rates: BenchmarkPeakRates
}

/** The level series an embeddings benchmark result carries (`embedding-benchmark.schema.json`). */
export interface EmbeddingBenchmarkLevels {
  concurrency: number[]
  /** Inputs embedded per second, a batch counted input by input. */
  inputs_per_second?: BenchmarkSeries
  input_tokens_per_second?: BenchmarkSeries
  request_latency_seconds_p50?: BenchmarkSeries
  request_latency_seconds_p95?: BenchmarkSeries
}

export interface EmbeddingBenchmarkResult {
  /** `<name>/<version>`, for example `embed-text-query/1.0.0`. */
  workload: string
  vector_dimensions?: number | null
  stop_reason: string
  plateau_concurrency?: number | null
  levels: EmbeddingBenchmarkLevels
}

/** The highest inputs per second of a workload, and the concurrency it was reached at. */
export interface InputsRate {
  inputs_per_second: number
  concurrency: number
  workload: string
}

/** How long one search question waits for its vector, one request alone. */
export interface QueryLatency {
  seconds_p50: number
  seconds_p95: number | null
  workload: string
}

/** An embeddings benchmark's card figures, computed by the control plane (the model card
 * shows the same); null where the workload was not measured. */
export interface EmbeddingPeakFigures {
  query_latency: QueryLatency | null
  query_throughput: InputsRate | null
  indexing_throughput: InputsRate | null
}

/** One embeddings benchmark file of the profile in full, with its computed figures. */
export interface DeployProfileEmbeddingBenchmark {
  path: string
  measured_on: string
  measured_by?: string | null
  subject: DeployProfileBenchmark['subject']
  run: DeployProfileBenchmark['run']
  results: EmbeddingBenchmarkResult[]
  not_run?: { workload: string; reason: string }[] | null
  journal?: string | null
  peak_figures: EmbeddingPeakFigures
}

/** The level series an OCR benchmark result carries (`ocr-benchmark.schema.json`): one
 * request is one page image. */
export interface OcrBenchmarkLevels {
  concurrency: number[]
  /** Pages answered inside the window, per minute. */
  pages_per_minute?: BenchmarkSeries
  /** From sending a page to its whole text. */
  seconds_per_page_p50?: BenchmarkSeries
  seconds_per_page_p90?: BenchmarkSeries
  seconds_per_page_p95?: BenchmarkSeries
  /** Pages whose answer stopped at the workload's token limit. */
  pages_truncated?: BenchmarkSeries
  time_to_first_token_seconds_p50?: BenchmarkSeries
  time_to_first_token_seconds_p95?: BenchmarkSeries
  prompt_tokens_mean?: BenchmarkSeries
  completion_tokens_mean?: BenchmarkSeries
}

/** The accuracy of one group of the olmOCR-Bench checker's tests. */
export interface OcrAccuracyGroup {
  name: string
  tests: number
  /** The share of the group's tests that pass, from 0 to 1. */
  score: number
}

/** How right an OCR full pass's page texts are, as the olmOCR-Bench checker scores them. */
export interface OcrAccuracy {
  /** The mean of the groups' scores, from 0 to 1: the score olmOCR-Bench publishes. */
  score: number
  groups: OcrAccuracyGroup[]
}

/** An OCR workload's full pass: every page of its set read once, after the levels. */
export interface OcrFullPass {
  concurrency: number
  window_seconds?: number | null
  requests: number
  requests_failed?: number | null
  pages_truncated?: number | null
  pages_per_minute?: number | null
  accuracy?: OcrAccuracy | null
}

export interface OcrBenchmarkResult {
  /** `<name>/<version>`, for example `ocr-pages/1.1.0`. */
  workload: string
  stop_reason: string
  plateau_concurrency?: number | null
  levels: OcrBenchmarkLevels
  full_pass?: OcrFullPass | null
}

/** The accuracy score of a workload's full pass, from 0 to 1. */
export interface FullPassAccuracy {
  score: number
  workload: string
}

/** How long one page waits for its text, one page alone. */
export interface SinglePage {
  seconds_p50: number
  workload: string
}

/** The highest pages per minute of a benchmark, and the concurrency it was reached at. */
export interface PagesRate {
  pages_per_minute: number
  concurrency: number
  workload: string
}

/** An OCR benchmark's card figures, computed by the control plane (the model card shows
 * the same); null where no workload measured them. */
export interface OcrPeakFigures {
  single_page: SinglePage | null
  peak_throughput: PagesRate | null
  /** The olmOCR-Bench score of the first workload that made a full pass. */
  accuracy: FullPassAccuracy | null
}

/** One OCR benchmark file of the profile in full, with its computed figures. */
export interface DeployProfileOcrBenchmark {
  path: string
  measured_on: string
  measured_by?: string | null
  subject: DeployProfileBenchmark['subject']
  run: DeployProfileBenchmark['run']
  results: OcrBenchmarkResult[]
  not_run?: { workload: string; reason: string }[] | null
  journal?: string | null
  peak_figures: OcrPeakFigures
}

/** Whether a listed benchmark is an OCR benchmark: its figures are pages, not tokens or
 * inputs. */
export function isOcrBenchmark(
  benchmark: DeployProfileBenchmark | DeployProfileEmbeddingBenchmark | DeployProfileOcrBenchmark | DeployProfileDecisionBenchmark,
): benchmark is DeployProfileOcrBenchmark {
  return 'peak_figures' in benchmark && 'single_page' in benchmark.peak_figures
}

/** The level series a decision benchmark result carries
 * (`decision-benchmark.schema.json`): one request is one typed decision. */
export interface DecisionBenchmarkLevels {
  concurrency: number[]
  requests?: BenchmarkSeries
  /** The sample's answers that equal their case's gold answer. */
  decisions_correct?: BenchmarkSeries
  /** Decisions answered inside the window, per second. */
  decisions_per_second?: BenchmarkSeries
  /** From sending a decision to its answer. */
  seconds_per_decision_p50?: BenchmarkSeries
  seconds_per_decision_p90?: BenchmarkSeries
  seconds_per_decision_p95?: BenchmarkSeries
  prompt_tokens_mean?: BenchmarkSeries
}

/** The accuracy of one group of a full pass's cases. */
export interface AccuracyGroup {
  name: string
  cases: number
  /** The share of the group's cases answered with their gold answer, from 0 to 1. */
  score: number
}

/** How right a decision full pass's answers are. */
export interface DecisionAccuracy {
  /** The share of all cases answered with their gold answer, from 0 to 1. */
  score: number
  expected_calibration_error?: number | null
  groups: AccuracyGroup[]
}

/** A decision workload's full pass: every case of its set sent once, after the levels. */
export interface DecisionFullPass {
  concurrency: number
  window_seconds?: number | null
  requests: number
  requests_failed?: number | null
  decisions_per_second?: number | null
  accuracy?: DecisionAccuracy | null
}

export interface DecisionBenchmarkResult {
  /** `<name>/<version>`, for example `decide-text/1.0.0`. */
  workload: string
  stop_reason: string
  plateau_concurrency?: number | null
  levels: DecisionBenchmarkLevels
  full_pass?: DecisionFullPass | null
}

/** How long one decision waits for its answer, one decision alone. */
export interface SingleDecision {
  seconds_p50: number
  workload: string
}

/** The highest decisions per second of a benchmark, and the concurrency it was reached at. */
export interface DecisionsRate {
  decisions_per_second: number
  concurrency: number
  workload: string
}

/** A decision benchmark's card figures, computed by the control plane (the model card
 * shows the same); null where no workload measured them. */
export interface DecisionPeakFigures {
  single_decision: SingleDecision | null
  peak_throughput: DecisionsRate | null
  accuracy: FullPassAccuracy | null
}

/** One decision benchmark file of the profile in full, with its computed figures. */
export interface DeployProfileDecisionBenchmark {
  path: string
  measured_on: string
  measured_by?: string | null
  subject: DeployProfileBenchmark['subject']
  run: DeployProfileBenchmark['run']
  results: DecisionBenchmarkResult[]
  not_run?: { workload: string; reason: string }[] | null
  journal?: string | null
  peak_figures: DecisionPeakFigures
}

/** Whether a listed benchmark is a decision benchmark: its figures are decisions. */
export function isDecisionBenchmark(
  benchmark: DeployProfileBenchmark | DeployProfileEmbeddingBenchmark | DeployProfileOcrBenchmark | DeployProfileDecisionBenchmark,
): benchmark is DeployProfileDecisionBenchmark {
  return 'peak_figures' in benchmark && 'single_decision' in benchmark.peak_figures
}

/** A rate as the charts and tiles write it: 452, or 1.2k above a thousand. */
export function formatRate(value: number): string {
  if (Math.abs(value) >= 1000) return `${smartRound(value / 1000)}k`
  return smartRound(value)
}

/** A duration in seconds as the charts and tiles write it: 83 ms below a second, 5.1 s
 * above. */
export function formatSeconds(value: number): string {
  return value < 1 ? `${Math.round(value * 1000)} ms` : `${smartRound(value)} s`
}

/** A share from 0 to 1 as a reader compares it: 84.2%. */
export function formatShare(share: number): string {
  return `${(share * 100).toFixed(1)}%`
}

/**
 * A benchmark's `measured_on` as a reader sees it: a UTC time
 * (`2026-11-08T10:00:00Z`) as `2026-11-08 10:00 UTC`, the same minute the file name
 * carries, and a day (`2026-11-08`, a file written before the time was recorded) as it is.
 */
export function formatMeasuredOn(measuredOn: string): string {
  const time = /^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}):\d{2}Z$/.exec(measuredOn)
  return time === null ? measuredOn : `${time[1]} ${time[2]} UTC`
}

// --- agentic benchmarks ---------------------------------------------------------------

/** How an attempt of an agentic benchmark task ended (agentic-benchmark.schema.json). */
export type AgenticOutcome =
  | 'passed'
  | 'wrong_answer'
  | 'timeout'
  | 'context_exceeded'
  | 'tool_call_parse_error'
  | 'compile_error'
  | 'harness_error'

/** The outcomes in the order the page lists them. */
export const AGENTIC_OUTCOMES: AgenticOutcome[] = [
  'passed',
  'wrong_answer',
  'timeout',
  'context_exceeded',
  'tool_call_parse_error',
  'compile_error',
  'harness_error',
]

/** One measurement of a benchmark's task lines, as the control plane sums it up: the
 * mean over the lines that have the value (`tasks_counted` of them), their total, and the
 * total over the passed attempts. null where no line has the value (never 0), and
 * `total_per_passed` also where no attempt passed. */
export interface AgenticMeasureFigures {
  per_task: number | null
  tasks_counted: number
  /** The passed lines among the counted ones: `total_per_passed` is `total` over them. */
  passed_counted: number
  total: number | null
  total_per_passed: number | null
}

export interface AgenticBenchmarkTask {
  task: string
  group?: string | null
  attempt: number
  harness_retries: number
  outcome: AgenticOutcome
  started_at: string
  finished_at: string
  agent_seconds: number
  agent_timeout_seconds?: number | null
  engine_queue_seconds?: number | null
  model_calls: number | null
  input_tokens: number | null
  cached_input_tokens: number | null
  output_tokens: number | null
  reasoning_tokens: number | null
  max_prompt_tokens?: number | null
}

export interface AgenticSettings {
  temperature: number | null
  top_p?: number | null
  reasoning_effort: string | null
}

export interface AgenticBenchmarkResult {
  benchmark: string
  harness: { name: string; version: string; agent_timeout_seconds: number | null; max_model_calls: number | null }
  dataset: { name: string; revision: string }
  tasks_total: number
  attempts_per_task: number
  duration: { started_at: string; finished_at: string }
  grouped_by?: string | null
  settings_deviation?: (AgenticSettings & { reason: string }) | null
  tasks: AgenticBenchmarkTask[]
}

/** A group of one benchmark, computed by the control plane: a task group of the file,
 * or one of the benchmark's radar groups (Terminal-Bench's five) with the task groups it
 * takes. */
export interface AgenticTaskGroupFigures {
  benchmark: string
  /** How the page names the benchmark, such as "Aider Polyglot (pass@1)". */
  display_name: string
  group: string
  label: string
  /** The file's task groups the group takes: itself for a task group of the file. */
  task_groups: string[]
  /** The group's tasks; `passed` counts its passed attempts. */
  tasks_total: number
  passed: number
  pass_rate: number
}

/** One benchmark's figures, computed by the control plane from its task lines. */
export interface AgenticResultFigures {
  benchmark: string
  display_name: string
  tasks_total: number
  attempts_per_task: number
  /** `tasks_total` x `attempts_per_task`. */
  task_lines_expected: number
  task_lines: number
  /** Attempts without a line; each counts as not passed. More than 0: incomplete. */
  attempts_without_line: number
  passed: number
  pass_rate: number
  outcomes: Record<AgenticOutcome, number>
  efficiency: {
    input_tokens: AgenticMeasureFigures
    cached_input_tokens: AgenticMeasureFigures
    output_tokens: AgenticMeasureFigures
    reasoning_tokens: AgenticMeasureFigures
    model_calls: AgenticMeasureFigures
    agent_seconds: AgenticMeasureFigures
    engine_queue_seconds: AgenticMeasureFigures
    trial_seconds: AgenticMeasureFigures
  }
  wall_seconds: number
  grouped_by: string | null
  /** Every task group of the file. */
  groups: AgenticTaskGroupFigures[]
  /** Tasks whose line names no group: in every total, in no group or axis. */
  tasks_without_group: number
  /** The benchmark's radar; empty with fewer than three groups. */
  radar_axes: AgenticTaskGroupFigures[]
}

/** An agentic benchmark file in full, with the figures the control plane computed from
 * it. */
export interface DeployProfileAgenticBenchmark {
  path: string
  measured_on: string
  measured_by?: string | null
  suite: 'coding' | 'office'
  model: { routing_model_id: string; deploy_profile_path: string }
  subject: DeployProfileBenchmark['subject']
  run: {
    settings: AgenticSettings
    concurrency: {
      agents_configured: number
      replica_agents_observed_max: number
      replica_request_limit: number | null
    }
    retry_policy: 'harness-errors-once'
    token_source: 'gateway' | 'harness'
  }
  results: AgenticBenchmarkResult[]
  journal?: string | null
  /** Computed by the control plane from the task lines; the file holds none of them. */
  figures: {
    results: AgenticResultFigures[]
    /** The most of this run's attempts that ran at once. */
    agents_observed_max: number
    /** The checker's problems of the file's content, as its rules report them. */
    problems: { rule_id: string; benchmark: string; message: string; next_step: string }[]
  }
}
