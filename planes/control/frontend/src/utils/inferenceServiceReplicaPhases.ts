/**
 * Pure helpers over the `inference_service_inventory` live payload.
 *
 * Phases arrive as protobuf enum names (`INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING`).
 * This module is the single place that turns one into the operator label the spec's
 * Slice 3 observation table defines, and the single place that derives the per-node
 * and per-catalog-entry views the server card and the Models page show. Operator
 * wording: the workload is an "inference service", one running copy of it is a
 * "replica", it runs on an "inference node" and holds "GPUs".
 */
import type {
  ContainerStatusView,
  InferenceServiceInventorySnapshot,
  InferenceServiceReplicaView,
  PortAllocationView,
} from '@/stores/liveStats'
import { describeDeployStage } from '@/utils/deployStages'
import { deployProfileKey } from '@/utils/modelCatalogDeployProfiles'
import { PILL_AMBER, PILL_DESTRUCTIVE, PILL_NEUTRAL, PILL_PRIMARY } from '@/utils/statusPill'

const PHASE_PREFIX = 'INFERENCE_SERVICE_REPLICA_PHASE_'
const CONTAINER_STATE_PREFIX = 'CONTAINER_STATE_'
const CONTAINER_HEALTH_PREFIX = 'CONTAINER_HEALTH_'

/** The two `ExecutionClass` names. A container replica needs a container inference
 * node; the control plane answers anything else with a 422, and the deploy page
 * says so before the operator earns it. They live here, with the rest of the
 * inference-service vocabulary, so application code and test fixtures share one
 * definition -- app code must never import from `src/testing/`.
 */
export const CONTAINER_EXECUTION_CLASS = 'EXECUTION_CLASS_CONTAINER'
export const DIRECT_PROCESS_EXECUTION_CLASS = 'EXECUTION_CLASS_DIRECT_PROCESS'

export interface InferenceServiceReplicaPhasePresentation {
  /** Operator-facing pill text, from the spec's observation table. */
  label: string
  /** Tailwind classes for the pill. */
  pillClass: string
  /** The inference node is working on this replica; a spinner belongs next to it. */
  inProgress: boolean
  /** Terminal failure; the complete error text and Retry belong next to it. */
  failed: boolean
}

/** The phases the contract defines, in the order an operator meets them. The
 * order is what the in-progress assertion and any phase list render from.
 */
export const INFERENCE_SERVICE_REPLICA_PHASE_NAMES = [
  'INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED',
  'INFERENCE_SERVICE_REPLICA_PHASE_PENDING',
  'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING',
  'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED',
  'INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING',
  'INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS',
  'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR',
  'INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM',
  'INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING',
  'INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING',
  'INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING',
  'INFERENCE_SERVICE_REPLICA_PHASE_READY',
  'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING',
  'INFERENCE_SERVICE_REPLICA_PHASE_STOPPED',
  'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
] as const

export type InferenceServiceReplicaPhaseName =
  (typeof INFERENCE_SERVICE_REPLICA_PHASE_NAMES)[number]

export const READY_PHASE: InferenceServiceReplicaPhaseName =
  'INFERENCE_SERVICE_REPLICA_PHASE_READY'
export const FAILED_PHASE: InferenceServiceReplicaPhaseName =
  'INFERENCE_SERVICE_REPLICA_PHASE_FAILED'
export const STOPPING_PHASE: InferenceServiceReplicaPhaseName =
  'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING'
export const STOPPED_PHASE: InferenceServiceReplicaPhaseName =
  'INFERENCE_SERVICE_REPLICA_PHASE_STOPPED'

const PRESENTATION_BY_PHASE: Record<
  InferenceServiceReplicaPhaseName,
  InferenceServiceReplicaPhasePresentation
