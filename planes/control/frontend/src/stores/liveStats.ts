/**
 * Live-data Pinia store.
 *
 * Owns the SINGLE Socket.IO connection for the browser tab. All components
 * that need live data go through the `useLiveStream(channel)` composable
 * exported below; none of them open their own connection.
 *
 * Streams multiplexed over the single connection (Socket.IO rooms), each one
 * the control plane carries (its live channel registry; the channels test keeps
 * this list and the control plane's in step):
 *   - `inference_node_usage_history` -- 2-s snapshot of every inference
 *                         node's CPU, RAM, GPU power and GPU temperature over
 *                         the picked window, read from VictoriaMetrics
 *                         (the Servers page's usage charts)
 *   - `modelCatalogInventory` -- the registered model catalogs and their
 *                         status, pushed on every import and sent once on
 *                         subscribe (used by /config/catalogs)
 *   - `inferenceNodeInventory` -- complete ID-keyed Servers-page snapshot
 *                                combining PostgreSQL state and Redis usage
 *   - `docker_container_verification` -- on-demand progress and results for
 *                         the fleet-view container verification diagnostic
 *   - `model_artifact_inventory` -- 1-Hz snapshot of every inference node's
 *                         desired model weights and model images, their
 *                         observed state, active downloads (transfers) and
 *                         model-weight and model-registry storage; the
 *                         browser derives the per-catalog-config aggregate
 *                         from it
 *   - `inference_service_inventory` -- 2-s snapshot of every inference node's
 *                         deployed inference service replicas: phase, status
 *                         line, progress, GPU and port allocations, container
 *                         states and the complete error text
 *   - `error_report_inventory` -- 2-s snapshot of the newest 200 error reports
 *                         from both planes: when they happened, how often, what
 *                         failed, and the state of the error report package,
 *                         with the moment the control plane built the list
 *
 * Why a singleton:
 *   - One TCP/WebSocket per tab, not per component
 *   - Connection survives route changes (a per-component composable
 *     would disconnect on unmount and reconnect on mount, resetting the
 *     connection on every navigation)
 *   - Matches Socket.IO's recommendation: one client connection, multiplex
 *     additional streams via separate events on the same connection
 *
 * Subscription model:
 *   - The connection is always open while the tab is open, but each STREAM
 *     is opt-in. Components call useLiveStream(channel), which refcounts
 *     subscribers. When the count goes 0 -> 1 we send
 *     `subscribe` to the server; when it goes 1 -> 0 we send `unsubscribe`.
 *   - On the server, an empty room means no periodic build for that channel,
 *     so when no consumer is mounted, the backend does no work for it.
 *   - A subscription the server refuses (a channel it does not carry, or one
 *     the account lacks the permission for) is answered with
 *     `subscription_refused`, kept per channel in `subscriptionRefusals` and
 *     written to the console with the server's reason.
 *   - Reconnect = new sid = empty rooms on the server. We resubscribe to all
 *     currently-active channels on the `connect` event.
 *
 * Connection lifecycle:
 *   - Connects only while a session exists (authentication gate in stores/auth.ts),
 *     disconnects when the session is lost, reconnects after the next login.
 *   - The REST authentication flow does not depend on this connection.
 */
import type { TokenExperience } from '@/components/token-experience/measurements'
import { defineStore } from 'pinia'
import {
  computed,
  markRaw,
  onMounted,
  onUnmounted,
  onActivated,
  onDeactivated,
  reactive,
  ref,
  watch,
} from 'vue'
import { io, Socket } from 'socket.io-client'
import { isAuthError } from '@/utils/authRedirect'
import type { ModelCatalogView } from '@/utils/modelCatalogSources'
import { useAuthStore } from '@/stores/auth'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'

import type {
  TimeSeriesPoint,
  InferenceNodeResponse,
  KeyedNodeHardwareInventory,
  DockerContainerVerificationResult,
  InferenceNodeConnectionReport,
} from '@/types'

export type LiveStreamChannel =
  | 'inference_node_usage_history'
  | 'inference_node_inventory'
  | 'docker_container_verification'
  | 'model_artifact_inventory'
  | 'inference_service_inventory'
  | 'error_report_inventory'
  | 'model_catalog_inventory'
  | 'api_gateway_sparklines'
  | 'inference_node_software_updates'
  | 'alerts_summary'

// The live chart channels: the payload covers the time window the page picked,
// and the subscription names it (`window_minutes`). The backend offers the
// windows and says in every snapshot which it shows and which it offers.
export type LiveChartChannel = 'inference_node_usage_history' | 'api_gateway_sparklines'
const LIVE_CHART_CHANNELS: readonly LiveChartChannel[] = [
  'inference_node_usage_history',
  'api_gateway_sparklines',
]
function isLiveChartChannel(channel: LiveStreamChannel): channel is LiveChartChannel {
  return (LIVE_CHART_CHANNELS as readonly string[]).includes(channel)
}

// The one channel whose scope is a single entity rather than the whole
// inventory, so it is not a LiveStreamChannel above (those are refcounted per
// channel; this one is refcounted per console log stream, and its subscribe
// and unsubscribe carry the stream id as parameters).
/** The DevOps agent's run events: not a channel, the answer to the page's chat. */
export const DEVOPS_AGENT_EVENT = 'devops_agent_event'

/** One event of a DevOps agent run, as the control plane emits it. */
export interface DevopsAgentEvent {
  event: string
  data: Record<string, unknown>
}

export const CONSOLE_LOG_STREAM_CHANNEL = 'console_log_stream'

// What one view keeps per stream, bounded at the server's replay window size
// (the control plane's CONSOLE_LOG_BUFFER_MAXIMUM_ENTRIES): older chunks are
// dropped, exactly as the server's own window drops them.
export const CONSOLE_LOG_STREAM_VIEW_MAXIMUM_CHUNKS = 2000

// Per browser tab. Active viewers always keep their replay window.
const MAXIMUM_INACTIVE_CONSOLE_LOG_VIEWS = 64
const MAXIMUM_INACTIVE_CONSOLE_LOG_BYTES = 64 * 1024 * 1024
const logEncoder = new TextEncoder()

// Count the UTF-8 JSON payload, including metadata. JS object overhead varies by browser.
function logPayloadBytes(payload: ConsoleLogChunkPayload | ConsoleLogStreamStatePayload): number {
  return logEncoder.encode(JSON.stringify(payload)).byteLength
}

/** One console log chunk, live or replayed, in the one shape that crosses the
 * control plane's notification bus, replay window, and this socket payload.
 * Mirrors the control-plane `ConsoleLogChunkRecord` field-for-field. */
export interface ConsoleLogChunkPayload {
  console_log_stream_id: string
  inference_node_id: string
  console_log_source: string
  operation_reference: string
  sequence: number
  lines: string[]
  stream_started: boolean
  /** The outcome enum name on the terminal chunk, or null while the stream runs. */
  stream_finished: string | null
  /** Lines the node dropped under backpressure since the previous chunk: a gap
   * is a visible fact, and the panel renders it, never a silent hole. */
  omitted_line_count: number
  /** The process these lines came from when the operation runs more than one
   * (a container's name, or "engine" for a direct process); empty when the
   * operation has a single output. Every line of a chunk shares it. */
  output_source: string
  occurred_at: string
  cp_backend_instance_id: string
}

/** The registry's answer for one console log stream, emitted on subscribe and
 * again when the archive reference lands. Mirrors the control-plane
 * `ConsoleLogStreamState` field-for-field. `exists` false means the registry
 * holds no row yet: the panel opened before the operation printed anything,
 * or the id names a stream the control plane has never seen. */
export interface ConsoleLogStreamStatePayload {
  console_log_stream_id: string
  exists: boolean
  inference_node_id: string | null
  console_log_source: string | null
  operation_reference: string | null
  started_at: string | null
  finished_at: string | null
  outcome: string | null
  final_sequence: number | null
  archive_object_key: string | null
  archive_byte_size: number | null
  archive_sha256: string | null
  /** Why the stream has no archive, in operator words, when it has none
   * because a retrieval failed or the archive was removed; null otherwise. */
  archive_unavailable_reason: string | null
}

/** What one console log stream looks like to every component watching it. */
export interface ConsoleLogStreamView {
  /** The registry's answer, once the first state event arrived; null before. */
  state: ConsoleLogStreamStatePayload | null
  /** The replay window in increasing sequence order. Watch lastSequence for
   * changes. The chunks themselves stay outside Vue's deep reactivity. */
  chunks: ConsoleLogChunkPayload[]
  /** Bytes in the retained chunks and current registry state. */
  payloadBytes: number
  /** The highest sequence seen -- the resume cursor. */
  lastSequence: number
}

