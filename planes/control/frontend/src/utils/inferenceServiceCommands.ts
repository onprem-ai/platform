/**
 * The only module that knows the inference service command URLs.
 *
 * These commands are command-oriented HTTP (`/api/v1/<domain>/<subdomain>/<method>`),
 * not CRUD: deploying, undeploying, restarting and retrying are operations, and the
 * control plane answers each with the current view of the service. Live state comes
 * from the `inference_service_inventory` Socket.IO channel instead, so `list` and
 * `get` are deliberately not called from the browser -- polling them would duplicate
 * a channel that already pushes the same models every two seconds.
 *
 * Every call goes through the shared axios instance so it carries the session cookie
 * and so an expired session (HTTP 401) reaches the interceptor in main.ts. Errors are
 * rethrown untouched: the control plane's `detail` is a complete operator-facing
 * sentence and the calling component renders it verbatim through `formatApiError`.
 */
import axios from 'axios'
import type { GpuVramView, HostRamView, InferenceServiceReplicaView } from '@/stores/liveStats'
import type { CodeEditorLanguage } from '@/components/CodeEditor.vue'

export const INFERENCE_SERVICES_COMMAND_PATH = '/api/v1/inference-services'

/** Mirrors the control-plane Pydantic `InferenceServiceView` field-for-field. */
export interface InferenceServiceView {
  inference_service_id: string
  /** The model catalog this service's deploy profile was read from; a deploy profile
   * id is unique only within its catalog, so the origin is the pair. */
  model_catalog_id: string | null
  deploy_profile_path: string
  /** The model name clients send as `model` to reach this service; null when the deploy
   * profile declares none, which leaves the service reachable only by its inference
   * service id. A name routes and identifies nothing. */
  routing_model_id: string | null
  requested_at: string
  replicas: InferenceServiceReplicaView[]
}

/** Mirrors `ReplicaEnvFileMountRequest`: one mounted env file of one replica. */
export interface ReplicaEnvFileMount {
  env_file_id: string
  /** Where the file appears, read-only, in every container of the replica. */
  container_path: string
}

/** Mirrors `DeployInferenceServiceReplicaRequest`: one replica of the service being
 * deployed. */
export interface DeployInferenceServiceReplicaCommand {
  inference_node_id: string
  gpu_uuids: string[]
  /** This replica's own `variables` env files by id, in the operator's order; the
   * replica reads the service's env files first, then these, and a later file overrides
   * an earlier one for the same variable, as in Compose. */
  inference_service_replica_env_file_ids?: string[]
  /** This replica's `mounted` env files, each at its container path. */
  inference_service_replica_env_file_mounts?: ReplicaEnvFileMount[]
}

/** Mirrors `DeployProfileFileReplacement`: one whole file of the deploy profile,
 * replaced for one inference service. The catalog is never written. */
export interface DeployProfileFileReplacement {
  /** The file's path inside the profile directory; it must be a file the profile holds. */
  relative_path: string
  /** The file's complete new text; not a patch. */
  content: string
}

/** Mirrors `BeginDeployResponse`. */
export interface BeginDeployResult {
  /** Sent with every attempt of one deploy; minted by the control plane. */
  deploy_request_id: string
}

/** A fresh deploy request id for one deploy about to be prepared. The control
 * plane mints it: the browser's random-UUID source exists only in a secure
 * context, and a LAN address over plain http is not one. */
export async function beginDeploy(): Promise<BeginDeployResult> {
  const response = await axios.post<BeginDeployResult>(`${INFERENCE_SERVICES_COMMAND_PATH}/begin-deploy`)
  return response.data
}

/** Mirrors `DeployInferenceServiceRequest`. The deploy profile decides the model name
 * the service answers to and advises the GPU count and product; a selection that
 * differs deploys with a warning, never a refusal. A GPU runs at most one replica of
 * a service.
 */
export interface DeployInferenceServiceCommand {
  /** From `beginDeploy`, sent with every attempt of one deploy: a repeated request
   * is answered with the service the first created, and creates nothing. */
  deploy_request_id: string
  /** The model catalog the deploy profile is read from; omitted means the default
   * catalog. Every listed profile carries its catalog, so the deploy page sends
   * it -- an id alone is unique only within its catalog. */
  model_catalog_id?: string
  deploy_profile_path: string
  /** The catalog commit to read the profile at (a row of the profile's revisions with
   * `applied`); omitted reads the catalog's current revision. */
  model_catalog_revision_id?: string
  /** One entry per replica, on any inference nodes, in the operator's order. */
  replicas: DeployInferenceServiceReplicaCommand[]
  /** The env files attached to the service, which every replica reads first. */
  inference_service_env_file_ids?: string[]
  /** Files of the profile the service runs instead of the catalog's; empty or omitted
   * runs the profile as the catalog holds it. */
  deploy_profile_file_replacements?: DeployProfileFileReplacement[]
}

