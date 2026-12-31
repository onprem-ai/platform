/** Command-oriented HTTP calls for inference nodes and their model artifacts. */
import axios from 'axios'

export const INFERENCE_NODES_COMMAND_PATH = '/api/v1/inference-nodes'

/** One cached file set on one inference node: a model weight or a set of benchmark
 * files. */
export interface CachedFileSetCommandTarget {
  inference_node_id: string
  provider: string
  cache_key: string
}

export interface ModelImageCommandTarget {
  inference_node_id: string
  model_image_id: string
}

export async function listInferenceNodeModelArtifacts<T>(
  inferenceNodeId: string,
): Promise<T> {
  const response = await axios.get<T>(
    `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/list`,
    { params: { inference_node_id: inferenceNodeId } },
  )
  return response.data
}

/** Download one deploy profile's weights and images on one node. The profile
 * is named by its catalog and id: an id is unique only within its catalog. A
 * null catalog is the default one, for a listing that carried none. */
export async function requestModelArtifactDownload(
  inferenceNodeId: string,
  modelCatalogId: string | null,
  deployProfilePath: string,
): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/request-download`, {
    inference_node_id: inferenceNodeId,
    ...(modelCatalogId === null ? {} : { model_catalog_id: modelCatalogId }),
    deploy_profile_path: deployProfilePath,
  })
}

/** What every removal answers: the node deletes the files at
 * desired_state_revision, not before. */
interface RemovalResult {
  /** The size the node last reported for it; null when it never downloaded it. */
  expected_freed_bytes: number | null
  /** The desired state revision without it. */
  desired_state_revision: number
}

/** Mirrors `CachedFileSetRemovalResponse`. */
export interface CachedFileSetRemovalResult extends RemovalResult {
  provider: string
  cache_key: string
}

/** Mirrors `ModelImageRemovalResponse`. */
export interface ModelImageRemovalResult extends RemovalResult {
  model_image_id: string
}

export async function removeCachedFileSet(
  target: CachedFileSetCommandTarget,
): Promise<CachedFileSetRemovalResult> {
  const response = await axios.post<CachedFileSetRemovalResult>(
    `${INFERENCE_NODES_COMMAND_PATH}/cached-file-sets/remove`,
    target,
  )
  return response.data
}

export async function retryCachedFileSet(target: CachedFileSetCommandTarget): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/cached-file-sets/retry`, target)
}

export async function removeModelImage(
  target: ModelImageCommandTarget,
): Promise<ModelImageRemovalResult> {
  const response = await axios.post<ModelImageRemovalResult>(
    `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/model-images/remove`,
    target,
  )
  return response.data
}

/** Mirrors `DeployProfileArtifactsRemoveResponse`. */
export interface DeployProfileArtifactsRemoveResult {
  /** Removed from the node: no other deploy profile needed them. */
  removed_model_weight_keys: string[]
  removed_model_image_ids: string[]
  /** Kept, because another deploy profile on the node needs them too. */
  kept_model_weight_keys: string[]
  kept_model_image_ids: string[]
}

/** Delete one deploy profile's downloads on one node: its weights and images go,
 * except those another deploy profile on the node needs too. Refused while the profile
 * is deployed there. */
export async function removeDeployProfileArtifacts(target: {
  inference_node_id: string
  model_catalog_id: string
  deploy_profile_path: string
}): Promise<DeployProfileArtifactsRemoveResult> {
  const response = await axios.post<DeployProfileArtifactsRemoveResult>(
    `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/deploy-profiles/remove`,
    target,
  )
  return response.data
}

export async function retryModelImage(target: ModelImageCommandTarget): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/model-images/retry`, target)
}

/** Pause one cached file set's download: the node stops it and keeps what it has,
 * and the next queued download starts. */
export async function pauseCachedFileSet(target: CachedFileSetCommandTarget): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/cached-file-sets/pause`, target)
}

/** Resume a paused cached file set's download from what the node kept. */
export async function resumeCachedFileSet(target: CachedFileSetCommandTarget): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/cached-file-sets/resume`, target)
}

/** Pause one model image's download: the node stops the pull, keeping the layers it
 * finished. */
export async function pauseModelImage(target: ModelImageCommandTarget): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/model-images/pause`, target)
}

/** Resume a paused model image's download. */
export async function resumeModelImage(target: ModelImageCommandTarget): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/model-images/resume`, target)
}

/** Start one inference node's maintenance: it pauses its downloads at once, and stops its
 * models and jobs once the grace period ends. Its deployed models stay deployed. */
export async function startInferenceNodeMaintenance(
  inferenceNodeId: string,
  note: string | null,
  gracePeriodSeconds: number,
): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/start-maintenance`, {
    inference_node_id: inferenceNodeId,
    note,
    grace_period_seconds: gracePeriodSeconds,
  })
}

/** End one inference node's maintenance: it starts its deployed models again. */
export async function endInferenceNodeMaintenance(inferenceNodeId: string): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/end-maintenance`, {
    inference_node_id: inferenceNodeId,
  })
}

export async function setInferenceNodeAdministrativeState(
  inferenceNodeId: string,
  administrativeState: 'active' | 'removed',
): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/set-administrative-state`, {
    inference_node_id: inferenceNodeId,
    administrative_state: administrativeState,
  })
}

/** One removed inference node, as the Servers page lists it (page menu, List removed nodes). */
export interface RemovedInferenceNode {
  inference_node_id: string
  display_name: string
  hostname: string
  /** ISO 8601: when it was removed. */
  administrative_state_changed_at: string
  last_contact_at: string | null
}