function isConsoleLogChunkPayload(
  payload: ConsoleLogChunkPayload | ConsoleLogStreamStatePayload,
): payload is ConsoleLogChunkPayload {
  return 'sequence' in payload
}

/** One point of a live series: a unix timestamp and the value at it. Mirrors the
 * control-plane `TimeSeriesPoint`. */
export interface ApiGatewayTimeSeriesPoint {
  timestamp: number
  value: number
}

/** One labelled series of the live window. Mirrors `TimeSeriesResponse`. */
export interface ApiGatewayTimeSeriesResponse {
  metric_name: string
  labels?: Record<string, string>
  points: ApiGatewayTimeSeriesPoint[]
}

/** Mirrors `MultiSeriesResponse`. */
export interface ApiGatewayMultiSeriesResponse {
  series: ApiGatewayTimeSeriesResponse[]
}

/** The API gateway's live traffic over the picked window, pushed by the
 * `api_gateway_sparklines` channel. Mirrors `ApiGatewaySparklinesSnapshot` field-for-field:
 * the present, merged across gateway instances -- the durable record is VictoriaMetrics,
 * which no page waits on for a live chart. */
export interface ApiGatewaySparklinesSnapshot {
  generated_at: string
  window_minutes: number
  /** The windows the page offers, and the one shown when none is picked. */
  window_minutes_choices: number[]
  default_window_minutes: number
  /** The window's time extent (unix seconds) and step: a chart spans the whole
   * window with bars one step wide, however little of it the points cover yet. */
  window_start_timestamp: number
  window_end_timestamp: number
  bucket_seconds: number
  model_tokens: ApiGatewayMultiSeriesResponse
  model_requests: ApiGatewayMultiSeriesResponse
  model_data_rate: ApiGatewayMultiSeriesResponse
  gateway_data_rate: ApiGatewayMultiSeriesResponse
  token_experience?: TokenExperience | null
}

/** The navigation bar's live alert count, pushed by the `alerts_summary`
 * room. Mirrors the control-plane `AlertCountSummary` field-for-field.
 * Counts are alert rules with an active error instance, one per rule however
 * many instances it has, as the Alerts page counts them (expected alerts like
 * the Watchdog heartbeat are excluded). `evaluation_reachable` false means the
 * counts are the last known ones and `updated_at` names their age -- render
 * them as stale, never as current. */
export interface AlertsSummaryPayload {
  total: number
  critical: number
  warning: number
  updated_at: string
  evaluation_reachable: boolean
}

/** One GPU's temperature and utilization over the usage window. Mirrors the
 * control-plane `GpuUsageHistory` field-for-field. */
export interface GpuUsageHistory {
  gpu_uuid: string
  /** "GPU 0", "GPU 1", ... in PCI bus order. */
  gpu_label: string
  temperature_celsius: TimeSeriesPoint[]
  /** The whole GPU's utilization, every process on it. */
  utilization_percent: TimeSeriesPoint[]
  /** Compute (SM) utilization by this node's replicas on the GPU, their shares summed. */
  sm_utilization_percent: TimeSeriesPoint[]
  /** Memory bandwidth utilization by this node's replicas on the GPU, summed. */
  memory_bandwidth_utilization_percent: TimeSeriesPoint[]
}

/** One replica's share of one GPU over the usage window. Mirrors the control-plane
 * `ReplicaGpuUsageHistory` field-for-field. */
export interface ReplicaGpuUsageHistory {
  inference_service_replica_id: string
  gpu_uuid: string
  sm_utilization_percent: TimeSeriesPoint[]
  memory_bandwidth_utilization_percent: TimeSeriesPoint[]
}

/** One inference node's host and GPU use over the usage window. Mirrors the
 * control-plane `InferenceNodeUsageHistory` field-for-field. */
export interface InferenceNodeUsageHistory {
  inference_node_id: string
  cpu_utilization_percent: TimeSeriesPoint[]
  memory_utilization_percent: TimeSeriesPoint[]
  /** Summed over every GPU of the node. */
  gpu_power_usage_watts: TimeSeriesPoint[]
  /** The power axis' top: the GPUs' summed enforced power limits, or without
   * them the window's peak rounded up to an axis step. */
  gpu_power_axis_maximum_watts: number
  /** Every GPU of the node, in PCI bus order. */
  gpus: GpuUsageHistory[]
  /** Every replica's share of each GPU it holds. */
  replica_gpus: ReplicaGpuUsageHistory[]
  /** Every running replica's container on the node. */
  containers: ContainerUsageHistory[]
}

/** One running replica's container: CPU and memory over the window. Mirrors the
 * control-plane `ContainerUsageHistory`. */
export interface ContainerUsageHistory {
  inference_service_replica_id: string
  container_name: string
  /** CPU in use as a share of the whole machine, 0 to 100 %; empty when the node
   * does not report its CPU count. */
  cpu_utilization_percent: TimeSeriesPoint[]
  memory_used_bytes: TimeSeriesPoint[]
  /** null when the container has no memory limit. */
  memory_limit_bytes: number | null
}

/** The Servers page's usage charts, pushed by the `inference_node_usage_history`
 * room. Mirrors the control-plane `InferenceNodeUsageHistorySnapshot`
 * field-for-field. With `error` set the metrics store could not be read and
 * the node map is empty: the charts show the reason, never an idle line. */
export interface InferenceNodeUsageHistorySnapshot {
  generated_at: string
  window_minutes: number
  /** The windows the page offers, and the one shown when none is picked. */
  window_minutes_choices: number[]
  default_window_minutes: number
  /** The window's time extent (unix seconds) and point spacing: a chart spans
   * the whole window with bars one step wide. */
  window_start_timestamp: number
  window_end_timestamp: number
  step_seconds: number
  inference_nodes_by_id: Record<string, InferenceNodeUsageHistory>
  error: ErrorDetailView | null
}

export interface InferenceNodeMigDeviceStats {
  mig_device_uuid: string
  profile_name: string
  vram_total_bytes: number
  vram_used_bytes: number
}

export interface InferenceNodeGpuStats {
  compute_device_id: string
  gpu_uuid: string
  pci_bus_id: string
  vendor: string
  model_name: string
  vram_total_bytes: number
  vram_used_bytes: number
  gpu_utilization_percent: number
  temperature_celsius: number
  power_usage_watts: number
  health: string
  /** The NVML health counters, with the message's documented zero-for-unsampled
   * convention: a card that does not expose a counter and a card at zero read
   * the same here; the provider detections say which the vendor supports. */
  ecc_corrected_volatile_count?: number
  ecc_uncorrected_volatile_count?: number
  ecc_corrected_aggregate_count?: number
  ecc_uncorrected_aggregate_count?: number
  row_remapping_corrected_rows?: number
  row_remapping_uncorrectable_rows?: number
  row_remapping_pending?: boolean
  row_remapping_failure?: boolean
  total_energy_millijoules?: number
  sm_clock_megahertz?: number
  memory_clock_megahertz?: number
  throttle_reasons_bitmask?: number
  throttle_reason_names?: string[]
  /** Values the GPU may not report: null when it did not. The power limit is
   * the one enforced now, a cap included. A low current PCIe generation at idle
   * is power saving; a current width below the maximum is a fault. The
   * performance state is 0 (P0) to 15. The memory temperature is the GPU
   * memory's, separate from the chip's; GDDR GPUs do not report it. */
  power_limit_enforced_watts?: number | null
  pcie_link_generation_current?: number | null
  pcie_link_generation_max?: number | null
  pcie_link_width_current?: number | null
  pcie_link_width_max?: number | null
  fan_speed_percent?: number | null
  performance_state?: number | null
  memory_temperature_celsius?: number | null
  /** The NVLink links active now and the NVLink fabric now; null on a GPU
   * without NVLink or without a fabric. */
  nvlink_active_link_count?: number | null
  nvlink_fabric_state?: string | null
  nvlink_fabric_health?: string | null
  mig_devices_by_id: Record<string, InferenceNodeMigDeviceStats>
}

/** How full one filesystem is now. With `error` set the node could not
 * measure it: the numbers are 0 and must not be shown as usage. */
export interface InferenceNodeFilesystemUsage {
  device: string
  total_bytes: number
  used_bytes: number
  available_bytes: number
  used_percent: number
  error: ErrorDetailView | null
}

