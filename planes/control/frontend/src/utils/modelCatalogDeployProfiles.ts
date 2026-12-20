/**
 * The one definition of what the model catalog deploy profile reads return: the list's
 * short rows (`deploy-profiles/list`) and one profile's record (`deploy-profiles/get`).
 *
 * The list is read by one shared store (`stores/deployProfiles.ts`); every page that
 * names profiles reads that store. Before it, four call sites each fetched this list and
 * spelled the response envelope by hand. When the control plane renamed the key from
 * `configs` to `deploy_profiles`, all four kept their HTTP 200, each fell through its own
 * `?? []` fallback, and the model catalog rendered empty with no error anywhere: not in
 * the response body, not in the console, not in the backend log. That is the failure mode
 * this module exists to make impossible.
 *
 * So the keys are written here once, and a response that is 200 without them is an
 * exception rather than an empty list. An empty catalog and a catalog this process cannot
 * read are different facts, and the operator deserves to be told which one happened. The
 * matching backend test is
 * `test_the_deploy_profile_list_envelope_names_the_key_the_frontend_reads`.
 */

import axios from 'axios'
import type { CheckReport } from '@/utils/deployProfileChecks'
import type { DeployProfileModelImage, DeployProfileModelWeightSource } from '@/utils/modelArtifactPhases'

export const MODEL_CATALOG_LIST_PATH = '/api/v1/model-catalog/deploy-profiles/list'
export const DEPLOY_PROFILE_GET_PATH = '/api/v1/model-catalog/deploy-profiles/get'

/** How the catalog card shows a deploy profile: the marker's own `display` block, under
 * its own keys, as every entry of the list carries it. */
export interface DeployProfileDisplay {
  name: string
  /** The line the author highlights under the name, or null. */
  subtitle: string | null
  /** The logo's path in the profile directory (display.logo), or null when the
   * profile names none or its file cannot be shown. */
  logo: string | null
  /** Where the browser loads the logo from, as the control plane gives it; null when
   * there is no logo to show. */
  logo_url: string | null
  short_description: string
  /** How far the profile is tested, not how mature the model is. Null when the profile
   * names a maturity this control plane does not know (one a later release added): the
   * control plane reads the profile without the label, and it deploys the same. */
  maturity: 'experimental' | 'validated' | 'stable' | 'deprecated' | 'unsupported' | null
  /** Who wrote this deploy profile; not the model's creator. Null only for a profile
   * indexed by an earlier release, until its catalog is imported again. */
  author: string | null
}

/** One catalog file the control plane could not read, with the complete reason it gave. */
export interface ModelCatalogLoadError {
  /** The catalog the profile belongs to: a path is unique only within its catalog. */
  model_catalog_id: string
  deploy_profile_path: string
  file: string
  error: string
}

/** One hardware product a listed deploy profile is tested on. */
export interface HardwareProductFilterOption {
  hardware_product_id: string
  /** The hardware catalog's name; null when the hardware catalog lists no such product. */
  display_name: string | null
}

/** One enabled model catalog the list can be filtered by, with what names it on screen
 * (`catalogOrDraftLabel`). */
export interface ModelCatalogFilterOption {
  model_catalog_id: string
  /** The catalog's optional short name; null when it has none. */
  name: string | null
  /** Set on a draft: the catalog it drafts for. Null on a catalog. */
  draft_of_model_catalog_id: string | null
  git_ref: string
}

/** What the list can be filtered by, and what the registered inference nodes have. The
 * list itself is never filtered by it. */