/** Mirrors `DeployInferenceServiceResponse`. */
export interface DeployInferenceServiceResult {
  /** The deployed service; null only for a dry run, which this page never sends. */
  inference_service: InferenceServiceView | null
  /** Set only for a dry run, which this page never sends; null for every deploy. */
  dry_run_result: null
  /** Each naming its replica and its next step: GPUs of another count or product than
   * the deploy profile is qualified on, GPUs without enough free VRAM, an engine not
   * held to its booking. The deploy went ahead regardless; empty means nothing to
   * check. */
  warnings: ReplicaWarning[]
}

export async function deployInferenceService(
  command: DeployInferenceServiceCommand,
): Promise<DeployInferenceServiceResult> {
  const response = await axios.post<DeployInferenceServiceResult>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/deploy`,
    command,
  )
  return response.data
}

/** Mirrors `ProposeReplicaPlacementRequest`: the list built so far, and how many
 * replicas to add automatically on top of it (0 for the figures alone). */
export interface ProposeReplicaPlacementCommand {
  model_catalog_id?: string
  deploy_profile_path: string
  /** The catalog commit to read the profile at (a row of the profile's revisions with
   * `applied`); omitted reads the catalog's current revision. */
  model_catalog_revision_id?: string
  draft_replicas: Array<{ inference_node_id: string; gpu_uuids: string[] }>
  replica_count_to_add: number
  /** The running inference service whose replicas the list sets; omitted for a new
   * service. The list is then its whole desired set: its running replicas' memory
   * counts as free, and the list's entries book it again. */
  inference_service_id?: string
  /** The GPUs ticked in the left list, per inference node; the answer cuts them into
   * replicas or says why they cannot be. */
  selected_gpus?: Array<{ inference_node_id: string; gpu_uuids: string[] }>
  /** The replacements the deploy will send: placement plans with the edited profile. */
  deploy_profile_file_replacements?: DeployProfileFileReplacement[]
}

/** Mirrors `PlacementGpuView`: one GPU as the deploy page shows it. */
export interface PlacementGpuView {
  gpu_uuid: string
  display_name: string | null
  vram: GpuVramView
  /** Free VRAM once the list's own replicas are counted; null when the size is unknown. */
  free_vram_after_draft_bytes: number | null
  /** Every reason automatic placement will not use this GPU; empty when eligible. A GPU
   * with reasons can still be ticked by hand, with the matching warning. */
  ineligibility_reasons: string[]
  /** The number (from 1) of the list entry already on this GPU; null when none is. */
  drafted_replica_number: number | null
  /** Whether a replica of this profile belongs here: its node can take replicas, it is
   * the qualified product meeting the minimums, its free VRAM holds the booking, and no
   * replica of this service is on it. "Compatible GPUs only" hides the rest. */
  suitable: boolean
}

/** Mirrors `PlacementInferenceNodeView`. */
export interface PlacementInferenceNodeView {
  inference_node_id: string
  display_name: string
  connection_status: string
  /** Whether the node holds a live connection now; the deploy page lists one that
   * does not by its name alone, and only when asked. */
  connected: boolean
  /** Every reason no replica can go here; empty when replicas can. */
  unusable_reasons: string[]
  gpus: PlacementGpuView[]
  /** The node's host RAM ledger as it stands. */
  host_ram: HostRamView
  /** Free host RAM once the list's replicas count at their bookings; null when the
   * total is unknown, negative when the node is overbooked. */
  free_host_ram_after_draft_bytes: number | null
  /** The control plane's verdict: the profile's largest container memory limit is
   * larger than this node's RAM. */
  profile_container_memory_limit_above_total_host_ram: boolean
  replicas_that_fit: number
  /** Why a replica placed here does not start now (the node is in maintenance; it
   * starts when maintenance ends): a note, never a refusal. Null when the node takes
   * work. */
  maintenance_note: string | null
}

/** Mirrors `ReplicaWarning` (control_plane/replica_reasons.py): one thing about a
 * replica's placement worth a second look. Advice, never a refusal. */
export interface ReplicaWarning {
  /** Stable vocabulary: `gpu-vram-insufficient`, or a checker rule id. */
  code: string
  /** A few words for the bold line: "Not enough VRAM". */
  headline: string
  /** The complete text in keyword lines (what, `Cause:`, `Fix:`). */
  message: string
}

/** Mirrors `ProposedReplicaView`: one list entry, or one placed automatically. */
export interface ProposedReplicaView {
  inference_node_id: string
  gpu_uuids: string[]
  warnings: ReplicaWarning[]
}

/** Mirrors `ExistingInferenceServiceReplicaView`: one replica a running service runs. */
export interface ExistingInferenceServiceReplicaView {
  inference_service_replica_id: string
  inference_node_id: string
  inference_node_display_name: string
  gpu_uuids: string[]
  requested_at: string
  /** The replica's own env files as they were attached. */
  inference_service_replica_env_file_ids: string[]
  inference_service_replica_env_file_mounts: ReplicaEnvFileMount[]
}

/** Mirrors `ExistingInferenceServiceView`: one running service of the deploy profile
 * the list could add replicas to. */
export interface ExistingInferenceServiceView {
  inference_service_id: string
  routing_model_id: string | null
  requested_at: string
  replica_count: number
  inference_node_display_names: string[]
  /** Every replica it runs now, oldest first. */
  replicas: ExistingInferenceServiceReplicaView[]
}

/** Mirrors `ProposeReplicaPlacementResponse`. */
export interface ProposeReplicaPlacementResult {
  deploy_profile_path: string
  /** The name the profile's card shows, and the line under it; null when the
   * publisher wrote none. The deploy page titles itself with them. */
  deploy_profile_display_name: string | null
  deploy_profile_display_subtitle: string | null
  /** Where the browser loads the logo the card shows; null when there is none to show. */
  deploy_profile_display_logo_url: string | null
  gpu_count_per_replica: number
  vram_allocated_bytes_per_gpu: number
  /** What one replica books of its node's RAM; null when the profile states none. */
  host_ram_allocated_bytes_per_replica: number | null
  /** The largest container memory limit the profile's compose file sets; null when
   * none sets one. */
  profile_largest_container_memory_limit_bytes: number | null
  profile_warnings: ReplicaWarning[]
  inference_nodes: PlacementInferenceNodeView[]
  draft_replicas: ProposedReplicaView[]
  proposed_replicas: ProposedReplicaView[]
  replicas_that_still_fit: number
  /** Every running service of this deploy profile, oldest first; empty when none runs. */
  existing_inference_services: ExistingInferenceServiceView[]
  /** The ticked GPUs cut into replicas, each with its warnings; empty when they cannot
   * be added. */
  selected_replicas: ProposedReplicaView[]
  /** Why the ticked GPUs cannot be added, as a complete sentence; null when they can. */
  selection_unusable_reason: string | null
}

/** Every figure the deploy page shows for one deploy profile and the list built so
 * far, and the replicas the control plane would add automatically. Books nothing. */
export async function proposeReplicaPlacement(
  command: ProposeReplicaPlacementCommand,
): Promise<ProposeReplicaPlacementResult> {
  const response = await axios.post<ProposeReplicaPlacementResult>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/propose-replica-placement`,
    command,
  )
  return response.data
}

