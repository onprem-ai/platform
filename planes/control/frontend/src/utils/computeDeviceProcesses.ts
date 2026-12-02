/**
 * Reading, and stopping, the processes that hold an inference node's GPUs.
 *
 * The inference node decides everything: which process holds which GPU, whose it is, and
 * whether stopping it is safe. This module carries those answers and never restates them as
 * its own opinion -- the `ownershipEvidence` and `terminationBlocker` sentences are the
 * node's words, shown as written, so an operator can check a verdict instead of trusting it.
 *
 * Errors keep their full detail. The control plane's failure bodies carry the reason and an
 * error report id; both are shown, because the id is how the operator finds the package with
 * the frames behind it.
 */

import axios from 'axios'

const INSPECT_PATH = '/api/v1/inference-nodes/compute-devices/inspect-processes'
const TERMINATE_PATH = '/api/v1/inference-nodes/compute-devices/terminate-process'

export type DeviceProcessAttribution = 'compute' | 'mps_compute' | 'graphics'

export type ComputeDeviceProcessOwnership =
  | 'managed_by_this_node'
  | 'untracked_by_this_node'
  | 'other_node'
  | 'other_user'
  | 'not_visible'

export type TerminationOutcome = 'terminated' | 'already_gone' | 'refused' | 'failed'

export type TerminationMechanism = 'none' | 'signal' | 'container'

export interface ComputeDeviceProcess {
  compute_device_id: string
  attribution: DeviceProcessAttribution
  process_id: number
  /** `null` means the driver would not say. `0` means it measured nothing. Telling an operator
   *  "uses no memory" when nothing was measured invites them to believe a GPU was freed. */
  used_device_memory_bytes: number | null
  reported_process_name: string | null
  effective_uid: number | null
  effective_user_name: string | null
  parent_process_id: number | null
  command_line: string | null
  container_id: string | null
  container_name: string | null
  container_state: string | null
  inference_service_replica_id: string | null
  started_at: string | null
  ownership: ComputeDeviceProcessOwnership
  ownership_evidence: string
  termination_blocker: string | null
  force_overridable: boolean
}

export interface ComputeDeviceProcessInspection {
  observed_at: string
  processes: ComputeDeviceProcess[]
  /** What was not sampled. A partial answer that does not say so is a wrong answer. */
  source_notes: string[]
  /** Where the ownership verdicts came from, in the order the node consulted them. */
  evidence_sources: string[]
}

export interface TerminateComputeDeviceProcessResult {
  process_id: number
  outcome: TerminationOutcome
  mechanism: TerminationMechanism
  signals_sent: string[]
  message: string
  waited_seconds: number | null
  note: string | null
  device_after: ComputeDeviceProcessInspection | null
}

export interface TerminateComputeDeviceProcessInput {
  inferenceNodeId: string
  processId: number
  reason: string
  force: boolean
  termGraceSeconds?: number
  killGraceSeconds?: number
}

export async function fetchComputeDeviceProcesses(
  inferenceNodeId: string,
  computeDeviceId?: string,
): Promise<ComputeDeviceProcessInspection> {
  const response = await axios.post<ComputeDeviceProcessInspection>(INSPECT_PATH, {
    inference_node_id: inferenceNodeId,
    compute_device_id: computeDeviceId ?? null,
  })
  return response.data
}

export async function terminateComputeDeviceProcess(
  input: TerminateComputeDeviceProcessInput,
): Promise<TerminateComputeDeviceProcessResult> {
  const response = await axios.post<TerminateComputeDeviceProcessResult>(TERMINATE_PATH, {
    inference_node_id: input.inferenceNodeId,
    process_id: input.processId,
    reason: input.reason,
    force: input.force,
    term_grace_seconds: input.termGraceSeconds ?? null,
    kill_grace_seconds: input.killGraceSeconds ?? null,
  })
  return response.data
}

/**
 * The operator-facing sentence for a failed call.
 *
 * Prefers the control plane's own detail, which explains what to do, over axios's
 * "Request failed with status code 500". When the failure earned an error report, the id is
 * included: it is the only way to get from this message to the package with the frames.
 */