export interface DeployProfileFilterOptions {
  /** Every enabled model catalog, the official deployment catalog first. */
  model_catalogs: ModelCatalogFilterOption[]
  /** The ids of `model_catalogs` that follow the official deployment catalog
   * (github.com/onprem-ai/deployment-catalog); the Models page's default selection. */
  official_deployment_catalog_ids: string[]
  /** Every `gpu_count` a listed profile declares, ascending. */
  gpu_counts: number[]
  hardware_products: HardwareProductFilterOption[]
  /** The values of `gpu_counts` one registered inference node has enough GPUs for;
   * empty when no inference node reported its GPUs. */
  gpu_counts_that_fit_an_inference_node: number[]
  /** The ids of `hardware_products` a registered inference node has a GPU of. */
  hardware_product_ids_on_inference_nodes: string[]
}

/** What a benchmark file measures; each kind has its own read of one file in full. */
/** What a deployment offers, as the control plane names it (`Capability` in `ai_deploy_profiles.py`). */
export type Capability =
  | 'tools'
  | 'vision'
  | 'audio'
  | 'transcription'
  | 'audio-gen'
  | 'image-gen'
  | 'video-gen'
  | 'ocr'
  | 'embeddings'
  | 'reranking'
  | 'decisions'

export type BenchmarkKind = 'performance' | 'embedding' | 'ocr' | 'decision' | 'agentic'

/** One benchmark file of a profile in short: what it is, where, and on which GPUs. */
export interface DeployProfileBenchmarkFileEntry {
  kind: BenchmarkKind
  /** The file's path relative to the profile, as each kind's read takes it. */
  path: string
  /** The UTC time the run started (`2026-11-08T10:00:00Z`), or only its day. */
  measured_on: string
  /** The GPU product it ran on; null when the file names none. */
  gpu_product: string | null
  gpu_count: number | null
}

export interface DeployProfileLicense {
  /** The SPDX expression; null when the profile names its license without one. */
  expression: string | null
  name: string | null
  url: string | null
}

/** One part of a smoke test's multipart/form-data form, as the control plane renders it:
 * a text field (`value`) or a file of the deploy profile (`file`, sent under `filename`
 * with `content_type`; `size_bytes` is its size, and its bytes never reach the browser). */
export interface DeployProfileSmokeTestPart {
  name: string
  value: string | null
  file: string | null
  filename: string | null
  content_type: string | null
  size_bytes: number | null
}

/** One endpoint a passthrough API declares: its method and its full API gateway path,
 * sent after the gateway's base URL. */
export interface DeployProfilePassthroughEndpoint {
  method: string
  path: string
}

/** The request the platform's smoke test sends to the model's passthrough API, as the
 * control plane renders it from the deploy profile: the model's own declaration of how to
 * call it. `path` is the full API gateway path, sent after the gateway's base URL. Exactly
 * one of `body` (a JSON request) and `multipart` (a form, part by part) is set. */
export interface DeployProfilePassthroughSmokeTest {
  method: string
  path: string
  headers: Record<string, string>
  body: Record<string, unknown> | null
  multipart: DeployProfileSmokeTestPart[] | null
  expected_status: number
}

/** One profile as the list answers it (`DeployProfileListRow`): what a card, a table
 * line, the filters and the sort read. A profile is named by its catalog and its path
 * together: a catalog and its draft share paths (`deployProfileKey`). */
