/**
 * The transport and the wording for GPU process control.
 *
 * Two things are pinned here that an operator depends on. The first is that a failure keeps
 * the control plane's own explanation and its error report id: an operator who is told
 * "request failed" cannot find the package that says why. The second is that the words shown
 * are an operator's words -- the engineering names for these things must stay in code.
 */

import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import {
  ATTRIBUTION_LABELS,
  MECHANISM_LABELS,
  OUTCOME_LABELS,
  OWNERSHIP_LABELS,
  buildDeviceProcessForests,
  describeComputeDeviceProcessError,
  fetchComputeDeviceProcesses,
  formatDeviceMemory,
  terminateComputeDeviceProcess,
  type ComputeDeviceProcess,
} from '@/utils/computeDeviceProcesses'

vi.mock('axios', () => ({
  default: {
    post: vi.fn(),
    // Real axios sets `isAxiosError` on its errors; this stand-in checks for the same mark
    // so the code under test is exercised through the same branch it takes in the browser.
    isAxiosError: (error: unknown) => Boolean((error as { isAxiosError?: boolean })?.isAxiosError),
  },
}))

const post = vi.mocked(axios.post)

function axiosError(status: number | undefined, body: unknown): unknown {
  return Object.assign(new Error('Request failed with status code ' + String(status)), {
    isAxiosError: true,
    response: status === undefined ? undefined : { status, data: body },
  })
}

beforeEach(() => {
  post.mockReset()
})

describe('the compute-device process commands', () => {
  it('asks for an observation with the body the control plane validates', async () => {
    post.mockResolvedValue({ data: { observed_at: 'now', processes: [], source_notes: [], evidence_sources: [] } })

    await fetchComputeDeviceProcesses('395e6528-3469-4f5c-b5c0-88145b71bac4')

    const [path, body] = post.mock.calls[0] as [string, Record<string, unknown>]
    expect(path).toBe('/api/v1/inference-nodes/compute-devices/inspect-processes')
    expect(body).toEqual({
      inference_node_id: '395e6528-3469-4f5c-b5c0-88145b71bac4',
      compute_device_id: null,
    })
  })

  it('sends a stop with its reason, and leaves an unasked grace absent', async () => {
    post.mockResolvedValue({
      data: {
        process_id: 4124,
        outcome: 'refused',
        mechanism: 'none',
        signals_sent: [],
        message: 'refusing to signal an ancestor of this process',
        waited_seconds: null,
        note: null,
        device_after: null,
      },
    })

    await terminateComputeDeviceProcess({
      inferenceNodeId: 'node-1',
      processId: 4124,
      reason: 'orphan from a previous node identity',
      force: false,
    })

    const [, body] = post.mock.calls[0] as [string, Record<string, unknown>]
    expect(body).toEqual({
      inference_node_id: 'node-1',
      process_id: 4124,
      reason: 'orphan from a previous node identity',
      force: false,
      term_grace_seconds: null,
      kill_grace_seconds: null,
    })
  })
})

describe('the failure an operator is shown', () => {
  it('keeps the reason the control plane gave and names the error report', () => {
    const message = describeComputeDeviceProcessError(
      axiosError(500, {
        detail: 'the inference node did not answer within 30s',
        error: { code: 'unexpected-exception', message: 'the inference node did not answer' },
        error_report_id: '01a0849c-a502-74d5-8ea1-fadd6f98a174',
      }),
    )

    expect(message).toContain('did not answer within 30s')
    expect(message).toContain('01a0849c-a502-74d5-8ea1-fadd6f98a174')
  })

  it('keeps a refusal the operator caused, which earns no error report', () => {
    const message = describeComputeDeviceProcessError(
      axiosError(409, {
        detail: 'inference node 395e6528 holds no management stream on this control-plane backend instance',
      }),
    )

    expect(message).toContain('holds no management stream')
    expect(message).not.toContain('undefined')
  })

  it('says so when the control plane returns a status without a reason', () => {
    const message = describeComputeDeviceProcessError(axiosError(502, {}))

    expect(message).toContain('HTTP 502')
    expect(message).toContain('without explaining why')
  })

  it('distinguishes a control plane it cannot reach from one that refused', () => {
    const unreachable = Object.assign(new Error('Network Error'), { isAxiosError: true })

    expect(describeComputeDeviceProcessError(unreachable)).toContain('Could not reach the control plane')
  })
})

