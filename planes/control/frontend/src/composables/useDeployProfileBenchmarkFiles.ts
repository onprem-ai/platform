/**
 * The benchmark files the deploy profile page shows, each read in full from its kind's
 * route when it is shown, and kept for the page's life.
 *
 * The profile's record (`deploy-profiles/get`) names every benchmark file in short
 * (`benchmark_files`: kind, path, when and on which GPUs); a file's content and the
 * figures the control plane computed from it come from one request per file
 * (`deploy-profiles/<kind>-benchmarks/get`). A file is read once: selecting it again, or
 * a second section showing it, reads nothing. Another profile starts an empty cache.
 *
 * The answer keeps the file's content and the computed figures apart (`benchmark`,
 * `computed_figures`); the page draws one object per file, the content with the figures
 * under the name each kind's figures have in it (`peak_rates`, `peak_figures`,
 * `figures`).
 */

import axios from 'axios'
import { reactive, readonly, ref } from 'vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import type { BenchmarkKind } from '@/utils/modelCatalogDeployProfiles'
import type {
  DeployProfileAgenticBenchmark,
  DeployProfileBenchmark,
  DeployProfileDecisionBenchmark,
  DeployProfileEmbeddingBenchmark,
  DeployProfileOcrBenchmark,
} from '@/utils/deployProfileOverview'

export const PERFORMANCE_BENCHMARK_GET_PATH = '/api/v1/model-catalog/deploy-profiles/performance-benchmarks/get'
export const EMBEDDING_BENCHMARK_GET_PATH = '/api/v1/model-catalog/deploy-profiles/embedding-benchmarks/get'
export const OCR_BENCHMARK_GET_PATH = '/api/v1/model-catalog/deploy-profiles/ocr-benchmarks/get'
export const DECISION_BENCHMARK_GET_PATH = '/api/v1/model-catalog/deploy-profiles/decision-benchmarks/get'
export const AGENTIC_BENCHMARK_GET_PATH = '/api/v1/model-catalog/deploy-profiles/agentic-benchmarks/get'

/** One benchmark file as its kind's route answers it. */
interface BenchmarkFileAnswer {
  model_catalog_id: string
  deploy_profile_path: string
  built_from_revision_id: string
  path: string
  /** The file as written, without its path. */
  benchmark: Record<string, unknown>
  /** What the control plane computed from it. */
  computed_figures: unknown
}

/** The file the page draws, per kind. */
export interface BenchmarkFileByKind {
  performance: DeployProfileBenchmark
  embedding: DeployProfileEmbeddingBenchmark
  ocr: DeployProfileOcrBenchmark
  decision: DeployProfileDecisionBenchmark
  agentic: DeployProfileAgenticBenchmark
}

/** Where one file's read stands: not answered yet, its file, or why it failed. */
export type BenchmarkFileState<Kind extends BenchmarkKind> =
  | { state: 'loading' }
  | { state: 'value'; file: BenchmarkFileByKind[Kind] }
  | { state: 'failed'; failure: ApiFailure }

const LOADING = Object.freeze({ state: 'loading' as const })

async function getBenchmarkFile(
  kind: BenchmarkKind,
  params: { model_catalog_id: string; deploy_profile_path: string; path: string },
): Promise<BenchmarkFileAnswer> {
  switch (kind) {
    case 'performance':
      return (await axios.get<BenchmarkFileAnswer>(PERFORMANCE_BENCHMARK_GET_PATH, { params })).data
    case 'embedding':
      return (await axios.get<BenchmarkFileAnswer>(EMBEDDING_BENCHMARK_GET_PATH, { params })).data
    case 'ocr':
      return (await axios.get<BenchmarkFileAnswer>(OCR_BENCHMARK_GET_PATH, { params })).data
    case 'decision':
      return (await axios.get<BenchmarkFileAnswer>(DECISION_BENCHMARK_GET_PATH, { params })).data
    case 'agentic':
      return (await axios.get<BenchmarkFileAnswer>(AGENTIC_BENCHMARK_GET_PATH, { params })).data
  }
}