export interface DeployProfileListRow {
  model_catalog_id: string
  /** The profile's directory from its repository's root. */
  deploy_profile_path: string
  /** The model name every inference service deployed from this profile answers to. */
  routing_model_id: string
  display: DeployProfileDisplay
  issue_description: string | null
  /** The hardware products this profile is tested on. */
  tested_on: string[]
  /** The profile's `model.license`, or null when it states none. */
  license: DeployProfileLicense | null
  gpu_count: number
  runtime: string | null
  weight_format: string | null
  /** The engine's speculative decoding technique (MTP, DFlash, ...) or null. */
  speculative_decoding: string | null
  /** Total parameters in billions. */
  params_b: number | null
  /** Active parameters per forward pass (MoE), in billions. */
  active_params_b: number | null
  context_length: number | null
  /** The model's release date (YYYY-MM-DD). */
  release_date: string | null
  multimodal: boolean
  /** The model takes image input: an OCR benchmark can measure it. */
  image_input: boolean
  /** The model makes images (`model.capabilities.output` names `image`). */
  image_output: boolean
  reasoning: boolean
  tool_use: boolean
  moe: boolean
  embedding: boolean
  /** The model answers typed decisions (POST /v1/decisions). */
  decisions: boolean
  /** What the model takes in and gives out, as the control plane derives it from what
   * the profile declares: the Models page filters by it, the playground picks its panel
   * by it. */
  capabilities: Capability[]
  mtp: boolean
  /** Decode tokens per second of one request alone, from the shown benchmark file. */
  tps_decode: number | null
  /** Prefill tokens per second at concurrency 1, from the shown benchmark file. */
  tps_prefill: number | null
  /** The concurrency where mixed-load's throughput stopped growing, or null. */
  plateau_concurrency: number | null
  embedding_query_latency_seconds: number | null
  embedding_indexing_inputs_per_second: number | null
  ocr_seconds_per_page: number | null
  ocr_pages_per_minute: number | null
  /** The olmOCR-Bench score of the shown OCR benchmark's full pass, from 0 to 1. */
  ocr_accuracy_score: number | null
  decision_seconds_per_decision: number | null
  decision_decisions_per_second: number | null
  /** The share of correct answers of the shown decision benchmark's full pass. */
  decision_accuracy_score: number | null
  /** The file each kind's card figures come from; null when the profile has none. */
  shown_benchmark_file: DeployProfileBenchmarkFileEntry | null
  shown_embedding_benchmark_file: DeployProfileBenchmarkFileEntry | null
  shown_ocr_benchmark_file: DeployProfileBenchmarkFileEntry | null
  shown_decision_benchmark_file: DeployProfileBenchmarkFileEntry | null
  gateway_path: string | null
  /** Every endpoint the passthrough APIs declare, with its full API gateway path. */
  passthrough_endpoints: DeployProfilePassthroughEndpoint[]
  passthrough_smoke_test: DeployProfilePassthroughSmokeTest | null
  /** How many errors and warnings the deploy profile checker reported when the control
   * plane built the catalog. Information only. */
  check_errors: number
  check_warnings: number
}

/** A result the profile page shows in an agentic suite's section: the newest result of
 * its benchmark, by its versioned id, and the path of the file that holds it. */
export interface ShownAgenticResult {
  benchmark: string
  path: string
}

/** One profile's record (`deploy-profiles/get`): the row's fields, the weights and
 * images a download fetches, every benchmark file in short, and the check result the
 * control plane stored when it built the catalog. */
export interface DeployProfileRecord extends DeployProfileListRow {
  sources: DeployProfileModelWeightSource[]
  images: DeployProfileModelImage[]
  built_from_revision_id: string
  /** Every benchmark file of the profile, by kind, each kind's newest first. */
  benchmark_files: DeployProfileBenchmarkFileEntry[]
  /** The agentic results the profile page shows, by suite. */
  shown_agentic_results_by_suite: Record<string, ShownAgenticResult[]>
  image_errors: string[]
  stored_check_result: CheckReport
  /** When the stored check result was made: when the control plane built the catalog. */
  checked_at: string
}

/** Whether one catalog's rows are current (`ModelCatalogBuildStatus`). */
export interface ModelCatalogBuildStatus {
  model_catalog_id: string
  /** `current`: built from the catalog's current revision. `updating`: a newer state is
   * being built; the rows are the previous state's, or none yet. `failed`: the last
   * build failed; the rows are the last good state's, or none. */
  status: 'current' | 'updating' | 'failed'
  /** The revision the rows come from; null while the catalog has no rows yet. */
  rows_from_revision_id: string | null
  /** The revision being built; null unless `updating`. */
  updating_to_revision_id: string | null
  updating_since: string | null
  updating_progress: { profiles_built: number; profiles_total: number } | null
  /** Why the last build failed. The error report id is null only when writing the
   * report itself failed; the message then says so. */
  failure: { message: string; error_report_id: string | null } | null
}