export interface InferenceNodeStats {
  inference_node_id: string
  telemetry_sequence: number
  observed_at: string
  cached_at: string
  expires_at: string
  host: {
    cpu_utilization_percent: number
    memory_total_bytes: number
    memory_used_bytes: number
    memory_utilization_percent: number
    /** Every local filesystem's usage now, by the inventory's `device`. */
    filesystem_usage: InferenceNodeFilesystemUsage[]
    /** Swap space in use now; null when the node does not report it. */
    swap_used_bytes: number | null
  }
  gpu_devices_by_id: Record<string, InferenceNodeGpuStats>
}

export interface InferenceNodeOverview extends Omit<InferenceNodeResponse, 'hardware_inventory'> {
  // The inventory arrives with processors and compute devices keyed by id.
  hardware_inventory?: KeyedNodeHardwareInventory | null
  /** Advertised only after the control-plane diagnostic contract is available. */
  container_verification_supported?: boolean
}

export interface InferenceNodeInventoryEntry {
  inference_node_id: string
  overview: InferenceNodeOverview
  stats: InferenceNodeStats | null
}

export interface InferenceNodeInventorySnapshot {
  generated_at: string
  inference_nodes_by_id: Record<string, InferenceNodeInventoryEntry>
}

/** One progress line of an inference node's software update, as the node
 * reports it over its connection to the control plane: the stable phase
 * vocabulary (downloading, verifying, installing, switching, healthy,
 * rolled-back, failed) and the node's operator-facing message. Transient by
 * design — the inventory's per-node version is the durable view.
 */
export interface SoftwareUpdateNotice {
  inference_node_id: string
  phase: string
  message: string
  occurred_at: string
}

/** Mirrors the control-plane Pydantic `ErrorDetailView` field-for-field
 * (the JSON form of the contract's `ErrorDetail`). `message` is the complete
 * sanitized failure text and must be rendered whole, never truncated.
 */
export interface ErrorDetailView {
  code: string
  message: string
  retryable: boolean
  context: Record<string, string>
}

/** One storage location reported by an inference node (contract
 * `StorageInventory`). `kind` is the protobuf enum name, e.g.
 * `STORAGE_KIND_MODEL_WEIGHTS`. When `error` is set the numbers are not
 * trustworthy and must not be displayed as zero.
 */
export interface StorageInventoryEntry {
  kind: string
  storage_id: string
  capacity_bytes: number
  used_bytes: number
  available_bytes: number
  writable: boolean
  error: ErrorDetailView | null
  /** The filesystem's device; null when the node did not trace it. */
  device?: string | null
}

/** The download providers a model weight can come from (contract enum). */
export type ModelWeightProvider = 'onprem-ai' | 'huggingface'

/** A deploy profile an artifact is related to: its identity, its name and
 * subtitle (null when it carries none), and whether a service deployed from it
 * uses the artifact on this node now. */
export interface DeployProfileKey {
  model_catalog_id: string
  deploy_profile_path: string
  deploy_profile_display_name: string | null
  deploy_profile_display_subtitle: string | null
  in_use: boolean
}

/** An inference service whose replicas on one inference node need an artifact. */
export interface ArtifactInferenceService {
  inference_service_id: string
  /** The deploy profile the service was deployed from. */
  model_catalog_id: string | null
  deploy_profile_path: string
  /** The model name clients reach it by; null when the service has none. */
  routing_model_id: string | null
  inference_service_replica_ids: string[]
}

/** Two facts about one artifact, kept apart by the control plane: the deploy
 * profiles it is related to (each saying whether it is in use), the inference
 * services that use it now, and why it cannot be removed (null when it can). */
export interface ArtifactUsage {
  deploy_profiles: DeployProfileKey[]
  inference_services: ArtifactInferenceService[]
  removal_blocked_reason: string | null
}

/** One deploy profile and the inference node's artifacts that belong to it, in
 * the order the page lists them. The keys point into `model_weights_by_id` and
 * `model_images_by_id`. */
export interface DeployProfileArtifactGroup {
  model_catalog_id: string
  deploy_profile_path: string
  deploy_profile_display_name: string | null
  deploy_profile_display_subtitle: string | null
  /** False once the profile's catalog no longer lists it. */
  in_model_catalog: boolean
  /** The profile's content digest at its latest request on the node; null when only a
   * deployed service brought it there. */
  requested_deploy_profile_digest: string | null
  /** The profile's content digest in its catalog now; null when the catalog no longer
   * lists it. */
  current_deploy_profile_digest: string | null
  /** Whether the profile's own files changed since the request; null when either digest
   * is unknown: never read as "unchanged". */
  deploy_profile_changed_since_request: boolean | null
  model_weight_keys: string[]
  model_image_ids: string[]
  inference_services: ArtifactInferenceService[]
}

/** What the page shows for one artifact's download, decided by the control
 * plane (`model_artifact_states.py`). `active` rows show progress and cancel;
 * `error_dismissible` is true only for a leftover error of an attempt the node
 * already moved past; `size_bytes` is the size worth showing, null when unknown. */
export interface ModelArtifactDisplayState {
  kind:
    | 'queued'
    | 'downloading'
    | 'retry_wait'
    | 'verifying'
    | 'paused'
    | 'cancelling'
    | 'removing'
    | 'failed'
    | 'waiting_for_inference_node'
    | 'downloaded'
  label: string
  active: boolean
  latest_transfer_id: string | null
  error_message: string | null
  /** The error report the inference node wrote for exactly that error; null
   * when the error names none, and null with no error. */
  error_report_id: string | null
  error_dismissible: boolean
  size_bytes: number | null
  /** How far the download is while one is in flight: bytes done, throughput and
   * seconds left; null when none is in flight, or the node reported no figure. */
  completed_bytes: number | null
  bytes_per_second: number | null
  eta_seconds: number | null
}

/** One labeled fact behind a model weight's cache key: "Repository", "Commit", ... */
export interface ModelWeightDetail {
  label: string
  value: string
}

export interface ModelWeightDisplay {
  org: string | null
  title: string
  details: ModelWeightDetail[]
}

/** A desired model weight joined with the node's observed directory state.
 * `model_weights_cache_key` is the name the control plane computes from the weight's
 * source, the same on every inference node, and the directory name of its cached
 * files; it is unique together with `provider`. `phase` is a `ResourcePhase` enum
 * name; `null` means the node has not reported this model weight yet.
 */
export interface ModelWeightStatus {
  model_weights_cache_key: string
  provider: ModelWeightProvider
  retention_policy: string
  requested_at: string
  phase: string | null
  size_bytes: number | null
  /** The part of size_bytes no other cached file set on the node shares: what removing
   * it alone frees, as the node last measured it. Removing several sets that share files
   * with each other frees at least the sum of theirs. Null when the node did not report
   * it. */
  unshared_size_bytes: number | null
  error: ErrorDetailView | null
  observed_at: string | null
  /** When a replica that mounted it was last released on the node; null when none has
   * been since the node records it. */
  last_used_at: string | null
  /** How people see the weight, computed by the control plane: the organization that
   * publishes it (null when the provider names none), a short title for lists, and the
   * facts its model weights cache key encodes, for a details view. */
  display: ModelWeightDisplay
  usage: ArtifactUsage
  /** Its transfers in `transfers_by_id`, oldest update first. */
  transfer_ids: string[]
  /** When an operator paused its download; null while it is not paused. */
  paused_at?: string | null
  display_state: ModelArtifactDisplayState
}

/** A cached file set of content kind benchmarks on an inference node: files a
 * benchmark load generator reads (such as rendered page images), downloaded and
 * kept like model weights, listed apart from them. */
export interface BenchmarkFileSetStatus {
  cache_key: string
  provider: ModelWeightProvider
  retention_policy: string
  requested_at: string
  phase: string | null
  size_bytes: number | null
  error: ErrorDetailView | null
  observed_at: string | null
  /** Its transfers in `transfers_by_id`, oldest update first. */
  transfer_ids: string[]
  display_state: ModelArtifactDisplayState
  usage: ArtifactUsage
}

/** A desired model image (container image) joined with the node's observed
 * image-store state. `model_image_id` is the image reference without digest
 * (e.g. `vllm/vllm-openai:v0.19.1-cu130`); `image_reference` is the reference
 * the node pulls and `expected_digest` the digest it must resolve to. `phase`
 * is a `ResourcePhase` enum name; `null` means the node has not reported this
 * model image yet.
 */