describe('the numbers and words on screen', () => {
  it('keeps "not measured" apart from "measured as nothing"', () => {
    expect(formatDeviceMemory(null)).toBe('not reported')
    expect(formatDeviceMemory(undefined)).toBe('not reported')
    expect(formatDeviceMemory(0)).toBe('0 B')
    expect(formatDeviceMemory(1024 * 1024 * 1024)).toBe('1.0 GiB')
    expect(formatDeviceMemory(91_142 * 1024 * 1024)).toBe('89.0 GiB')
  })

  it('names every state the contract can send, so no cell is ever blank', () => {
    expect(Object.keys(OWNERSHIP_LABELS)).toHaveLength(5)
    expect(Object.values(OWNERSHIP_LABELS).every((label) => label.length > 0)).toBe(true)
    expect(Object.keys(OUTCOME_LABELS)).toHaveLength(4)
    expect(Object.keys(MECHANISM_LABELS)).toHaveLength(3)
    expect(Object.keys(ATTRIBUTION_LABELS)).toHaveLength(3)
  })

  it('speaks to an operator, not an engineer', () => {
    // The mapping table in the operator docs: `compute device`, `lifecycle manager` and
    // `management stream` are engineering terms and must not reach a screen.
    const shown = [
      ...Object.values(OWNERSHIP_LABELS),
      ...Object.values(OUTCOME_LABELS),
      ...Object.values(MECHANISM_LABELS),
      ...Object.values(ATTRIBUTION_LABELS),
    ].join(' ')
    for (const forbidden of ['compute device', 'lifecycle manager', 'management stream', 'unspecified']) {
      expect(shown.toLowerCase()).not.toContain(forbidden)
    }
  })
})

const GIB = 1024 * 1024 * 1024

function treeProcess(overrides: Partial<ComputeDeviceProcess> = {}): ComputeDeviceProcess {
  return {
    compute_device_id: 'GPU-1729481e-2dcd-cffc-5447-0d8eb3055c29',
    attribution: 'compute',
    process_id: 1,
    used_device_memory_bytes: 0,
    reported_process_name: 'proc',
    effective_uid: 0,
    effective_user_name: 'root',
    parent_process_id: null,
    command_line: 'proc',
    container_id: null,
    container_name: null,
    container_state: null,
    inference_service_replica_id: null,
    started_at: null,
    ownership: 'other_user',
    ownership_evidence: 'uid 0 is not this node’s service user',
    termination_blocker: null,
    force_overridable: false,
    ...overrides,
  }
}