/** A catalog's status in words: current, updating or building with its progress, or
 * failed. */
export function catalogBuildStatusText(status: ModelCatalogBuildStatus): string {
  if (status.status === 'current') return 'Current'
  if (status.status === 'failed') {
    return status.rows_from_revision_id === null ? 'Failed, no profiles yet' : 'Failed, showing the last good state'
  }
  const progress = status.updating_progress
  const counted = progress !== null && progress.profiles_total > 0
    ? ` ${progress.profiles_built}/${progress.profiles_total}`
    : ''
  return status.rows_from_revision_id === null ? `Building${counted}` : `Updating${counted}`
}

export interface ModelCatalogDeployProfileList {
  deployProfiles: DeployProfileListRow[]
  errors: ModelCatalogLoadError[]
  catalogs: ModelCatalogBuildStatus[]
  filterOptions: DeployProfileFilterOptions
}

/**
 * Every deploy profile of every enabled catalog, one short row each, with each
 * catalog's status. A 200 without the rows, the statuses or the filter options is a
 * broken answer, never an empty catalog.
 */
export async function fetchModelCatalogDeployProfiles(): Promise<ModelCatalogDeployProfileList> {
  const response = await axios.get<
    Partial<Record<'deploy_profiles' | 'errors' | 'catalogs' | 'filter_options', unknown>>
  >(MODEL_CATALOG_LIST_PATH)

  const deployProfiles = response.data?.deploy_profiles
  if (!Array.isArray(deployProfiles)) {
    throw new Error(
      `${MODEL_CATALOG_LIST_PATH} returned no \`deploy_profiles\` array (body keys: ${describeKeys(response.data)}), ` +
        'so the model catalog cannot be listed',
    )
  }
  const catalogs = response.data?.catalogs
  if (!Array.isArray(catalogs)) {
    throw new Error(
      `${MODEL_CATALOG_LIST_PATH} returned no \`catalogs\` array (body keys: ${describeKeys(response.data)}), ` +
        'so whether the listed profiles are current cannot be told',
    )
  }
  const filterOptions = response.data?.filter_options
  if (filterOptions === null || filterOptions === undefined || typeof filterOptions !== 'object') {
    throw new Error(
      `${MODEL_CATALOG_LIST_PATH} returned no \`filter_options\` (body keys: ${describeKeys(response.data)}), ` +
        'so the catalog, GPU and hardware filters cannot be offered',
    )
  }

  return {
    deployProfiles: deployProfiles as DeployProfileListRow[],
    errors: (Array.isArray(response.data?.errors) ? response.data.errors : []) as ModelCatalogLoadError[],
    catalogs: catalogs as ModelCatalogBuildStatus[],
    filterOptions: filterOptions as DeployProfileFilterOptions,
  }
}

/** One profile's record, by its catalog and its path. */
export async function fetchDeployProfileRecord(
  modelCatalogId: string,
  deployProfilePath: string,
): Promise<DeployProfileRecord> {
  const response = await axios.get<DeployProfileRecord>(DEPLOY_PROFILE_GET_PATH, {
    params: { model_catalog_id: modelCatalogId, deploy_profile_path: deployProfilePath },
  })
  return response.data
}

/** The one key of a profile in a map: its catalog and its path together. A path alone
 * is not unique: a catalog and its draft share paths. */
export function deployProfileKey(modelCatalogId: string, deployProfilePath: string): string {
  return `${modelCatalogId}\u0000${deployProfilePath}`
}

function describeKeys(value: unknown): string {
  if (value === null || value === undefined || typeof value !== 'object') {
    return value === undefined ? 'none' : typeof value
  }

  const keys = Object.keys(value)

  return keys.length > 0 ? keys.join(', ') : 'none'
}