export interface ModelImageStatus {
  model_image_id: string
  image_reference: string
  expected_digest: string
  retention_policy: string
  requested_at: string
  phase: string | null
  /** The digest the node resolved the image to; `null` until pulled. */
  digest: string | null
  size_bytes: number | null
  error: ErrorDetailView | null
  observed_at: string | null
  /** When a replica that ran it was last released on the node; null when none has been
   * since the node records it. */
  last_used_at: string | null
  usage: ArtifactUsage
  /** Its transfers in `transfers_by_id`, oldest update first. */
  transfer_ids: string[]
  /** When an operator paused its download; null while it is not paused. */
  paused_at?: string | null
  display_state: ModelArtifactDisplayState
}

/** One download (contract `TransferProgress`). `resource_kind` is
 * `RESOURCE_KIND_MODEL_WEIGHT` or `RESOURCE_KIND_MODEL_IMAGE` and
 * `resource_id` equals the matching `model_weights_cache_key` or `model_image_id`;
 * `phase` is a `TransferPhase` enum name.
 */
export interface TransferStatus {
  transfer_id: string
  resource_id: string
  resource_kind: string
  phase: string
  completed_bytes: number
  total_bytes: number
  progress_percent: number
  bytes_per_second: number
  status_message: string
  error: ErrorDetailView | null
  started_at: string | null
  updated_at: string
  /** When the inference node starts the next attempt, while the transfer waits
   * out a retry backoff; null in every other phase. */
  next_retry_at: string | null
  /** Seconds until it finishes at its current throughput; null when unknown. */
  eta_seconds: number | null
}

export interface InferenceNodeModelArtifactInventory {
  inference_node_id: string
  display_name: string
  connection_status: string
  /** The newest desired state revision the node reports it applied. */
  applied_desired_state_revision: number
  storage: StorageInventoryEntry[]
  /** Keyed by `${provider}/${model_weights_cache_key}` (see `modelWeightInventoryKey`). */
  model_weights_by_id: Record<string, ModelWeightStatus>
  /** Keyed by `model_image_id`. */
  model_images_by_id: Record<string, ModelImageStatus>
  /** The cached file sets of content kind benchmarks, keyed by `${provider}/${cache_key}`. */
  benchmark_file_sets_by_id: Record<string, BenchmarkFileSetStatus>
  /** Every benchmark file set of the node once, in the order a flat list shows them. */
  benchmark_file_set_keys: string[]
  transfers_by_id: Record<string, TransferStatus>
  /** Every weight of the node once, in the order a flat list shows them. */
  model_weight_keys: string[]
  /** Every image of the node once, in the order a flat list shows them. */
  model_image_ids: string[]
  /** The artifacts by the deploy profile they belong to; an artifact of several
   * profiles is in each of their groups. */
  deploy_profile_groups: DeployProfileArtifactGroup[]
  /** The artifacts no deploy profile is recorded for. */
  unlinked_model_weight_keys: string[]
  unlinked_model_image_ids: string[]
  /** The deploy profiles ready to deploy here without a download: everything they list
   * is downloaded on this node and none of their services runs here. Decided by the
   * control plane with the same verdict as the Models page's "downloaded on". */
  ready_to_deploy_deploy_profiles: ReadyToDeployDeployProfile[]
}

/** Mirrors `ReadyToDeployDeployProfile`. */
export interface ReadyToDeployDeployProfile {
  model_catalog_id: string
  deploy_profile_path: string
  /** null when the catalog carries none; the page shows the id. */
  deploy_profile_display_name: string | null
  deploy_profile_display_subtitle: string | null
}

/** Payload of the `model_artifact_inventory` room. Mirrors the control-plane
 * Pydantic `ModelArtifactInventorySnapshot` field-for-field.
 */
/** An inference node named by id, for links, and by display name, for text. */
export interface InferenceNodeReference {
  inference_node_id: string
  display_name: string
}

/** Where one deploy profile's downloads stand across every inference node,
 * decided by the control plane. */
export interface DeployProfileDownloadStatus {
  model_catalog_id: string
  deploy_profile_path: string
  downloading_on: InferenceNodeReference[]
  /** Nodes where an operator paused one of its downloads, and none failed. */
  paused_on: InferenceNodeReference[]
  /** Nodes where everything the profile lists in its catalog is downloaded. */
  downloaded_on: InferenceNodeReference[]
  /** Nodes where a download failed, with the complete error text. */
  failed_on: (InferenceNodeReference & { message: string })[]
}

export interface ModelArtifactInventorySnapshot {
  generated_at: string
  inference_nodes_by_id: Record<string, InferenceNodeModelArtifactInventory>
  /** Absent for a profile with nothing on any inference node. */
  deploy_profile_download_statuses: DeployProfileDownloadStatus[]
}

/** One GPU the operator selected for one replica (contract `GpuRequest.device_ids`,
 * one entry per selected GPU). Present from the moment of the deploy, before the
 * inference node has reported anything. A replica holds its GPUs whole.
 */
export interface DesiredGpuAllocationView {
  gpu_uuid: string
  /** The VRAM this replica booked on the GPU at deploy: its allocated VRAM. */
  vram_allocated_bytes: number
  /** The VRAM the replica's engine is held to there by its own memory flag; null when its
   * engine sets none, so nothing holds it to the booking. */
  vram_engine_limit_bytes: number | null
  /** What the replica's own processes are measured using there; null when not measured. */
  vram_used_bytes: number | null
  /** The replica uses more than it booked, taking memory its GPU neighbours were
   * promised; false when use is not measured. The control plane's verdict. */
  vram_used_above_allocated: boolean
}

/** One replica's booking on one GPU, beside what it is measured using there. */
export interface ReplicaVramBookingView {
  inference_service_replica_id: string
  inference_service_id: string
  vram_allocated_bytes: number
  /** Null when the inference node has not measured it. */
  vram_used_bytes: number | null
}

/** One GPU's VRAM, as the control plane plans against it: its total, what its replicas
 * booked, what is measured, and what is free. Free subtracts, per replica, the larger of
 * booking and use, and all memory other programs hold. */
export interface GpuVramView {
  gpu_uuid: string
  /** Null when the inference node reported no memory size for the GPU. */
  total_vram_bytes: number | null
  vram_allocated_bytes: number
  /** Null when no replica on the GPU is measured. */
  vram_used_by_replicas_bytes: number | null
  /** Null when not measured. */
  vram_used_by_other_programs_bytes: number | null
  /** Null when the total is unknown; negative when the GPU is overbooked. */
  free_vram_bytes: number | null
  replica_bookings: ReplicaVramBookingView[]
  /** The hardware catalog's product this GPU is, by the name its driver reports;
   * null when no product lists that name. */
  hardware_product_id: string | null
  /** Why the GPU's reported memory disagrees with its catalog product's, in operator
   * words; null when they agree or the product is unknown. */
  hardware_product_memory_mismatch: string | null
  /** Why the GPU's reported NVIDIA CUDA compute capability disagrees with its catalog
   * product's; null when they agree, the product states none, or it is unknown. */
  hardware_product_nvidia_cuda_compute_capability_mismatch: string | null
}

/** One replica's host RAM booking on its node, beside what its containers hold.
 * Mirrors the control-plane `ReplicaHostRamBooking`. */
export interface ReplicaHostRamBookingView {
  inference_service_replica_id: string
  inference_service_id: string
  /** The host RAM the replica booked at deploy; null when its profile states none. */
  host_ram_allocated_bytes: number | null
  /** What its containers hold now by their own memory accounting; null when the node
   * reports no container of the replica. */
  container_memory_used_bytes: number | null
  /** The largest memory limit one of its containers runs with; null when none
   * reports one. */
  container_memory_limit_bytes: number | null
}

/** One inference node's host RAM, as the control plane plans against it. Free
 * subtracts, per replica, the larger of its booking and its containers' measured
 * memory. The host RAM reserve and the memory other programs hold are not counted.
 * Mirrors the control-plane `HostRamLedger`. */
export interface HostRamView {
  /** The node's RAM, under its hardware inventory's name; null when the node reported no RAM size. */
  memory_total_bytes: number | null
  host_ram_allocated_bytes: number
  /** Null when no replica's containers are measured. */
  container_memory_used_by_replicas_bytes: number | null
  /** Null when the total is unknown; negative when the node is overbooked. */
  free_host_ram_bytes: number | null
  /** The largest limit among the containers of the node's replicas now running (not a
   * profile's, which placement answers as `profile_largest_container_memory_limit_bytes`);
   * null when none reports a limit. */
  largest_container_memory_limit_bytes: number | null
  /** The control plane's verdict: that limit is larger than the node's RAM. */
  container_memory_limit_above_total_host_ram: boolean
  replica_bookings: ReplicaHostRamBookingView[]
}

