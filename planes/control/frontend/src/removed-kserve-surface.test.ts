import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'

// The KServe-era pod and inference-service components called control-plane endpoints
// that no longer exist. They were deleted rather than left as a second vocabulary for
// the concepts this slice named; this test keeps them gone.
//
// dirname(fileURLToPath(import.meta.url)) rather than fileURLToPath(new URL('.', ...)):
// under this repo's happy-dom test environment, the global URL constructor resolves a
// relative URL against the document's http://localhost location instead of the given
// file: base, so the two-argument form silently produces the wrong directory.
const SOURCE_ROOT = dirname(fileURLToPath(import.meta.url))

const RETIRED_FILES = [
  'components/PodList.vue',
  'components/PodLogsDialog.vue',
  'pages/PodsListPage.vue',
  'components/InferenceServiceDetailDialog.vue',
  'components/InferenceServiceEditorDialog.vue',
  'components/GpuAllocationPreview.vue',
  'components/InsufficientVramNotice.vue',
  'components/DeployedModelActionsMenu.vue',
  'components/DownloadTargetDialog.vue',
  'composables/usePods.ts',
  'composables/usePodLogs.ts',
  'composables/useJobDialog.ts',
  'utils/gpuSelection.ts',
]

const RETIRED_NAMES = [
  'PodList',
  'PodLogsDialog',
  'PodsListPage',
  'InferenceServiceDetailDialog',
  'InferenceServiceEditorDialog',
  'GpuAllocationPreview',
  'InsufficientVramNotice',
  'DeployedModelActionsMenu',
  'DownloadTargetDialog',
  'usePods',
  'usePodLogs',
  'useJobDialog',
  'gpuSelection',
  'DeployedModelActionContext',
  'DeployedModelActionPod',
]

function sourceFiles(directory: string): string[] {
  return readdirSync(directory).flatMap((entry) => {
    const path = join(directory, entry)
    if (statSync(path).isDirectory()) return sourceFiles(path)
    return /\.(ts|vue)$/.test(entry) ? [path] : []
  })
}

describe('the retired KServe surface', () => {
  it('is gone from the tree', () => {
    for (const file of RETIRED_FILES) {
      expect(existsSync(join(SOURCE_ROOT, file)), `${file} still exists`).toBe(false)
    }
  })

  it('is referenced by nothing that is left', () => {
    // A retired name must not appear as an identifier/import-path token. Matched at an
    // identifier boundary (not merely as a substring) so this does not flag
    // `openDownloadTargetDialog` in ModelsPage.vue: Task 6 deliberately kept that
    // function name for the download trigger it names, after the DownloadTargetDialog
    // *component* it used to call was deleted (reviewed and accepted; see
    // task-6-report.md). Every other retired name here has no such legitimate residual.
    const offenders: string[] = []
    for (const path of sourceFiles(SOURCE_ROOT)) {
      if (path.endsWith('removed-kserve-surface.test.ts')) continue
      const source = readFileSync(path, 'utf8')
      for (const name of RETIRED_NAMES) {
        const boundaryPattern = new RegExp(`(?<![A-Za-z0-9_])${name}`)
        if (boundaryPattern.test(source)) offenders.push(`${path} mentions ${name}`)
      }
    }
    expect(offenders).toEqual([])
  })
})