export function describeComputeDeviceProcessError(error: unknown): string {
  if (axios.isAxiosError(error)) {
    const body = error.response?.data as
      | { detail?: string; error?: { code?: string; message?: string }; error_report_id?: string }
      | undefined
    const detail = typeof body?.detail === 'string' && body.detail.length > 0 ? body.detail : null
    const reportedId = body?.error_report_id ?? null
    if (detail !== null) {
      return reportedId !== null ? `${detail} (error report ${reportedId})` : detail
    }
    const status = error.response?.status
    const reason = error.message
    return status === undefined
      ? `Could not reach the control plane (${reason})`
      : `The control plane returned HTTP ${status} without explaining why (${reason})`
  }
  return error instanceof Error ? error.message : String(error)
}

/** `null` is "the driver would not say", which is not "0 B". */
export function formatDeviceMemory(bytes: number | null | undefined): string {
  if (bytes === null || bytes === undefined) return 'not reported'
  if (bytes === 0) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let value = bytes
  let unitIndex = 0
  while (value >= 1024 && unitIndex < units.length - 1) {
    value /= 1024
    unitIndex += 1
  }
  const rounded = unitIndex === 0 ? value.toFixed(0) : value.toFixed(value >= 100 ? 0 : 1)
  return `${rounded} ${units[unitIndex]}`
}

export const OWNERSHIP_LABELS: Record<ComputeDeviceProcessOwnership, string> = {
  managed_by_this_node: 'Deployed here',
  untracked_by_this_node: 'Ours, untracked',
  other_node: "Another node's",
  other_user: "Another user's",
  not_visible: 'Unidentifiable',
}

/** Tone is guidance, not a gate: the Stop button's availability comes from the node's own
 *  `terminationBlocker`, never from a colour chosen here. */
export const OWNERSHIP_TONES: Record<ComputeDeviceProcessOwnership, 'neutral' | 'warn' | 'danger'> = {
  managed_by_this_node: 'neutral',
  untracked_by_this_node: 'warn',
  other_node: 'danger',
  other_user: 'danger',
  not_visible: 'danger',
}

export const OUTCOME_LABELS: Record<TerminationOutcome, string> = {
  terminated: 'Stopped',
  already_gone: 'Already gone',
  refused: 'Refused',
  failed: 'Failed',
}

export const MECHANISM_LABELS: Record<TerminationMechanism, string> = {
  none: 'nothing was attempted',
  signal: 'sent a signal',
  container: 'stopped the container',
}

export const ATTRIBUTION_LABELS: Record<DeviceProcessAttribution, string> = {
  compute: 'CUDA compute',
  mps_compute: 'MPS compute',
  graphics: 'graphics',
}

/**
 * The process tree the flat list flattens away.
 *
 * The GPU's own table names each process's parent, so the rows form a forest: an engine's
 * api_server under a root, `VLLM::EngineCore` under the api_server. A row whose parent holds
 * no GPU memory on that device (a pure-CPU parent has no row) hangs from nothing and becomes
 * a root -- the command line makes that honest. Every row the node reported appears exactly
 * once, including rows whose parent links are malformed (a cycle) and would otherwise be
 * lost; per device, a pid names one row, which is the node's own listing contract.
 */
export interface ProcessTreeRow {
  process: ComputeDeviceProcess
  /** 0 is the tree's topmost process. */
  depth: number
}

export interface ProcessTreeSummary {
  /** The topmost process: its parent holds no GPU memory on this device. */
  root: ComputeDeviceProcess
  /** The whole tree in parent order: the root first, then every descendant. */
  rows: ProcessTreeRow[]
  /** Sum of the tree's reported memory readings; a lower bound while `hasUnreportedMemory`. */
  knownMemoryBytes: number
  /** True when any row's memory was not reported, so the sum understates the tree. */
  hasUnreportedMemory: boolean
  /** The one container every row in the tree shares; mixed and host trees carry null. */
  sharedContainerName: string | null
  /** The replica this tree works for, when any row names one. */
  replicaId: string | null
}

export interface DeviceProcessForest {
  computeDeviceId: string
  /** Biggest holder first, so the operator's first question is answered first. */
  roots: ProcessTreeSummary[]
}