/** What the inference node reports it allocated, and measures the replica using.
 * `vram_used_bytes` is 0 when unknown or while the control plane's progress cache is
 * unavailable -- it is not a measurement of zero.
 */
export interface GpuAllocationView {
  gpu_uuid: string
  vram_used_bytes: number
}

/** One published port of a running replica. `host_address` is a loopback address:
 * replicas are reached through the inference API tunnel, never from the network.
 * `container_name` is the container publishing it; null when the node named none (a
 * direct-process engine's port).
 */
export interface PortAllocationView {
  container_port: number
  host_port: number
  host_address: string
  protocol: string
  exposure: string
  container_name: string | null
}

/** Whether requests can reach a replica through the API gateways. As the replica's
 * `inference_gateway_route`: every API gateway taken together, ROUTABLE when at least one
 * accepted the route, `api_gateway_control_plane_node_id` null. As an entry of its
 * `inference_gateway_routes`: one API gateway's acknowledgement, named by the
 * control-plane machine it runs on. Mirrors the control-plane `InferenceGatewayRouteView`. */
export interface InferenceGatewayRouteView {
  phase: string
  inference_gateway_session_id: string | null
  changed_at: string | null
  error: ErrorDetailView | null
  api_gateway_control_plane_node_id: string | null
}

/** One container of a replica, and everything known about it. Mirrors the
 * control-plane Pydantic `ContainerStatusView`: a new fact about a container arrives
 * as a new field here, already joined on the control plane. `state` is a
 * `ContainerState` enum name and `health` a `ContainerHealth` enum name;
 * `status_message` is the inference node's own line (the health check's result, or
 * why the container exited). `port_allocations` are the ports this container
 * publishes; `model_image_id` is null when the node named no image.
 */
export interface ContainerStatusView {
  name: string
  state: string
  health: string
  exit_code: number
  restart_count: number
  started_at: string | null
  status_message: string
  model_image_id: string | null
  port_allocations: PortAllocationView[]
  /** What the container runtime on the node calls it: its name, full id, and the image
   * id it was created from; null when not a container, or the runtime no longer
   * knows it. */
  runtime_container_name: string | null
  runtime_container_id: string | null
  runtime_image_id: string | null
  /** When it last stopped; null while it has not stopped since it started. */
  finished_at: string | null
  /** Whether the kernel killed its process for running out of memory. */
  oom_killed: boolean
}

/** One env file version a replica runs with. Mirrors the control-plane Pydantic
 * `PinnedEnvFileView`: never the bytes or the variables. */
export interface PinnedEnvFileView {
  position: number
  env_file_id: string
  env_file_name: string
  env_file_name_as_rendered: string
  /** Where a mounted env file appears in the replica's containers, read-only; null for
   * an env file read as variables. */
  container_path: string | null
  env_file_version_id: string
  env_file_version_number: number
  env_file_sha256: string
  env_file_version_deleted: boolean
  newest_env_file_version_number: number | null
  behind_newest_env_file_version: boolean
}

/** One inference service replica on one inference node. Mirrors the control-plane
 * Pydantic `InferenceServiceReplicaView` field-for-field. `phase` is an
 * `InferenceServiceReplicaPhase` enum name; `utils/inferenceServiceReplicaPhases.ts`
 * is the one place that turns it into an operator label.
 */
export interface InferenceServiceReplicaView {
  inference_service_replica_id: string
  inference_service_id: string
  inference_node_id: string
  /** The model catalog the replica's deploy profile was read from: with
   * `deploy_profile_path`, the pair that names the profile (an id is unique only within its
   * catalog), whatever the catalog's source -- built in, pushed, or git. */
  model_catalog_id: string | null
  deploy_profile_path: string
  /** The catalog commit this replica's profile was read at. Answered per replica: never
   * assume every replica of a service runs the same one. Null for a replica deployed
   * before revisions were recorded. */
  model_catalog_revision_id: string | null
  /** Whether the service's profile in its catalog now differs from the catalog profile
   * it was deployed from; redeploy applies the change. Null when the catalog no longer
   * lists the profile. */
  deploy_profile_changed_since_deploy: boolean | null
  /** Whether the service runs its profile with files the operator replaced at deploy. */
  deploy_profile_edited: boolean
  /** Why redeploy is not available for the service, in operator words; null when it is. */
  redeploy_unavailable_reason: string | null
  /** The model name clients send as `model` to reach this replica's service; null when
   * that service has no name and answers only to its inference service id. Every replica
   * of one service carries the same name, and several services may carry the same name. */
  routing_model_id: string | null
  /** The API gateway path that reaches the service's main API, from the control plane
   * (`/_debug/services/<id>/<container>/<port>/`); null when none was recorded. */
  debug_service_path: string | null
  requested_at: string
  /** When an operator removed the replica (undeploy, or set-replicas without it); null
   * while it is wanted. A removed replica stays listed, as Stopping, until its inference
   * node's snapshot no longer contains it. */
  removal_requested_at: string | null
  model_weight_directories: string[]
  model_image_ids: string[]
  /** The env files the replica runs with, in plan order. */
  pinned_env_files: PinnedEnvFileView[]
  phase: string
  /** The deploy's progress on its way to READY, 1-100; null when there is no progress
   * to show (ready, pending, stopping, stopped, failed, or not known right now). */
  progress_percent: number | null
  status_message: string
  /** The control plane's short line for the replica's phase, for under its pills;
   * the node's detail line is `deploy_stage_reason`'s, behind the info icon. */
  status_summary: string
  /** The deploy's console log stream, as the node minted it; empty when no stream
   * exists (a direct-process replica, an adopted one, a node without the console
   * log seams wired). The ConsoleLogPanel binds it the moment the deploy starts. */
  console_log_stream_id: string
  desired_gpu_allocations: DesiredGpuAllocationView[]
  gpu_allocations: GpuAllocationView[]
  port_allocations: PortAllocationView[]
  /** The ports no reported container publishes (a direct-process engine's port); every
   * other port is on its container in `containers`. */
  port_allocations_without_container: PortAllocationView[]
  inference_gateway_route: InferenceGatewayRouteView | null
  /** One entry per API gateway, sorted by its control-plane machine; empty while the node
   * reports none. */
  inference_gateway_routes: InferenceGatewayRouteView[]
  containers: ContainerStatusView[]
  error: ErrorDetailView | null
  /** The error's code in a few words ("Not enough VRAM"), for the bold line beside the
   * replica; null exactly when `error` is. */
  error_headline: string | null
  observed_at: string | null
  /** Where the replica is on its way to serving, and whether that is expected:
   * computed once on the control plane, so every surface renders it and none
   * re-derives it. */
  deploy_stage: ReplicaDeployStage
  /** The stage's reason in operator words; null exactly when SERVING. */
  deploy_stage_reason: string | null
  /** Clients reach this replica through the API gateway now: true exactly when the
   * stage is SERVING or SATURATED. */
  serving: boolean
}

/** A replica's deploy stage (control-plane `ReplicaDeployStage`). PREPARING downloads
 * (GPUs not held), BLOCKED waits for an operator action, STARTING holds its GPUs on
 * the way to serving, SATURATED serves clients at its capacity, UNAVAILABLE should
 * serve and something is broken. */
export type ReplicaDeployStage =
  | 'PREPARING'
  | 'BLOCKED'
  | 'STARTING'
  | 'SERVING'
  | 'SATURATED'
  | 'UNAVAILABLE'
  | 'FAILED'
  | 'STOPPING'
  | 'HELD'

/** A model name's availability (control-plane `RoutingModelAvailability`). */
export type RoutingModelAvailability =
  | 'SERVING'
  | 'SATURATED'
  | 'DEGRADED'
  | 'DEPLOYING'
  | 'NOT_SERVING'

/** One model name's availability, from its replicas' stages. Mirrors the control-plane
 * Pydantic `RoutingModelAvailabilityView` field-for-field. Counted replicas are those
 * expected to serve now (SERVING, UNAVAILABLE, BLOCKED, FAILED); a replica PREPARING,
 * STARTING or STOPPING is not counted. */
