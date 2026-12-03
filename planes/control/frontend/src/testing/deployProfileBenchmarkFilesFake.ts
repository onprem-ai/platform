/**
 * A stand-in for the page's benchmark files (`useDeployProfileBenchmarkFiles`) in
 * component tests: the files it holds have answered, the failures named have failed,
 * every other file is still loading. It records each file a component asked for.
 */

import { readonly, ref } from 'vue'
import type {
  BenchmarkFileByKind,
  BenchmarkFileState,
  DeployProfileBenchmarkFiles,
} from '@/composables/useDeployProfileBenchmarkFiles'
import type { ApiFailure } from '@/utils/error'
import type { BenchmarkKind, DeployProfileBenchmarkFileEntry } from '@/utils/modelCatalogDeployProfiles'

export interface BenchmarkFilesFake extends DeployProfileBenchmarkFiles {
  /** Every request, as `<kind>:<path>`, in order. */
  requested: string[]
}

export function benchmarkFilesFake(
  files: { [Kind in BenchmarkKind]?: BenchmarkFileByKind[Kind][] },
  failures: { [path: string]: ApiFailure } = {},
): BenchmarkFilesFake {
  const requested: string[] = []
  function stateOf<Kind extends BenchmarkKind>(kind: Kind, path: string): BenchmarkFileState<Kind> {
    const failure = failures[path]
    if (failure !== undefined) return { state: 'failed', failure }
    const file = (files[kind] as BenchmarkFileByKind[Kind][] | undefined)?.find(
      (candidate) => (candidate as { path: string }).path === path,
    )
    return file === undefined ? { state: 'loading' } : { state: 'value', file }
  }
  return {
    requested,
    setProfile: () => false,
    cacheGeneration: readonly(ref(0)),
    request: (kind, path) => {
      requested.push(`${kind}:${path}`)
    },
    stateOf,
    fileOf: (kind, path) => {
      const state = stateOf(kind, path)
      return state.state === 'value' ? state.file : null
    },
  }
}

/** A benchmark file's entry in the profile's record (`benchmark_files`). */
export function benchmarkFileEntry(
  kind: BenchmarkKind,
  file: { path: string; measured_on: string },
  gpu: { product: string | null; count: number | null } = { product: 'nvidia-rtx-pro-6000-blackwell', count: 1 },
): DeployProfileBenchmarkFileEntry {
  return { kind, path: file.path, measured_on: file.measured_on, gpu_product: gpu.product, gpu_count: gpu.count }
}