> = {
  // The node reported a phase this frontend's contract copy does not name. It is not
  // waiting its turn and it has not failed; say so rather than guessing.
  INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED: {
    label: 'Unknown', pillClass: PILL_NEUTRAL, inProgress: false, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_PENDING: {
    label: 'Queued', pillClass: PILL_NEUTRAL, inProgress: true, failed: false,
  },
  // Everything the replica needs before it starts, fetched in parallel: the
  // deployment plan, the model weights and the container image. The label names no
  // one of them: the node's status message underneath says which one it waits for,
  // and why when a fetch fails.
  INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING: {
    label: 'Preparing',
    pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  // Every unready weight or image is FAILED: no automatic retry moves any of them,
  // so the wait is stuck, not working — no spinner. The status message underneath
  // carries each dependency's complete reason and what resolves it.
  INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED: {
    label: 'Blocked',
    pillClass: PILL_AMBER, inProgress: false, failed: false,
  },
  // The fallback pull, when an image reported ready has vanished from the daemon.
  // Expected work: the in-progress colour, never the amber of a stuck wait.
  INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING: {
    label: 'Pulling image', pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  // Every download is ready; another replica's start holds the GPUs this replica
  // needs. It lasts as long as that start, which its own time limits bound.
  INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS: {
    label: 'Waiting for GPUs', pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  // The predecessor on these GPUs is still serving until its containers are gone.
  INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR: {
    label: 'Stopping previous replica', pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM: {
    label: 'Freeing GPU memory', pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING: {
    label: 'Starting containers', pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING: {
    label: 'Loading model', pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING: {
    label: 'Starting inference engine', pillClass: PILL_PRIMARY, inProgress: true, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_READY: {
    label: 'Running', pillClass: PILL_PRIMARY, inProgress: false, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_STOPPING: {
    label: 'Stopping', pillClass: PILL_NEUTRAL, inProgress: true, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_STOPPED: {
    label: 'Stopped', pillClass: PILL_NEUTRAL, inProgress: false, failed: false,
  },
  INFERENCE_SERVICE_REPLICA_PHASE_FAILED: {
    label: 'Failed', pillClass: PILL_DESTRUCTIVE, inProgress: false, failed: true,
  },
}

/** The tail of an enum name as lower-case words: a control plane newer than this
 * frontend still shows the operator what it said, rather than nothing. Exported
 * because the gateway-route and connection phases need exactly the same treatment,
 * and one spelling of "turn an enum name into words" is worth keeping.
 */
export function verbatimEnumWords(name: string, prefix: string): string {
  const tail = name.startsWith(prefix) ? name.slice(prefix.length) : name
  return tail.toLowerCase().replace(/_/g, ' ')
}

function verbatimLabel(phase: string): string {
  const words = verbatimEnumWords(phase, PHASE_PREFIX)
  return words.charAt(0).toUpperCase() + words.slice(1)
}

/** How one `InferenceServiceReplicaPhase` name is shown to an operator. */
export function describeInferenceServiceReplicaPhase(
  phase: string,
): InferenceServiceReplicaPhasePresentation {
  const known = (PRESENTATION_BY_PHASE as Record<string, InferenceServiceReplicaPhasePresentation>)[
    phase
  ]
  if (known !== undefined) return known
  return { label: verbatimLabel(phase), pillClass: PILL_NEUTRAL, inProgress: false, failed: false }
}

/** `ContainerState` enum name to the word an operator reads. Docker's own
 * vocabulary, which is what the node reports and what `docker ps` would show.
 */
export const CONTAINER_STATE_LABELS: Record<string, string> = {
  CONTAINER_STATE_UNSPECIFIED: 'unknown',
  CONTAINER_STATE_CREATED: 'created',
  CONTAINER_STATE_RUNNING: 'running',
  CONTAINER_STATE_RESTARTING: 'restarting',
  CONTAINER_STATE_EXITED: 'exited',
  CONTAINER_STATE_DEAD: 'dead',
}

/** `ContainerHealth` enum name to the word an operator reads. */
export const CONTAINER_HEALTH_LABELS: Record<string, string> = {
  CONTAINER_HEALTH_UNSPECIFIED: 'unknown',
  CONTAINER_HEALTH_STARTING: 'starting',
  CONTAINER_HEALTH_HEALTHY: 'healthy',
  CONTAINER_HEALTH_UNHEALTHY: 'unhealthy',
}

/** One container of a replica as its three facts in a fixed order, each its own
 * part: the container's name, its state, and the result of its own health check --
 * `inference - running - healthy`, `inference - exited (code 1) after 2 restarts - no
 * health check`. The fixed slots are what make the line readable: an operator knows
 * which word answers which question. Enum names never reach this string; a name from
 * a newer control plane becomes its own lower-case words rather than vanishing.
 */
export function describeContainerStatus(container: ContainerStatusView): string {
  let state = CONTAINER_STATE_LABELS[container.state]
    ?? verbatimEnumWords(container.state, CONTAINER_STATE_PREFIX)
  if (container.state === 'CONTAINER_STATE_EXITED' && container.exit_code !== 0) {
    state += ` (code ${container.exit_code})`
  }
  if (container.restart_count > 0) {
    const restarts = container.restart_count
    state += ` after ${restarts} ${restarts === 1 ? 'restart' : 'restarts'}`
  }
  // A container with no health check reports UNSPECIFIED; saying so keeps the slot
  // filled with the truth rather than an "unknown" that would read as a problem.
  const health = container.health === 'CONTAINER_HEALTH_UNSPECIFIED'
    ? 'no health check'
    : CONTAINER_HEALTH_LABELS[container.health]
      ?? verbatimEnumWords(container.health, CONTAINER_HEALTH_PREFIX)
  return [container.name, state, health].join(' - ')
}

export function isInferenceServiceReplicaRunning(replica: InferenceServiceReplicaView): boolean {
  return replica.phase === READY_PHASE
}

/** Externally serving: the control plane's verdict, rendered not re-derived. True
 * exactly when the control plane's deploy stage is SERVING, which is stricter than
 * locally running -- the node's session lease is live, the API gateway accepted the
 * route, the node's connection to the gateway is up, and the service's test requests
 * pass -- and it is computed once where those facts live, so every surface agrees. */
export function isInferenceServiceReplicaServing(replica: InferenceServiceReplicaView): boolean {
  return replica.serving
}

export function hasInferenceServiceReplicaFailed(replica: InferenceServiceReplicaView): boolean {
  return describeInferenceServiceReplicaPhase(replica.phase).failed
}

/** One published port as an operator reads it: `8000 → 127.0.0.1:38123`, the port
 * inside the container, then the address it is published on, on the inference node.
 */
export function describePortAllocation(port: PortAllocationView): string {
  return `${port.container_port} → ${port.host_address}:${port.host_port}`
}

/** Who a published port is for, by its exposure: the API gateway's target, a port the
 * control plane reaches through the node's connection, or a port for local diagnostics on
 * the inference node. Null when the exposure names none of them.
 */
export function portAllocationAudience(port: PortAllocationView): string | null {
  if (port.exposure === 'INGRESS_EXPOSURE_GATEWAY') return 'API gateway traffic'
  if (port.exposure === 'INGRESS_EXPOSURE_BYTE_STREAM') return 'control plane connections'
  if (port.exposure === 'INGRESS_EXPOSURE_HOST_LOCAL') return 'local diagnostics'
  return null
}

/** The complete sanitized failure text, or null. Never shortened by a caller. */
export function inferenceServiceReplicaErrorMessage(
  replica: InferenceServiceReplicaView,
): string | null {
  return replica.error === null ? null : replica.error.message
}

/** The container's last log output the inference node sent with this
 * replica's failure, drawn as log output under the failure's sentence; null
 * when the failure carries none (a log that could not be read is said in the
 * sentence itself).
 */
export function inferenceServiceReplicaLogOutput(
  replica: InferenceServiceReplicaView,
): string | null {
  const logOutput = replica.error?.context['log_output']
  return typeof logOutput === 'string' && logOutput !== '' ? logOutput : null
}

/** The id of the error report the inference node wrote for exactly this
 * replica's failure, when it wrote one; null when it did not. The id rides
 * the failure's own error context, written by the same failure handling that
 * minted the report, so it always names the report of exactly the failure
 * shown beside it — never the report of a newer or older one.
 */
export function inferenceServiceReplicaErrorReportId(
  replica: InferenceServiceReplicaView,
): string | null {
  const errorReportId = replica.error?.context['error_report_id']
  return typeof errorReportId === 'string' && errorReportId !== '' ? errorReportId : null
}

/** One inference node's replicas, oldest request first so a predecessor being
 * stopped stays above the successor that is starting.
 */
export function inferenceServiceReplicasOnInferenceNode(
  snapshot: InferenceServiceInventorySnapshot | null,
  inferenceNodeId: string,
): InferenceServiceReplicaView[] {
  const inventory = snapshot?.inference_nodes_by_id[inferenceNodeId]
  if (inventory === undefined) return []
  return Object.values(inventory.inference_service_replicas_by_id).sort((left, right) => {
    if (left.requested_at !== right.requested_at) {
      return left.requested_at < right.requested_at ? -1 : 1
    }
    return left.inference_service_replica_id.localeCompare(right.inference_service_replica_id)
  })
}

/** Per-deploy-profile aggregate across every inference node, the shape the Models
 * page renders. A node appears in exactly one of the four lists, and at most once
 * there: one inference node can run several services of the same deploy profile, and
 * naming it once per replica would read as several nodes.
 */
export interface DeployProfileDeploymentState {
  /** Nodes running a replica that is being brought up. */
  deployingOn: DeployProfileNodeReference[]
  /** Nodes running a replica of the profile. */
  deployedOn: DeployProfileNodeReference[]
  /** Nodes where a replica of the profile failed, with the complete reason. */
  failedOn: (DeployProfileNodeReference & { message: string })[]
  /** Nodes where a replica is Blocked, Unavailable or Stopping (the control plane's
   * deploy stage) -- none of which is "deploying" or "deployed", so lumping it into
   * either bucket would show a spinner and "Deploying..." for a replica that waits
   * for an operator, is broken, or is winding down. `phaseLabel` is the stage's label.
   */
  otherOn: (DeployProfileNodeReference & { phaseLabel: string })[]
}

/** One inference node in a deploy profile's deployment state.
 *
 * `replicaCount` is how many replicas of the profile run there: an operator can
 * deploy one deploy profile as several services, and a card that named the node
 * once per replica would read as several nodes.
 */
export interface DeployProfileNodeReference {
  inferenceNodeId: string
  inferenceNodeDisplayName: string
  replicaCount: number
}

const FAILED_WITHOUT_MESSAGE =
  'The inference node reported the replica as failed without an error message'

/** Which of the four buckets one replica belongs in. */
type DeploymentBucket = 'deployingOn' | 'deployedOn' | 'failedOn' | 'otherOn'

/** The bucket is the control plane's deploy stage, never a judgement of this
 * frontend's own: Preparing and Starting are deploying, Serving is deployed, Failed is
 * failed, and Blocked, Unavailable and Stopping are named by their stage. */
function deploymentBucketForReplica(replica: InferenceServiceReplicaView): DeploymentBucket {
  switch (replica.deploy_stage) {
    case 'FAILED':
      return 'failedOn'
    case 'SERVING':
    case 'SATURATED':
      // A saturated replica serves clients, at its capacity.
      return 'deployedOn'
    case 'PREPARING':
    case 'STARTING':
      return 'deployingOn'
    default:
      return 'otherOn'
  }
}

/** Where every deploy profile is deployed, keyed by `deployProfileKey(model_catalog_id,
 * deploy_profile_path)`: a catalog and its draft share paths, so a path alone would mix
 * the two. */
export function deploymentStateByDeployProfile(
  snapshot: InferenceServiceInventorySnapshot | null,
): Map<string, DeployProfileDeploymentState> {
  const byDeployProfileId = new Map<string, DeployProfileDeploymentState>()
  if (snapshot === null) return byDeployProfileId
  // Replicas are grouped per (profile, inference node, bucket) so a node holding two
  // services of one profile is named once, with a count, instead of twice.
  const entriesByNode = new Map<string, DeployProfileDeploymentEntry>()
  for (const inventory of Object.values(snapshot.inference_nodes_by_id)) {
    for (const replica of Object.values(inventory.inference_service_replicas_by_id)) {
      // A profile in no catalog has no row on the Models page to show a deployment on.
      if (replica.model_catalog_id === null) continue
      const bucket = deploymentBucketForReplica(replica)
      const profileKey = deployProfileKey(replica.model_catalog_id, replica.deploy_profile_path)
      const key = `${profileKey}\u0000${inventory.inference_node_id}\u0000${bucket}`
      let entry = entriesByNode.get(key)
      if (entry === undefined) {
        entry = {
          inferenceNodeId: inventory.inference_node_id,
          inferenceNodeDisplayName: inventory.display_name,
          replicaCount: 0,
          message: null,
          phaseLabel: null,
          bucket,
          deployProfileKey: profileKey,
        }
        entriesByNode.set(key, entry)
      }
      entry.replicaCount += 1
      if (bucket === 'failedOn') {
        // Several failed replicas on one node: every complete reason is kept, one per line.
        const message = inferenceServiceReplicaErrorMessage(replica) ?? FAILED_WITHOUT_MESSAGE
        entry.message = entry.message === null ? message : `${entry.message}\n${message}`
      }
      if (bucket === 'otherOn') {
        // The control plane's stage, in its own label: Blocked, Unavailable, Stopping.
        entry.phaseLabel = describeDeployStage(replica.deploy_stage).label
      }
    }
  }
  for (const entry of entriesByNode.values()) {
    let state = byDeployProfileId.get(entry.deployProfileKey)
    if (state === undefined) {
      state = { deployingOn: [], deployedOn: [], failedOn: [], otherOn: [] }
      byDeployProfileId.set(entry.deployProfileKey, state)
    }
    const reference: DeployProfileNodeReference = {
      inferenceNodeId: entry.inferenceNodeId,
      inferenceNodeDisplayName: entry.inferenceNodeDisplayName,
      replicaCount: entry.replicaCount,
    }
    if (entry.bucket === 'failedOn') {
      state.failedOn.push({ ...reference, message: entry.message ?? FAILED_WITHOUT_MESSAGE })
    } else if (entry.bucket === 'otherOn') {
      state.otherOn.push({ ...reference, phaseLabel: entry.phaseLabel ?? 'Unknown phase' })
    } else {
      state[entry.bucket].push(reference)
    }
  }
  for (const state of byDeployProfileId.values()) {
    for (const references of [
      state.deployingOn,
      state.deployedOn,
      state.failedOn,
      state.otherOn,
    ]) {
      references.sort((left, right) =>
        left.inferenceNodeDisplayName.localeCompare(right.inferenceNodeDisplayName),
      )
    }
  }
  return byDeployProfileId
}

/** One (profile, inference node, bucket) group while the aggregate is built. */
interface DeployProfileDeploymentEntry {
  inferenceNodeId: string
  inferenceNodeDisplayName: string
  replicaCount: number
  /** Complete failure text, kept per line while several replicas fail. */
  message: string | null
  phaseLabel: string | null
  bucket: DeploymentBucket
  /** `deployProfileKey` of the replica's catalog and path. */
  deployProfileKey: string
}
