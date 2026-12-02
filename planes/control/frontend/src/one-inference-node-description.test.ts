import { readFileSync, readdirSync, statSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'

// The browser reads one description of an inference node: the control plane's
// `InferenceNodeResponse`, over HTTP and on the inventory channel. We do not add a
// second, Kubernetes-shaped description of the node (kubelet fields, capacity and
// allocatable figures, a "current node" flag), because two descriptions of one thing
// drift apart and a reader cannot tell which one is true. This test keeps those names
// out of the sources, where no type check would notice them.
//
// dirname(fileURLToPath(import.meta.url)) rather than fileURLToPath(new URL('.', ...)):
// under this repo's happy-dom test environment, the global URL constructor resolves a
// relative URL against the document's http://localhost location instead of the given
// file: base, so the two-argument form silently produces the wrong directory.
const SOURCE_ROOT = dirname(fileURLToPath(import.meta.url))

const NODE_TYPE_FILES = ['types/index.ts', 'testing/inferenceNodeInventoryFixture.ts']

// Field and symbol names of that second description. `kernel_version` and
// `gpu_count` are absent from this list on purpose: a compute device's kernel
// version and a catalog configuration's GPU count are real, current concepts.
const KUBERNETES_SHAPED_NAMES = [
  'NodeInfo',
  'NodeCondition',
  'HardwareProfile',
  'LegacyNodeResponse',
  'os_hostname',
  'kubelet_version',
  'is_current',
  'agent_version',
  'cpu_capacity',
  'cpu_allocatable',
  'memory_capacity',
  'memory_allocatable',
  'internal_ip',
  'fetchCurrentNodeGpuCount',
  'currentNodeGpuCount',
]

function sourceFiles(directory: string): string[] {
  return readdirSync(directory).flatMap((entry) => {
    const path = join(directory, entry)
    if (statSync(path).isDirectory()) return sourceFiles(path)
    return /\.(ts|vue)$/.test(entry) && !entry.endsWith('.test.ts') ? [path] : []
  })
}

describe('one description of an inference node', () => {
  it('declares no Kubernetes-shaped node type', () => {
    for (const file of NODE_TYPE_FILES) {
      const source = readFileSync(join(SOURCE_ROOT, file), 'utf-8')
      for (const name of ['NodeInfo', 'NodeCondition', 'HardwareProfile']) {
        expect(source, `${file} declares ${name}`).not.toContain(name)
      }
    }
  })

  it('names no field or helper of a Kubernetes-shaped node anywhere in the sources', () => {
    for (const path of sourceFiles(SOURCE_ROOT)) {
      const source = readFileSync(path, 'utf-8')
      for (const name of KUBERNETES_SHAPED_NAMES) {
        expect(source, `${path} mentions ${name}`).not.toContain(name)
      }
    }
  })

  it('reads inference nodes only through the inference node routes', () => {
    for (const path of sourceFiles(SOURCE_ROOT)) {
      const source = readFileSync(path, 'utf-8')
      expect(source, `${path} calls /api/nodes, which the control plane does not serve`).not.toContain('/api/nodes')
    }
  })
})
