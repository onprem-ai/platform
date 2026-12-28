/**
 * The Deployments page's rows: every inference service with its replicas, read from the
 * `inference_service_inventory` snapshot the control plane pushes.
 *
 * The control plane decides every state (availability, deploy stage, their reasons);
 * this module only gathers a service's replicas, which the snapshot keeps per inference
 * node, into one row, and orders the rows for a stable table.
 */
import type {
  InferenceServiceInventorySnapshot,
  ReplicaDeployStage,
  RoutingModelAvailabilityView,
} from '@/stores/liveStats'

/** One GPU a replica holds, with the VRAM it booked there at deploy. */
export interface DeploymentGpu {
  gpuUuid: string
  vramAllocatedBytes: number
}

/** One replica of a deployment: where it runs and how far it is. */
export interface DeploymentReplica {
  inferenceServiceReplicaId: string
  inferenceNodeId: string
  inferenceNodeDisplayName: string
  gpus: DeploymentGpu[]
  /** The control plane's deploy stage and its reason (null exactly when serving). */
  deployStage: ReplicaDeployStage
  deployStageReason: string | null
  serving: boolean
  requestedAt: string
  /** When an operator removed the replica; null while it is wanted. A removed replica
   * stays listed until its inference node has stopped it. */
  removalRequestedAt: string | null
}

/** One deployment: an inference service with every replica it has. */
export interface Deployment {
  inferenceServiceId: string
  /** The model name clients send; null for a service that answers only to its id. */
  routingModelId: string | null
  /** The deploy profile it was deployed from, by its pair. */
  /** null when the profile was sent with the deploy and is in no catalog. */
  modelCatalogId: string | null
  deployProfilePath: string
  /** Each distinct catalog commit its replicas were deployed at, in the replicas'
   * order: one today, and more than one only while replicas of one service differ.
   * Empty for a service deployed before revisions were recorded. */
  modelCatalogRevisionIds: string[]
  /** Whether the profile in its catalog changed since it was deployed; null when the
   * catalog no longer lists it. */
  deployProfileChangedSinceDeploy: boolean | null
  /** Whether it runs its profile with files the operator replaced at deploy. */
  deployProfileEdited: boolean
  /** Why redeploy is not available, as the control plane says it; null when it is. */
  redeployUnavailableReason: string | null
  /** The model name's availability as the control plane states it; null for a service
   * without a model name, which has none. */
  availability: RoutingModelAvailabilityView | null
  replicas: DeploymentReplica[]
  servingReplicaCount: number
  /** When the first of its replicas was requested: when the deployment began. */
  deployedAt: string
}

/** The deployment's name for an operator: its model name, or its id without one. */
export function deploymentName(deployment: Deployment): string {
  return deployment.routingModelId ?? `service ${deployment.inferenceServiceId}`
}

function replicaCount(count: number): string {
  return count === 1 ? '1 replica' : `${count} replicas`
}

/** What undeploying or restarting the named replicas does, one sentence or two per
 * deployment they belong to: what happens to them, and what the deployment keeps. A
 * replica already being removed is not counted as kept. */
export function describeReplicaAction(
  kind: 'undeploy' | 'restart',
  deployments: Deployment[],
  inferenceServiceReplicaIds: string[],
): string[] {
  const named = new Set(inferenceServiceReplicaIds)
  return deployments.flatMap((deployment) => {
    const wanted = deployment.replicas.filter((replica) => replica.removalRequestedAt === null)
    const acted = wanted.filter((replica) => named.has(replica.inferenceServiceReplicaId))
    if (acted.length === 0) return []
    const kept = wanted.filter((replica) => !named.has(replica.inferenceServiceReplicaId))
    const name = deploymentName(deployment)
    const servers = [...new Set(acted.map((replica) => replica.inferenceNodeDisplayName))].join(', ')
    const what = `${name}: ${replicaCount(acted.length)} on ${servers} ${acted.length === 1 ? 'is' : 'are'} `
      + (kind === 'undeploy' ? 'stopped and removed.' : 'stopped and started again.')
    if (kept.length > 0) {
      const serving = kept.filter((replica) => replica.serving).length
      return [`${what} The deployment keeps ${replicaCount(kept.length)}, ${serving} serving now.`]
    }
    return [
      kind === 'undeploy'
        ? `${what} No replica is left: the whole deployment is undeployed, and clients can no longer reach the model through it.`
        : `${what} No other replica is left to answer: requests fail until one has loaded the model again.`,
    ]
  })
}