export interface RoutingModelAvailabilityView {
  routing_model_id: string
  availability: RoutingModelAvailability
  /** The first reason in the order an operator checks, naming the replica's inference
   * node; null exactly when SERVING. */
  availability_reason: string | null
  serving_replica_count: number
  counted_replica_count: number
  replica_count: number
  /** At least one replica's inference node is lost: an undeploy removes the record
   * instead of waiting for the node. */
  inference_node_lost: boolean
}

/** One inference node's replicas. Every registered inference node appears, whether
 * or not it runs a replica, so `execution_class` is available for the deploy page
 * (the `inference_node_inventory` payload does not carry it).
 */
export interface InferenceNodeInferenceServiceReplicaInventory {
  inference_node_id: string
  display_name: string
  connection_status: string
  inference_gateway_connection: InferenceNodeConnectionReport | null
  /** `ExecutionClass` enum name: `EXECUTION_CLASS_CONTAINER` or
   * `EXECUTION_CLASS_DIRECT_PROCESS`. */
  execution_class: string
  inference_service_replicas_by_id: Record<string, InferenceServiceReplicaView>
  /** Every GPU of the node with its VRAM ledger, keyed by GPU UUID. */
  gpu_vram_by_uuid: Record<string, GpuVramView>
  /** The node's host RAM ledger. */
  host_ram: HostRamView
}

/** Payload of the `inference_service_inventory` room. Mirrors the control-plane
 * Pydantic `InferenceServiceInventorySnapshot` field-for-field.
 */
export interface InferenceServiceInventorySnapshot {
  generated_at: string
  inference_nodes_by_id: Record<string, InferenceNodeInferenceServiceReplicaInventory>
  /** Every model name a replica carries, with its availability. */
  routing_models_by_id: Record<string, RoutingModelAvailabilityView>
}

/** One file inside an error report package (contract `ErrorReportPackageFile`).
 * `description` is written by the collector on the plane that gathered the file and
 * is shown to the operator verbatim.
 */
export interface ErrorReportPackageFileView {
  path: string
  byte_size: number
  description: string
}

/** One error report row, from either plane. Mirrors the control-plane Pydantic
 * `ErrorReportView` field-for-field, which mirrors the `error_reports` table
 * (docs/architecture/error-reports.md, "Storage on the control plane"). `plane` and `package_location`/`package_state` are enum
 * names; `utils/errorReports.ts` is the one place that turns them into operator
 * words. `error.message` is redacted and complete -- render it whole.
 */
export interface ErrorReportView {
  error_report_id: string
  occurred_at: string
  last_occurred_at: string
  occurrence_count: number
  plane: string
  inference_node_id: string | null
  domain: string
  operation: string
  error: ErrorDetailView
  exception_class_name: string
  source_file: string
  source_function: string
  source_line: number
  involved_object_ids: Record<string, string>
  correlation_id: string | null
  username: string | null
  client_ip: string | null
  package_location: string
  package_state: string
  package_state_reason: string | null
  package_size_bytes: number
  package_files: ErrorReportPackageFileView[]
  retrieved_at: string | null
  event_sequence: number | null
}

/** Payload of the `error_report_inventory` room: the newest 200 rows, newest first,
 * with the moment the control plane built them (design section 7.5). The `list`
 * command answers with the same two fields.
 */
export interface ErrorReportInventorySnapshot {
  generated_at: string
  error_reports: ErrorReportView[]
}

