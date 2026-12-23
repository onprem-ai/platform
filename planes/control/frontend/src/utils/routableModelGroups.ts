/**
 * What the API gateway can serve right now, read from the inference-service
 * inventory, grouped for display.
 *
 * This is the one place that groups the inventory into "the model names a client can
 * call" -- the /apis page, the integration menu and the playground all read it, so
 * the grouping cannot differ between surfaces. Every judgement in it is the control
 * plane's: each replica's deploy stage and its reason (`deploy_stage`,
 * `deploy_stage_reason`) and each model name's availability, reason and counts
 * (`routing_models_by_id`). This module only groups and carries them; it decides
 * nothing.
 *
 * A model name is a routing label, never an identity: one name may be served by several
 * inference services and several replicas, so the rows here are names with counts, and
 * the actions on a row still carry the inference service ids underneath.
 *
 * An inference service deployed without a model name is reachable only through the
 * inference API tunnel by its inference service id; those are listed separately and
 * never given an invented name.
 */

import type {
  InferenceNodeInferenceServiceReplicaInventory,
  InferenceServiceInventorySnapshot,
  InferenceServiceReplicaView,
  ReplicaDeployStage,
  RoutingModelAvailability,
} from '@/stores/liveStats'
import { describeInferenceServiceReplicaPhase } from '@/utils/inferenceServiceReplicaPhases'

/** One replica of one inference service, as a model row needs to see it. */
export interface RoutableModelReplica {
  inferenceServiceReplicaId: string
  inferenceServiceId: string
  inferenceNodeId: string
  inferenceNodeDisplayName: string
  /** The deploy profile it was deployed from, by its pair: a catalog and its draft
   * share paths. */
  /** null when the profile was sent with the deploy and is in no catalog. */
  modelCatalogId: string | null
  deployProfilePath: string
  /** Operator phase label, the one the observation table already uses. */
  phaseLabel: string
  /** The control plane's deploy stage. */
  deployStage: ReplicaDeployStage
  /** The stage's reason, as the control plane worded it; null when serving. */
  deployStageReason: string | null
  /** The control plane's verdict: true exactly when the stage is SERVING. */
  serving: boolean
}

/** One model name clients can ask for, with everything answering it. */
export interface RoutableModelGroup {
  routingModelId: string
  replicas: RoutableModelReplica[]
  inferenceServiceIds: string[]
  /** Inference services with at least one serving replica: the services column
   * reads "x/y serving" on the same convention as the replicas column. */
  servingInferenceServiceCount: number
  /** The paths of the deploy profiles answering this name, for display. */
  deployProfilePaths: string[]
  /** The deploy profiles answering this name, each by its catalog and its path: what a
   * lookup in the deploy profile list takes. */
  deployProfiles: { modelCatalogId: string; deployProfilePath: string }[]
  inferenceNodes: { inferenceNodeId: string; displayName: string }[]
  /** The control plane's availability for this name. */
  availability: RoutingModelAvailability
  /** The availability's reason, as the control plane worded it; null when SERVING. */
  availabilityReason: string | null
  servingReplicaCount: number
  /** At least one replica's inference node is lost. */
  inferenceNodeLost: boolean
  /** At least one replica serves: a client sending this name gets an answer. */
  serving: boolean
}

/** One inference service with no model name, reachable only by its service id. */
export interface ServiceAddressedInferenceService {
  inferenceServiceId: string
  /** The deploy profile it was deployed from, by its pair. */
  /** null when the profile was sent with the deploy and is in no catalog. */
  modelCatalogId: string | null
  deployProfilePath: string
  replicas: RoutableModelReplica[]
  inferenceNodes: { inferenceNodeId: string; displayName: string }[]
  /** The path a client addresses this service by, as the control plane sent it;
   * null when none was recorded. */
  debugServicePath: string | null
}

export interface RoutableModelsView {
  modelGroups: RoutableModelGroup[]
  serviceAddressed: ServiceAddressedInferenceService[]
}

function replicaView(
  replica: InferenceServiceReplicaView,
  node: InferenceNodeInferenceServiceReplicaInventory,
): RoutableModelReplica {
  return {
    inferenceServiceReplicaId: replica.inference_service_replica_id,
    inferenceServiceId: replica.inference_service_id,
    inferenceNodeId: node.inference_node_id,
    inferenceNodeDisplayName: node.display_name,
    modelCatalogId: replica.model_catalog_id,
    deployProfilePath: replica.deploy_profile_path,
    phaseLabel: describeInferenceServiceReplicaPhase(replica.phase).label,
    // The control plane's stage, rendered not re-derived.
    deployStage: replica.deploy_stage,
    deployStageReason: replica.deploy_stage_reason,
    serving: replica.serving,
  }
}