/** Every deployment in the snapshot: named models first, by name, then services without
 * a name, by id; each deployment's replicas by server name. */
export function deploymentsOf(snapshot: InferenceServiceInventorySnapshot): Deployment[] {
  const byService = new Map<string, Deployment>()
  for (const node of Object.values(snapshot.inference_nodes_by_id)) {
    for (const replica of Object.values(node.inference_service_replicas_by_id)) {
      const view: DeploymentReplica = {
        inferenceServiceReplicaId: replica.inference_service_replica_id,
        inferenceNodeId: node.inference_node_id,
        inferenceNodeDisplayName: node.display_name,
        gpus: replica.desired_gpu_allocations.map((gpu) => ({
          gpuUuid: gpu.gpu_uuid,
          vramAllocatedBytes: gpu.vram_allocated_bytes,
        })),
        deployStage: replica.deploy_stage,
        deployStageReason: replica.deploy_stage_reason,
        serving: replica.serving,
        requestedAt: replica.requested_at,
        removalRequestedAt: replica.removal_requested_at,
      }
      const existing = byService.get(replica.inference_service_id)
      if (existing === undefined) {
        byService.set(replica.inference_service_id, {
          inferenceServiceId: replica.inference_service_id,
          routingModelId: replica.routing_model_id,
          modelCatalogId: replica.model_catalog_id,
          deployProfilePath: replica.deploy_profile_path,
          modelCatalogRevisionIds: replica.model_catalog_revision_id === null ? [] : [replica.model_catalog_revision_id],
          deployProfileChangedSinceDeploy: replica.deploy_profile_changed_since_deploy,
          deployProfileEdited: replica.deploy_profile_edited,
          redeployUnavailableReason: replica.redeploy_unavailable_reason,
          availability: replica.routing_model_id === null
            ? null
            : snapshot.routing_models_by_id[replica.routing_model_id] ?? null,
          replicas: [view],
          servingReplicaCount: view.serving ? 1 : 0,
          deployedAt: view.requestedAt,
        })
      } else {
        existing.replicas.push(view)
        if (
          replica.model_catalog_revision_id !== null
          && !existing.modelCatalogRevisionIds.includes(replica.model_catalog_revision_id)
        ) {
          existing.modelCatalogRevisionIds.push(replica.model_catalog_revision_id)
        }
        if (view.serving) existing.servingReplicaCount += 1
        if (view.requestedAt < existing.deployedAt) existing.deployedAt = view.requestedAt
      }
    }
  }
  const deployments = [...byService.values()]
  for (const deployment of deployments) {
    deployment.modelCatalogRevisionIds.sort((left, right) => left.localeCompare(right))
    deployment.replicas.sort((left, right) =>
      left.inferenceNodeDisplayName.localeCompare(right.inferenceNodeDisplayName)
      || left.inferenceServiceReplicaId.localeCompare(right.inferenceServiceReplicaId),
    )
  }
  return deployments.sort((left, right) => {
    if ((left.routingModelId === null) !== (right.routingModelId === null)) {
      return left.routingModelId === null ? 1 : -1
    }
    return (left.routingModelId ?? left.inferenceServiceId)
      .localeCompare(right.routingModelId ?? right.inferenceServiceId)
      || left.inferenceServiceId.localeCompare(right.inferenceServiceId)
  })
}