export const useLiveStatsStore = defineStore('liveStats', () => {
  const inferenceNodeInventory = ref<InferenceNodeInventorySnapshot | null>(null)
  // Software update notices, newest last, bounded: transient progress the
  // Servers page renders live. The durable view of a node's version is the
  // inventory; this ring only tells the panel what is happening right now.
  const softwareUpdateNotices = ref<SoftwareUpdateNotice[]>([])
  // null = no snapshot received yet (loading). Replaced atomically on every
  // tick so consumers never observe a half-updated node map.
  const modelArtifactInventory = ref<ModelArtifactInventorySnapshot | null>(null)
  // null = no snapshot received yet (loading), which a consumer must not confuse
  // with "this node runs no replicas". Replaced atomically on every tick.
  const inferenceServiceInventory = ref<InferenceServiceInventorySnapshot | null>(null)
  // null = no snapshot received yet (loading), which a page must not confuse with
  // "nothing has failed". Replaced atomically on every tick.
  const errorReportInventory = ref<ErrorReportInventorySnapshot | null>(null)
  // null = no snapshot received yet (loading), which a page must not confuse with
  // "no catalogs are registered". Replaced atomically on every import, and by the
  // initial snapshot the server sends on subscribe.
  const modelCatalogInventory = ref<{ model_catalogs: ModelCatalogView[] } | null>(null)
  const dockerContainerVerificationByNodeId = ref<
    Record<string, DockerContainerVerificationResult>
  >({})
  // null = no snapshot received yet (loading).
  const inferenceNodeUsageHistory = ref<InferenceNodeUsageHistorySnapshot | null>(null)
  // null = no snapshot received yet, or no gateway publishing a window; a snapshot is
  // the live window itself.
  const apiGatewaySparklines = ref<ApiGatewaySparklinesSnapshot | null>(null)
  // null = no snapshot received yet, or the deployment runs no alert
  // evaluation (the channel is never wired). A received snapshot with
  // evaluation_reachable false carries the LAST KNOWN counts -- see
  // AlertsSummaryPayload.
  const alertsSummary = ref<AlertsSummaryPayload | null>(null)
  const connected = ref(false)
  const error = ref<string | null>(null)
  // The server's answer to a subscription it refused, per channel: the reason in
  // its own words (a channel it does not carry, a permission the account lacks).
  // Cleared when the channel's next subscription is sent.
  const subscriptionRefusals = ref<Partial<Record<string, string>>>({})

  // Per-channel refcount of mounted subscribers. The store sends one
  // `subscribe` to the server when count goes 0 -> 1, one `unsubscribe` when
  // it goes 1 -> 0. Several components on one page wanting the same channel
  // share one server-side subscription.
  const subscribers: Record<LiveStreamChannel, number> = {
    inference_node_usage_history: 0,
    inference_node_inventory: 0,
    docker_container_verification: 0,
    model_artifact_inventory: 0,
    inference_service_inventory: 0,
    error_report_inventory: 0,
    model_catalog_inventory: 0,
    api_gateway_sparklines: 0,
    inference_node_software_updates: 0,
    alerts_summary: 0,
  }

  // The window each live chart channel is subscribed with; null subscribes
  // without one, and the backend answers with its default window. Set by the
  // page from its URL, never decided here.
  const chartWindowMinutes: Record<LiveChartChannel, number | null> = {
    inference_node_usage_history: null,
    api_gateway_sparklines: null,
  }

  // Request detail is opt-in. APIs keeps its light aggregate subscription.
  let tokenExperience = false
  function setTokenExperience(enabled: boolean): void {
    if (tokenExperience === enabled) return
    tokenExperience = enabled
    if (!enabled && apiGatewaySparklines.value?.token_experience) apiGatewaySparklines.value = null
    if (subscribers.api_gateway_sparklines > 0) emitSubscribe('api_gateway_sparklines')
  }

  function emitSubscribe(channel: LiveStreamChannel): void {
    clearRefusal(channel)
    if (channel === 'api_gateway_sparklines' && tokenExperience) {
      const minutes = chartWindowMinutes[channel]
      socket.emit('subscribe', channel, {
        include_token_experience: true,
        ...(minutes === null ? {} : { window_minutes: minutes }),
      })
    } else if (isLiveChartChannel(channel) && chartWindowMinutes[channel] !== null) {
      socket.emit('subscribe', channel, { window_minutes: chartWindowMinutes[channel] })
    } else {
      socket.emit('subscribe', channel)
    }
  }

  function clearRefusal(channel: string): void {
    if (channel in subscriptionRefusals.value) {
      const { [channel]: _cleared, ...rest } = subscriptionRefusals.value
      subscriptionRefusals.value = rest
    }
  }

  // The console log stream channel's own refcount: per stream id, because the
  // channel's scope is one stream and the rooms are per stream. The same
  // 0 -> 1 / 1 -> 0 discipline as the channel refcount above, with the stream
  // id riding as subscribe/unsubscribe parameters.
  const consoleLogStreamSubscribers = new Map<string, number>()
  const consoleLogStreamViews = reactive(new Map<string, ConsoleLogStreamView>())
  // Insertion order is last-close order. Reopening removes the entry and its charge.
  const inactiveConsoleLogStreams = new Map<string, number>()

  function cacheInactiveConsoleLog(id: string, bytes: number): void {
    // A single oversized view cannot fit. Keep the other cached views intact.
    if (bytes > MAXIMUM_INACTIVE_CONSOLE_LOG_BYTES) {
      inactiveConsoleLogStreams.delete(id)
      consoleLogStreamViews.delete(id)
      return
    }
    inactiveConsoleLogStreams.set(id, bytes)
    // Sum only the closed views' counters, never their chunks.
    let total = 0
    for (const size of inactiveConsoleLogStreams.values()) total += size
    for (const [oldest, size] of inactiveConsoleLogStreams) {
      if (inactiveConsoleLogStreams.size <= MAXIMUM_INACTIVE_CONSOLE_LOG_VIEWS
        && total <= MAXIMUM_INACTIVE_CONSOLE_LOG_BYTES) break
      inactiveConsoleLogStreams.delete(oldest)
      consoleLogStreamViews.delete(oldest)
      total -= size
    }
  }

  const backendUrl = `${globalThis.location.protocol}//${globalThis.location.host}`

  // The socket exists from store creation so components can subscribe at any time
  // (socket.io-client buffers emits until connected), but it only connects while a
  // session exists. The authentication gate in stores/auth.ts decides that: before
  // login `isAuthenticated` is false and the socket stays idle, so the server never
  // refuses it; after login it connects and the `connect` handler re-arms every
  // mounted subscription. A refused connection (session expired server-side) or an
  // HTTP 401 invalidates the session, which disconnects here and shows the login page.
  const socket: Socket = io(backendUrl, {
    path: '/socket.io',
    transports: ['websocket', 'polling'], // websocket first, polling fallback
    reconnection: true,
    reconnectionDelay: 500,
    reconnectionDelayMax: 5000,
    reconnectionAttempts: Infinity,
    autoConnect: false,
    withCredentials: true,
  })

  const auth = useAuthStore()
  watch(
    () => auth.isAuthenticated,
    (authenticated) => {
      if (authenticated) {
        if (!socket.active) {
          console.warn(`[liveStats] session present, connecting Socket.IO to ${backendUrl}`)
          socket.connect()
        }
      } else if (socket.active) {
        console.warn('[liveStats] session gone, disconnecting Socket.IO')
        socket.disconnect()
      }
    },
    { immediate: true },
  )

  // The DevOps agent thread this tab's chat shows (followDevopsAgentThread).
  let followedDevopsAgentThreadId: string | null = null

  let connectedBefore = false
  socket.on('connect', () => {
    connected.value = true
    // A reconnect may be the end of a control plane update: another release answers now.
    if (connectedBefore) void useControlPlaneFacts().readAgain()
    connectedBefore = true
    error.value = null
    console.warn(`[liveStats] connected (sid=${socket.id})`)
    // Reconnect = new sid on the server side, which means empty rooms. Any
    // channels we still have mounted subscribers for need to be re-armed.
    // (On the very first connect this is a no-op because no one has called
    // useLiveStream() yet.)
    for (const channel of Object.keys(subscribers) as LiveStreamChannel[]) {
      if (subscribers[channel] > 0) {
        emitSubscribe(channel)
      }
    }
    // Per-stream rooms too: the server answers each re-subscribe with the
    // stream's state and the replay window, and the views' sequence cursors
    // skip what this tab has already seen.
    for (const [streamId, count] of consoleLogStreamSubscribers) {
      if (count > 0) {
        socket.emit('subscribe', CONSOLE_LOG_STREAM_CHANNEL, {
          console_log_stream_id: streamId,
        })
      }
    }
    // The DevOps agent thread the chat shows: its runs reach this connection only
    // once it follows the thread again (a reconnect is a new connection).
    if (followedDevopsAgentThreadId !== null) {
      socket.emit('devops_agent_follow', { devops_agent_thread_id: followedDevopsAgentThreadId })
    }
  })

  socket.on('disconnect', (reason) => {
    connected.value = false
    console.warn(`[liveStats] disconnected: ${reason}`)
  })

  socket.on('connect_error', (err) => {
    error.value = err.message
    console.error('[liveStats] connect_error:', err)
    if (isAuthError(err.message)) {
      // The server refused the connection as unauthenticated: the session is gone.
      // socket.io-client does not retry a refused namespace on its own; the gate
      // reconnects once the next login resolves it.
      auth.invalidateSession(`Socket.IO connection refused: ${err.message}`)
    }
  })

  // A subscription the server refused: it joins no room, so the view would
  // otherwise wait for a snapshot that never comes. The reason is the server's
  // own, in operator words; it is kept per channel for the page that wants to
  // show it, and written to the console for whoever is looking there.
  socket.on('subscription_refused', (payload: { channel: string; reason: string }) => {
    subscriptionRefusals.value = { ...subscriptionRefusals.value, [payload.channel]: payload.reason }
    console.error(`[liveStats] subscription to ${payload.channel} refused: ${payload.reason}`)
  })

  socket.on('inference_node_usage_history', (payload: InferenceNodeUsageHistorySnapshot) => {
    inferenceNodeUsageHistory.value = payload
  })

  socket.on('inference_node_inventory', (payload: InferenceNodeInventorySnapshot) => {
    inferenceNodeInventory.value = payload
  })

  socket.on('inference_node_software_updates', (payload: SoftwareUpdateNotice) => {
    softwareUpdateNotices.value = [...softwareUpdateNotices.value.slice(-99), payload]
  })

  socket.on('model_artifact_inventory', (payload: ModelArtifactInventorySnapshot) => {
    modelArtifactInventory.value = payload
  })

  socket.on('inference_service_inventory', (payload: InferenceServiceInventorySnapshot) => {
    inferenceServiceInventory.value = payload
  })

  socket.on('error_report_inventory', (payload: ErrorReportInventorySnapshot) => {
    errorReportInventory.value = payload
  })

  socket.on('model_catalog_inventory', (payload: { model_catalogs: ModelCatalogView[] }) => {
    modelCatalogInventory.value = payload
  })

  socket.on('api_gateway_sparklines', (payload: ApiGatewaySparklinesSnapshot) => {
    // Each push replaces the full window. Avoid a reactive proxy per request and event.
    if (payload.token_experience) {
      if (!tokenExperience) return
      markRaw(payload.token_experience)
    }
    apiGatewaySparklines.value = payload
  })

  socket.on('alerts_summary', (payload: AlertsSummaryPayload) => {
    alertsSummary.value = payload
  })

  socket.on(
    'docker_container_verification',
    (payload: DockerContainerVerificationResult) => {
      dockerContainerVerificationByNodeId.value = {
        ...dockerContainerVerificationByNodeId.value,
        [payload.inference_node_id]: payload,
      }
    },
  )

  // The console log stream channel carries two payload shapes, distinguished
  // by field: a chunk (sequence) or the registry's state (exists). They are
  // the control plane's one Pydantic record and its one state view, emitted on
  // the one channel the way the inventory channels emit their snapshots.
  socket.on(CONSOLE_LOG_STREAM_CHANNEL, (payload: ConsoleLogChunkPayload | ConsoleLogStreamStatePayload) => {
    const view = consoleLogStreamViews.get(payload.console_log_stream_id)
    if (view === undefined) {
      // A room emission that outlived the last unsubscribe; benign, and the
      // next subscribe rebuilds the view.
      return
    }
    if (isConsoleLogChunkPayload(payload)) {
      // A reconnect replays the whole server-side window; a sequence this tab
      // has already seen is a duplicate, skipped so the terminal keeps its
      // place.
      if (payload.sequence <= view.lastSequence) return
      view.chunks.push(payload)
      const dropped = view.chunks.length > CONSOLE_LOG_STREAM_VIEW_MAXIMUM_CHUNKS ? view.chunks.shift() : undefined
      view.payloadBytes += logPayloadBytes(payload) - (dropped ? logPayloadBytes(dropped) : 0)
      // Publish the cursor only once the window is ready for readers.
      view.lastSequence = payload.sequence
    } else {
      view.payloadBytes += logPayloadBytes(payload) - (view.state ? logPayloadBytes(view.state) : 0)
      view.state = payload
    }
    // A packet already in flight at unsubscribe can change the closed view's size.
    if (inactiveConsoleLogStreams.has(payload.console_log_stream_id)) {
      cacheInactiveConsoleLog(payload.console_log_stream_id, view.payloadBytes)
    }
  })

  function subscribe(channel: LiveStreamChannel): void {
    subscribers[channel] += 1
    if (subscribers[channel] === 1) {
      // socket.io-client buffers emits while disconnected and replays them on
      // connect, so we don't need to gate on `socket.connected`. The connect
      // handler above also re-emits on reconnect for the new-sid case.
      emitSubscribe(channel)
    }
  }

  /** Show a live chart channel over another window. A subscription already
   * held is re-sent with the new window: the server moves this socket to that
   * window's room and answers with its snapshot. null asks for the default. */
  function setChartWindowMinutes(channel: LiveChartChannel, windowMinutes: number | null): void {
    if (chartWindowMinutes[channel] === windowMinutes) return
    chartWindowMinutes[channel] = windowMinutes
    if (subscribers[channel] > 0) {
      emitSubscribe(channel)
    }
  }

  function unsubscribe(channel: LiveStreamChannel): void {
    if (subscribers[channel] === 0) return // defensive -- should never happen
    subscribers[channel] -= 1
    if (subscribers[channel] === 0) {
      socket.emit('unsubscribe', channel)
    }
  }

  function subscribeConsoleLogStream(consoleLogStreamId: string): void {
    const count = consoleLogStreamSubscribers.get(consoleLogStreamId) ?? 0
    consoleLogStreamSubscribers.set(consoleLogStreamId, count + 1)
    if (count === 0) {
      inactiveConsoleLogStreams.delete(consoleLogStreamId)
      if (!consoleLogStreamViews.has(consoleLogStreamId)) {
        consoleLogStreamViews.set(consoleLogStreamId, {
          state: null,
          // Sliding the window should not trigger a reactive write for every index.
          chunks: markRaw<ConsoleLogChunkPayload[]>([]),
          payloadBytes: 0,
          lastSequence: 0,
        })
      }
      socket.emit('subscribe', CONSOLE_LOG_STREAM_CHANNEL, {
        console_log_stream_id: consoleLogStreamId,
      })
    }
  }

  function unsubscribeConsoleLogStream(consoleLogStreamId: string): void {
    const count = consoleLogStreamSubscribers.get(consoleLogStreamId) ?? 0
    if (count === 0) return // defensive -- should never happen
    if (count > 1) {
      consoleLogStreamSubscribers.set(consoleLogStreamId, count - 1)
      return
    }
    consoleLogStreamSubscribers.delete(consoleLogStreamId)
    socket.emit('unsubscribe', CONSOLE_LOG_STREAM_CHANNEL, {
      console_log_stream_id: consoleLogStreamId,
    })
    const view = consoleLogStreamViews.get(consoleLogStreamId)
    if (view) cacheInactiveConsoleLog(consoleLogStreamId, view.payloadBytes)
  }

  /**
   * The DevOps agent's chat over this one connection: the page sends its commands
   * (devops_agent_chat, devops_agent_stop) and listens for the run's events, with no
   * second Socket.IO connection. A command is not sent while the connection is down:
   * the caller says so instead of waiting for an answer that cannot come.
   */
  function emitDevopsAgentCommand(
    command: 'devops_agent_chat' | 'devops_agent_stop',
    payload: Record<string, unknown>,
  ): boolean {
    if (!socket.connected) return false
    socket.emit(command, payload)
    return true
  }

  /**
   * Follow one DevOps agent thread's runs on this connection, whichever connection
   * started them; null stops following. Sent again after every reconnect, so a run in
   * progress keeps reaching the page. The control plane answers with a 'following'
   * event saying whether a run of the thread is in progress.
   */
  function followDevopsAgentThread(threadId: string | null): void {
    if (followedDevopsAgentThreadId !== null && followedDevopsAgentThreadId !== threadId && socket.connected) {
      socket.emit('devops_agent_unfollow', { devops_agent_thread_id: followedDevopsAgentThreadId })
    }
    followedDevopsAgentThreadId = threadId
    if (threadId !== null && socket.connected) {
      socket.emit('devops_agent_follow', { devops_agent_thread_id: threadId })
    }
  }

  function onDevopsAgentEvent(listener: (payload: DevopsAgentEvent) => void): () => void {
    socket.on(DEVOPS_AGENT_EVENT, listener)
    return () => {
      socket.off(DEVOPS_AGENT_EVENT, listener)
    }
  }

  return {
    inferenceNodeUsageHistory,
    inferenceNodeInventory,
    softwareUpdateNotices,
    modelArtifactInventory,
    inferenceServiceInventory,
    errorReportInventory,
    modelCatalogInventory,
    apiGatewaySparklines,
    alertsSummary,
    dockerContainerVerificationByNodeId,
    connected,
    error,
    subscriptionRefusals,
    consoleLogStreamViews,
    subscribe,
    unsubscribe,
    setChartWindowMinutes,
    setTokenExperience,
    subscribeConsoleLogStream,
    unsubscribeConsoleLogStream,
    emitDevopsAgentCommand,
    onDevopsAgentEvent,
    followDevopsAgentThread,
  }
})