/** Mirrors `ProposeGpuMemoryEditRequest`. */
export interface ProposeGpuMemoryEditCommand {
  model_catalog_id?: string
  deploy_profile_path: string
  /** The catalog commit to read the profile at (a row of the profile's revisions with
   * `applied`); omitted reads the catalog's current revision. */
  model_catalog_revision_id?: string
  /** The GPU memory one replica books on each of its GPUs, in bytes. */
  memory_bytes_per_device: number
  /** Replacements already made; the edit is made on top of them. */
  deploy_profile_file_replacements: DeployProfileFileReplacement[]
}

/** Mirrors `ProposeGpuMemoryEditResponse`. */
export interface ProposeGpuMemoryEditResult {
  deploy_profile_file_replacements: DeployProfileFileReplacement[]
  memory_bytes_per_device: number
  /** Null when the profile states no engine booking. */
  engine_memory_booking_bytes_per_device: number | null
  /** The catalog profile's own hardware booking. */
  deploy_profile_memory_bytes_per_device: number
  /** The memory of the GPU product the profile is qualified on; null when unknown. */
  gpu_product_memory_bytes: number | null
  warnings: string[]
}

/** The replacements that make the profile book another amount of GPU memory. Stores
 * nothing; the answer is sent as it is with the deploy. */