describe('the process tree the flat list flattens away', () => {
  it('nests children under their parent, root first, with depths', () => {
    const forests = buildDeviceProcessForests([
      treeProcess({ process_id: 3, parent_process_id: 2, used_device_memory_bytes: 79 * GIB }),
      treeProcess({ process_id: 1, used_device_memory_bytes: 2 * GIB }),
      treeProcess({ process_id: 2, parent_process_id: 1, used_device_memory_bytes: 1 * GIB }),
    ])

    expect(forests).toHaveLength(1)
    expect(forests[0]?.roots).toHaveLength(1)
    const rows = forests[0]?.roots[0]?.rows ?? []
    expect(rows.map((row) => row.process.process_id)).toEqual([1, 2, 3])
    expect(rows.map((row) => row.depth)).toEqual([0, 1, 2])
  })

  it('makes a row whose parent holds no GPU memory a root', () => {
    // The parent runs on the CPU only, so it has no row to hang from.
    const forests = buildDeviceProcessForests([
      treeProcess({ process_id: 10, parent_process_id: 999, used_device_memory_bytes: 4 * GIB }),
    ])

    const roots = forests[0]?.roots ?? []
    expect(roots).toHaveLength(1)
    expect(roots[0]?.root.process_id).toBe(10)
    expect(roots[0]?.rows).toHaveLength(1)
  })

  it('roots a row whose parent uses a different GPU inside that GPU’s own forest', () => {
    const forests = buildDeviceProcessForests([
      treeProcess({
        compute_device_id: 'GPU-aaaaaaaa-0000-0000-0000-000000000001',
        process_id: 50,
        used_device_memory_bytes: 1 * GIB,
      }),
      treeProcess({
        compute_device_id: 'GPU-bbbbbbbb-0000-0000-0000-000000000002',
        process_id: 60,
        parent_process_id: 50,
        used_device_memory_bytes: 2 * GIB,
      }),
    ])

    expect(forests.map((forest) => forest.computeDeviceId)).toEqual([
      'GPU-aaaaaaaa-0000-0000-0000-000000000001',
      'GPU-bbbbbbbb-0000-0000-0000-000000000002',
    ])
    expect(forests[0]?.roots[0]?.rows).toHaveLength(1)
    expect(forests[1]?.roots[0]?.root.process_id).toBe(60)
  })

  it('sums reported memory and says when some was not, without shrinking the tree', () => {
    const forests = buildDeviceProcessForests([
      treeProcess({ process_id: 1, used_device_memory_bytes: 2 * GIB }),
      treeProcess({ process_id: 2, parent_process_id: 1, used_device_memory_bytes: 0 }),
      treeProcess({ process_id: 3, parent_process_id: 2, used_device_memory_bytes: null }),
    ])

    const tree = forests[0]?.roots[0]
    expect(tree?.knownMemoryBytes).toBe(2 * GIB) // 0 is a real reading; null is not
    expect(tree?.hasUnreportedMemory).toBe(true)
    expect(tree?.rows).toHaveLength(3)
  })

  it('orders roots biggest holder first and keeps input order for ties', () => {
    const forests = buildDeviceProcessForests([
      treeProcess({ process_id: 1, used_device_memory_bytes: 1 * GIB }),
      treeProcess({ process_id: 2, used_device_memory_bytes: 8 * GIB }),
      treeProcess({ process_id: 3, used_device_memory_bytes: 8 * GIB }),
    ])

    expect(forests[0]?.roots.map((root) => root.root.process_id)).toEqual([2, 3, 1])
  })

  it('keeps every row exactly once when parent links form a cycle', () => {
    const forests = buildDeviceProcessForests([
      treeProcess({ process_id: 1, parent_process_id: 2 }),
      treeProcess({ process_id: 2, parent_process_id: 1 }),
      treeProcess({ process_id: 3, used_device_memory_bytes: 1 * GIB }),
    ])

    const seen: number[] = []
    for (const root of forests[0]?.roots ?? []) {
      for (const row of root.rows) seen.push(row.process.process_id)
    }
    expect(seen.sort((left, right) => left - right)).toEqual([1, 2, 3])
  })

  it('names the container every row shares, and nothing for mixed or host trees', () => {
    const shared = buildDeviceProcessForests([
      treeProcess({ process_id: 1, container_name: 'k3s-apertus', container_id: 'a' }),
      treeProcess({ process_id: 2, parent_process_id: 1, container_name: 'k3s-apertus', container_id: 'a' }),
    ])
    expect(shared[0]?.roots[0]?.sharedContainerName).toBe('k3s-apertus')

    const mixed = buildDeviceProcessForests([
      treeProcess({ process_id: 1, container_name: 'engine', container_id: 'a' }),
      treeProcess({ process_id: 2, parent_process_id: 1, container_name: null, container_id: null }),
    ])
    expect(mixed[0]?.roots[0]?.sharedContainerName).toBeNull()

    const host = buildDeviceProcessForests([treeProcess({ process_id: 1 })])
    expect(host[0]?.roots[0]?.sharedContainerName).toBeNull()
  })

  it('carries the replica id from whichever row names one', () => {
    const forests = buildDeviceProcessForests([
      treeProcess({ process_id: 1 }),
      treeProcess({
        process_id: 2,
        parent_process_id: 1,
        inference_service_replica_id: 'c113b268-cb99-4f99-a2ef-90ec9021ab33',
      }),
    ])

    expect(forests[0]?.roots[0]?.replicaId).toBe('c113b268-cb99-4f99-a2ef-90ec9021ab33')
  })
})