/**
 * Component-lifecycle wrapper around the store's subscribe/unsubscribe.
 *
 * Each component that needs live data calls `useLiveStream(channel)` once at
 * setup time, for example `useLiveStream('inference_node_inventory')`. The composable
 * registers a subscriber on mount and removes it on unmount; the store's
 * refcount makes sure we send exactly one `subscribe`/`unsubscribe` per
 * channel transition between zero and non-zero.
 *
 * Returns the store so callers read the channel's state from it without an
 * extra import. Several consumers of the same channel on one page produce
 * exactly ONE server-side subscription -- they share the room.
 */
export function useLiveStream(channel: LiveStreamChannel) {
  const store = useLiveStatsStore()
  // Vue fires BOTH mounted and activated on a keep-alive root's first insert
  // ("activated is also called on mount"), and deactivated on each removal.
  // A naive counter subscribing in both onMounted and onActivated would
  // double-count on first mount and never reach zero on deactivate, leaking a
  // server-side stream. Guard with a per-call flag so subscribe/unsubscribe
  // are idempotent: the second call in the mounted+activated pair is a no-op.
  let subscribed = false
  const doSubscribe = (): void => {
    if (subscribed) return
    store.subscribe(channel)
    subscribed = true
  }
  const doUnsubscribe = (): void => {
    if (!subscribed) return
    store.unsubscribe(channel)
    subscribed = false
  }
  // Mount/unmount covers the non-keep-alive case (a normal page visit).
  onMounted(doSubscribe)
  onUnmounted(doUnsubscribe)
  // Keep-alive case: pause the server-side stream while the page is away and
  // resume it on return. onActivated/onDeactivated fire reliably on the
  // kept-alive ROOT component (the page); they no-op outside a KeepAlive.
  onActivated(doSubscribe)
  onDeactivated(doUnsubscribe)
  return store
}

/**
 * Component-lifecycle wrapper for one console log stream, the per-stream
 * counterpart of `useLiveStream` above: the same refcount discipline, but the
 * room is per stream and the subscribe carries the stream id as parameters.
 *
 * A null id subscribes to nothing and yields a null view -- the panel that
 * mounts before the operation that mints the stream id has started renders
 * its waiting state, and the id arriving means a remount through its `:key`.
 *
 * Returns the live view (null until the store holds one) and the store's
 * connection flag, which the panel watches to print its reconnection
 * banners -- a frozen pane and a working one must not look alike.
 */
export function useConsoleLogStream(consoleLogStreamId: string | null) {
  const store = useLiveStatsStore()
  let subscribed = false
  const doSubscribe = (): void => {
    if (subscribed || consoleLogStreamId === null) return
    store.subscribeConsoleLogStream(consoleLogStreamId)
    subscribed = true
  }
  const doUnsubscribe = (): void => {
    if (!subscribed || consoleLogStreamId === null) return
    store.unsubscribeConsoleLogStream(consoleLogStreamId)
    subscribed = false
  }
  onMounted(doSubscribe)
  onUnmounted(doUnsubscribe)
  onActivated(doSubscribe)
  onDeactivated(doUnsubscribe)
  const view = computed<ConsoleLogStreamView | null>(() =>
    consoleLogStreamId === null
      ? null
      : (store.consoleLogStreamViews.get(consoleLogStreamId) ?? null),
  )
  // A plain computed, not storeToRefs: the panel's tests stub the store with a
  // plain reactive object, and a computed reads the same property either way.
  const connected = computed(() => store.connected)
  return { view, connected }
}