export function buildDeviceProcessForests(processes: ComputeDeviceProcess[]): DeviceProcessForest[] {
  const deviceOrder: string[] = []
  const byDevice = new Map<string, ComputeDeviceProcess[]>()
  for (const process of processes) {
    const rows = byDevice.get(process.compute_device_id)
    if (rows === undefined) {
      deviceOrder.push(process.compute_device_id)
      byDevice.set(process.compute_device_id, [process])
    } else {
      rows.push(process)
    }
  }
  return deviceOrder.map((computeDeviceId) => ({
    computeDeviceId,
    roots: buildForest(byDevice.get(computeDeviceId) ?? []),
  }))
}

function buildForest(processes: ComputeDeviceProcess[]): ProcessTreeSummary[] {
  // First row wins for parent resolution: a duplicate pid is malformed input, and resolving
  // every parent link through one row keeps the forest deterministic.
  const byPid = new Map<number, ComputeDeviceProcess>()
  for (const process of processes) {
    if (!byPid.has(process.process_id)) byPid.set(process.process_id, process)
  }
  const childrenOf = new Map<number, ComputeDeviceProcess[]>()
  const rootCandidates: ComputeDeviceProcess[] = []
  for (const process of processes) {
    const parentPid = process.parent_process_id
    if (
      parentPid === null ||
      parentPid === process.process_id ||
      !byPid.has(parentPid) ||
      byPid.get(parentPid) === process
    ) {
      rootCandidates.push(process)
      continue
    }
    const siblings = childrenOf.get(parentPid)
    if (siblings === undefined) childrenOf.set(parentPid, [process])
    else siblings.push(process)
  }
  // Object identity, not pid: every row appears exactly once, whatever the parent links do.
  const visited = new Set<ComputeDeviceProcess>()
  const summaries: ProcessTreeSummary[] = []
  const collect = (process: ComputeDeviceProcess, depth: number, rows: ProcessTreeRow[]): void => {
    if (visited.has(process)) return
    visited.add(process)
    rows.push({ process, depth })
    for (const child of childrenOf.get(process.process_id) ?? []) {
      collect(child, depth + 1, rows)
    }
  }
  for (const candidate of rootCandidates) {
    const rows: ProcessTreeRow[] = []
    collect(candidate, 0, rows)
    summaries.push(summarize(rows))
  }
  // A parent link that forms a cycle never reaches a root; promoting every unvisited row
  // keeps the guarantee that nothing the node reported is dropped.
  for (const process of processes) {
    if (visited.has(process)) continue
    const rows: ProcessTreeRow[] = []
    collect(process, 0, rows)
    summaries.push(summarize(rows))
  }
  return summaries
    .map((summary, index) => ({ summary, index }))
    .sort((left, right) => {
      const byMemory = right.summary.knownMemoryBytes - left.summary.knownMemoryBytes
      return byMemory !== 0 ? byMemory : left.index - right.index
    })
    .map((entry) => entry.summary)
}

function summarize(rows: ProcessTreeRow[]): ProcessTreeSummary {
  const firstRow = rows[0]
  if (firstRow === undefined) throw new Error('a process tree summary needs at least one row')
  let knownMemoryBytes = 0
  let hasUnreportedMemory = false
  for (const row of rows) {
    // `null` is "the driver would not say", which is not "0 B": an unreported row makes the
    // sum a lower bound rather than silently shrinking the tree.
    if (row.process.used_device_memory_bytes === null) hasUnreportedMemory = true
    else knownMemoryBytes += row.process.used_device_memory_bytes
  }
  const containers = new Set(rows.map((row) => row.process.container_name))
  const sharedContainerName =
    containers.size === 1 ? (rows[0]?.process.container_name ?? null) : null
  const replicaRow = rows.find((row) => row.process.inference_service_replica_id !== null)
  return {
    root: firstRow.process,
    rows,
    knownMemoryBytes,
    hasUnreportedMemory,
    sharedContainerName,
    replicaId: replicaRow?.process.inference_service_replica_id ?? null,
  }
}