/** The inference nodes whose administrative state is removed (List removed nodes). */
export async function listRemovedInferenceNodes(): Promise<RemovedInferenceNode[]> {
  const response = await axios.get<{ inference_nodes: RemovedInferenceNode[] }>(
    `${INFERENCE_NODES_COMMAND_PATH}/list`,
    { params: { administrative_state: 'removed' } },
  )
  return response.data.inference_nodes
}

/** Give the inference node a nickname, or remove it with null so the node is named by
 * its hostname again. The control plane trims it and refuses one that does not fit,
 * with the complete reason. */
export async function setInferenceNodeNickname(
  inferenceNodeId: string,
  nickname: string | null,
): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/set-nickname`, {
    inference_node_id: inferenceNodeId,
    nickname,
  })
}

export interface SoftwareUpdateOffer {
  /** The release to install on this node now. */
  version: string
  manifest_sha256: string
  /** The newest release on the update channel, information only; null when the release server could not be asked. */
  newest_version: string | null
  /** How the node reaches version: in-place, in-place-with-maintenance or reinstall. */
  update_method: string | null
  /** Why installing version puts the node into maintenance; null when it does not. */
  maintenance_for_update_reason: string | null
  /** Why the node is reinstalled instead of updated, with the next step; null otherwise. */
  reinstall_reason: string | null
  /** Why a request for this node is refused now: an update of it is running; null otherwise. */
  update_unavailable_reason: string | null
}

/** The release one inference node is offered now: read from the distribution service
 * through the control plane, exactly the pin the node's updater will verify. */
export async function fetchAvailableSoftwareUpdate(inferenceNodeId: string): Promise<SoftwareUpdateOffer> {
  const response = await axios.get<SoftwareUpdateOffer>(
    `${INFERENCE_NODES_COMMAND_PATH}/software-updates/available`,
    { params: { inference_node_id: inferenceNodeId } },
  )
  return response.data
}

/** Pin one exact release for one inference node. The control plane verifies
 * the digest against the served manifest before pinning; the node reports
 * progress through the software update notices channel. */
export async function requestSoftwareUpdate(
  inferenceNodeId: string,
  offer: SoftwareUpdateOffer,
  acceptMaintenance = false,
): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/request-software-update`, {
    inference_node_id: inferenceNodeId,
    version: offer.version,
    manifest_sha256: offer.manifest_sha256,
    accept_maintenance: acceptMaintenance,
  })
}

/** The control plane's request for consent to an update that puts the node into
 * maintenance: its sentence and the id of the error report the request wrote (null when
 * none), or null for any other answer. */
export function maintenanceConsentRequired(err: unknown): { message: string; errorReportId: string | null } | null {
  if (!axios.isAxiosError(err) || err.response?.status !== 409) return null
  if (err.response.headers['x-refusal-code'] !== 'maintenance-consent-required') return null
  const body = err.response.data as { detail?: unknown; error_report_id?: unknown } | undefined
  if (typeof body?.detail !== 'string') return null
  return {
    message: body.detail,
    errorReportId: typeof body.error_report_id === 'string' ? body.error_report_id : null,
  }
}

export interface SoftwareUpdateAttemptPhase {
  phase: string
  message: string
  occurred_at: string
}

export interface SoftwareUpdateAttempt {
  inference_node_id: string
  version: string
  requested_by: string | null
  requested_at: string
  phases: SoftwareUpdateAttemptPhase[]
  /** healthy, failed, rolled-back or unfinished; null while the update runs. */
  outcome: string | null
  /** Why the attempt did not reach its release; null otherwise. */
  outcome_message: string | null
}

/** One inference node's update history: who requested each pin, the phases
 * the node reported, and each attempt's outcome — assembled by the control
 * plane from the requests and the persisted notices. */
export async function fetchSoftwareUpdateHistory<T>(
  inferenceNodeId: string,
): Promise<T> {
  const response = await axios.get<T>(
    `${INFERENCE_NODES_COMMAND_PATH}/software-updates/history`,
    { params: { inference_node_id: inferenceNodeId } },
  )
  return response.data
}

/** Restart one inference node's software. Resolves once the node accepted, before it
 * has stopped; the node then disconnects and reconnects, and its replicas keep serving.
 * A refusal's reason arrives as the response's `detail`. */
export async function restartInferenceNode(inferenceNodeId: string): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/restart`, {
    inference_node_id: inferenceNodeId,
  })
}


export async function confirmIdentityAdoption(inferenceNodeId: string): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/hardware-fingerprint/confirm-adoption`, {
    inference_node_id: inferenceNodeId,
  })
}

export async function declineIdentityAdoption(inferenceNodeId: string): Promise<void> {
  await axios.post(`${INFERENCE_NODES_COMMAND_PATH}/hardware-fingerprint/decline-adoption`, {
    inference_node_id: inferenceNodeId,
  })
}

export interface CachedFileSetDirectoryChangeResult {
  cached_file_set_directory: string
  /** Why the previous directory could not be deleted after the change took effect,
   * in the inference node's own words; `null` when it was deleted. */
  previous_directory_removal_error: string | null
}

/** Move one inference node's model weights to another directory. The inference node
 * refuses while it holds model weights or runs downloads; the reason arrives as the
 * response's `detail`. */
export async function changeCachedFileSetDirectory(
  inferenceNodeId: string,
  cachedFileSetDirectory: string,
): Promise<CachedFileSetDirectoryChangeResult> {
  const response = await axios.post<CachedFileSetDirectoryChangeResult>(
    `${INFERENCE_NODES_COMMAND_PATH}/cached-file-set-directory/change`,
    {
      inference_node_id: inferenceNodeId,
      cached_file_set_directory: cachedFileSetDirectory,
    },
  )
  return response.data
}