export async function proposeGpuMemoryEdit(
  command: ProposeGpuMemoryEditCommand,
): Promise<ProposeGpuMemoryEditResult> {
  const response = await axios.post<ProposeGpuMemoryEditResult>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/propose-gpu-memory-edit`,
    command,
  )
  return response.data
}

/** Mirrors `RunningDeployProfileFileView`: one file of the profile a service runs. */
export interface RunningDeployProfileFileView {
  relative_path: string
  size_bytes: number
  sha256: string
  /** The file's text; null only for a file that is not UTF-8 text. */
  content: string | null
  /** The editor language the control plane names; null shows the file as plain text. */
  language: CodeEditorLanguage | null
  /** Whether an operator replaced the file at deploy; null when the catalog revision it
   * was deployed from is no longer stored, so nothing can be compared. */
  differs_from_catalog_profile: boolean | null
  /** The operator's change as a unified diff; null when the file does not differ. */
  diff_from_catalog_profile: string | null
}

/** Mirrors `RunningDeployProfileView`: the control plane's stored copy of the profile
 * one service runs. */
export interface RunningDeployProfileView {
  inference_service_id: string
  model_catalog_id: string | null
  model_catalog_revision_id: string | null
  deploy_profile_path: string
  deploy_profile_edited: boolean
  files: RunningDeployProfileFileView[]
}

/** Every file of the deploy profile one service runs. Reads only. */
export async function getRunningDeployProfile(inferenceServiceId: string): Promise<RunningDeployProfileView> {
  const response = await axios.post<RunningDeployProfileView>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/get-running-deploy-profile`,
    { inference_service_id: inferenceServiceId, content_paths: ['*'] },
  )
  return response.data
}

/** Mirrors `SetInferenceServiceReplicasRequest`: every replica a running service
 * should run. A replica already running on the same node and GPUs is kept; every
 * other running replica is undeployed and every other entry deployed. An empty list
 * undeploys the service. */
export interface SetInferenceServiceReplicasCommand {
  inference_service_id: string
  /** A new replica is deployed with the env files it names; a kept one runs on as it
   * runs, its env files included. */
  replicas: DeployInferenceServiceReplicaCommand[]
}

/** Mirrors `SetInferenceServiceReplicasResponse`. */
export interface SetInferenceServiceReplicasResult {
  /** null when the empty list undeployed the service. */
  inference_service: InferenceServiceView | null
  added_inference_service_replica_ids: string[]
  removed_inference_service_replica_ids: string[]
  kept_inference_service_replica_ids: string[]
  /** As a deploy's. */
  warnings: ReplicaWarning[]
}

export async function setInferenceServiceReplicas(
  command: SetInferenceServiceReplicasCommand,
): Promise<SetInferenceServiceReplicasResult> {
  const response = await axios.post<SetInferenceServiceReplicasResult>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/set-replicas`,
    command,
  )
  return response.data
}

/** Runs the service on its deploy profile's current content, or, with a revision, on
 * the profile as that commit of its catalog holds it: every replica is replaced on the
 * same server, GPUs and env files. */
export async function redeployInferenceService(
  inferenceServiceId: string,
  modelCatalogRevisionId: string | null = null,
): Promise<SetInferenceServiceReplicasResult> {
  const response = await axios.post<SetInferenceServiceReplicasResult>(
    `${INFERENCE_SERVICES_COMMAND_PATH}/redeploy`,
    {
      inference_service_id: inferenceServiceId,
      ...(modelCatalogRevisionId === null ? {} : { model_catalog_revision_id: modelCatalogRevisionId }),
    },
  )
  return response.data
}

/** Removes the service and every replica it has. The model weights and container images stay
 * on the inference node; removing those is the Downloads surface's business.
 */
export async function undeployInferenceService(inferenceServiceId: string): Promise<void> {
  await axios.post(`${INFERENCE_SERVICES_COMMAND_PATH}/undeploy`, {
    inference_service_id: inferenceServiceId,
  })
}

/** Stops and removes the named replicas, and no other: a service keeps its other
 * replicas, and goes only with its last one. Every command on replicas takes one id or
 * several, and acts on all of them or, when the control plane refuses one, on none. */
export async function undeployInferenceServiceReplicas(
  inferenceServiceReplicaIds: string[],
): Promise<void> {
  await axios.post(`${INFERENCE_SERVICES_COMMAND_PATH}/replicas/undeploy`, {
    inference_service_replica_ids: inferenceServiceReplicaIds,
  })
}

/** Asks the inference nodes to stop and start the named replicas' containers again. */
export async function restartInferenceServiceReplicas(
  inferenceServiceReplicaIds: string[],
): Promise<void> {
  await axios.post(`${INFERENCE_SERVICES_COMMAND_PATH}/replicas/restart`, {
    inference_service_replica_ids: inferenceServiceReplicaIds,
  })
}

/** Asks the inference nodes to attempt the named failed replicas again. The reported
 * phase and error stay as they were until the node reports, so the caller shows its own
 * "Retrying..." state keyed on this request rather than waiting for a phase change.
 */
export async function retryInferenceServiceReplicas(
  inferenceServiceReplicaIds: string[],
): Promise<void> {
  await axios.post(`${INFERENCE_SERVICES_COMMAND_PATH}/replicas/retry`, {
    inference_service_replica_ids: inferenceServiceReplicaIds,
  })
}