/** The name each kind's computed figures have in the file the page draws. */
const FIGURES_FIELD: Record<BenchmarkKind, 'peak_rates' | 'peak_figures' | 'figures'> = {
  performance: 'peak_rates',
  embedding: 'peak_figures',
  ocr: 'peak_figures',
  decision: 'peak_figures',
  agentic: 'figures',
}

/** One file as the page draws it: its content, its path, and its computed figures. */
export function benchmarkFileOf<Kind extends BenchmarkKind>(
  kind: Kind,
  answer: BenchmarkFileAnswer,
): BenchmarkFileByKind[Kind] {
  return {
    ...answer.benchmark,
    path: answer.path,
    [FIGURES_FIELD[kind]]: answer.computed_figures,
  } as unknown as BenchmarkFileByKind[Kind]
}

export function useDeployProfileBenchmarkFiles() {
  const states = reactive(new Map<string, BenchmarkFileState<BenchmarkKind>>())
  let profile: { modelCatalogId: string; deployProfilePath: string; builtFromRevisionId: string | null } | null = null
  // Bumped for another profile or another build of it, so an answer for the previous
  // one is dropped.
  let generation = 0
  /** Counts the times the files read were dropped: a section watches it to request
   * the files it shows again. */
  const cacheGeneration = ref(0)

  const keyOf = (kind: BenchmarkKind, path: string) => `${kind}\u0000${path}`

  /**
   * Show a profile's files as built from one catalog revision (its record's
   * `built_from_revision_id`; null while the record has not answered). Another profile,
   * or the same profile built from another revision (after a commit, or a finished
   * catalog build), drops the files read so far: a file at the same path may hold other
   * content now. Returns whether it dropped them.
   */
  function setProfile(modelCatalogId: string, deployProfilePath: string, builtFromRevisionId: string | null): boolean {
    const sameProfile = profile?.modelCatalogId === modelCatalogId && profile.deployProfilePath === deployProfilePath
    if (sameProfile && profile !== null) {
      // The record is being read again, or answered for the first time: nothing to drop.
      if (builtFromRevisionId === null || profile.builtFromRevisionId === null || builtFromRevisionId === profile.builtFromRevisionId) {
        profile.builtFromRevisionId = builtFromRevisionId ?? profile.builtFromRevisionId
        return false
      }
    }
    profile = { modelCatalogId, deployProfilePath, builtFromRevisionId }
    generation += 1
    states.clear()
    cacheGeneration.value += 1
    return true
  }

  /** Read one file, unless it was read or is being read. */
  function request(kind: BenchmarkKind, path: string): void {
    const key = keyOf(kind, path)
    if (profile === null || states.has(key)) return
    const reading = profile
    const readGeneration = generation
    states.set(key, LOADING)
    getBenchmarkFile(kind, {
      model_catalog_id: reading.modelCatalogId,
      deploy_profile_path: reading.deployProfilePath,
      path,
    }).then(
      (answer) => {
        if (readGeneration === generation) states.set(key, { state: 'value', file: benchmarkFileOf(kind, answer) })
      },
      (error: unknown) => {
        if (readGeneration === generation) {
          states.set(key, { state: 'failed', failure: apiFailureOf(error, `The benchmark file ${path} could not be read`) })
        }
      },
    )
  }

  /** Where one file's read stands; `loading` until it answered (and before `request`). */
  function stateOf<Kind extends BenchmarkKind>(kind: Kind, path: string): BenchmarkFileState<Kind> {
    return (states.get(keyOf(kind, path)) ?? LOADING) as BenchmarkFileState<Kind>
  }

  /** One file once it answered; null while it loads or after it failed. */
  function fileOf<Kind extends BenchmarkKind>(kind: Kind, path: string): BenchmarkFileByKind[Kind] | null {
    const state = stateOf(kind, path)
    return state.state === 'value' ? state.file : null
  }

  return { setProfile, request, stateOf, fileOf, cacheGeneration: readonly(cacheGeneration) }
}

export type DeployProfileBenchmarkFiles = ReturnType<typeof useDeployProfileBenchmarkFiles>