/** Every model name and name-less service in the inventory, sorted for a stable table.
 *
 * `null` (no snapshot yet) is an empty view rather than an error: a caller distinguishes
 * "not loaded yet" from "nothing deployed" by whether it has a snapshot at all, which
 * is the same distinction the store's null-vs-empty convention already makes.
 */
export function routableModelsView(snapshot: InferenceServiceInventorySnapshot | null): RoutableModelsView {
  /** A model row while its replicas are collected; the control plane's availability
   * is joined once every replica is in. */
  type GroupDraft = Omit<
    RoutableModelGroup,
    | 'servingInferenceServiceCount'
    | 'availability'
    | 'availabilityReason'
    | 'servingReplicaCount'
    | 'inferenceNodeLost'
    | 'serving'
  >
  const groups = new Map<string, GroupDraft>()
  const serviceAddressed: ServiceAddressedInferenceService[] = []

  for (const node of Object.values(snapshot?.inference_nodes_by_id ?? {})) {
    for (const replica of Object.values(node.inference_service_replicas_by_id)) {
      const view = replicaView(replica, node)
      if (replica.routing_model_id === null) {
        const existing = serviceAddressed.find(
          (service) => service.inferenceServiceId === replica.inference_service_id,
        )
        if (existing === undefined) {
          serviceAddressed.push({
            inferenceServiceId: replica.inference_service_id,
            modelCatalogId: replica.model_catalog_id,
            deployProfilePath: replica.deploy_profile_path,
            replicas: [view],
            inferenceNodes: [
              { inferenceNodeId: node.inference_node_id, displayName: node.display_name },
            ],
            debugServicePath: replica.debug_service_path,
          })
        } else {
          existing.replicas.push(view)
          if (
            !existing.inferenceNodes.some(
              (entry) => entry.inferenceNodeId === node.inference_node_id,
            )
          ) {
            existing.inferenceNodes.push({
              inferenceNodeId: node.inference_node_id,
              displayName: node.display_name,
            })
          }
        }
        continue
      }
      const group: GroupDraft = groups.get(replica.routing_model_id) ?? {
        routingModelId: replica.routing_model_id,
        replicas: [],
        inferenceServiceIds: [],
        deployProfilePaths: [],
        deployProfiles: [],
        inferenceNodes: [],
      }
      group.replicas.push(view)
      if (!group.inferenceServiceIds.includes(view.inferenceServiceId)) {
        group.inferenceServiceIds.push(view.inferenceServiceId)
      }
      if (!group.deployProfilePaths.includes(view.deployProfilePath)) {
        group.deployProfilePaths.push(view.deployProfilePath)
      }
      const modelCatalogId = view.modelCatalogId
      if (
        modelCatalogId !== null
        && !group.deployProfiles.some(
          (profile) =>
            profile.modelCatalogId === modelCatalogId && profile.deployProfilePath === view.deployProfilePath,
        )
      ) {
        group.deployProfiles.push({ modelCatalogId, deployProfilePath: view.deployProfilePath })
      }
      if (!group.inferenceNodes.some((entry) => entry.inferenceNodeId === view.inferenceNodeId)) {
        group.inferenceNodes.push({
          inferenceNodeId: view.inferenceNodeId,
          displayName: view.inferenceNodeDisplayName,
        })
      }
      groups.set(replica.routing_model_id, group)
    }
  }

  const modelGroups: RoutableModelGroup[] = []
  for (const group of groups.values()) {
    // The control plane carries every model name a replica carries; one it does not
    // carry is not drawn rather than given an availability it never stated.
    const model = snapshot?.routing_models_by_id[group.routingModelId]
    if (model === undefined) continue
    const servingInferenceServiceIds = new Set(
      group.replicas.filter((replica) => replica.serving).map((replica) => replica.inferenceServiceId),
    )
    modelGroups.push({
      ...group,
      servingInferenceServiceCount: servingInferenceServiceIds.size,
      availability: model.availability,
      availabilityReason: model.availability_reason,
      servingReplicaCount: model.serving_replica_count,
      inferenceNodeLost: model.inference_node_lost,
      serving: model.serving_replica_count > 0,
    })
  }
  modelGroups.sort((left, right) => left.routingModelId.localeCompare(right.routingModelId))
  serviceAddressed.sort((left, right) => left.inferenceServiceId.localeCompare(right.inferenceServiceId))
  return { modelGroups, serviceAddressed }
}
