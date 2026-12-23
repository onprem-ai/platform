export interface Pod {
  name: string
  namespace: string
  status: string
  node?: string
  cpu_usage?: string
  cpu_request?: string
  cpu_limit?: string
  memory_usage?: string
  memory_request?: string
  memory_limit?: string
  gpu_device?: string
  created_at?: string
  image?: string
  command?: string[]
  args?: string[]
  volume_mounts?: VolumeMount[]
  service_name?: string
  service_port?: number
  internal_url?: string
  pod_ip?: string
  service_cluster_ip?: string
  service_external_ip?: string
  service_external_url?: string
  error_logs?: string
  // Readiness info (from backend PodInfo)
  restart_count?: number
  ready?: boolean
  ready_reason?: string
  ready_message?: string
  start_time?: string | null
  conditions?: PodCondition[]
}

export interface PodCondition {
  type: string
  status: string
  reason?: string
  message?: string
  lastTransition?: string | null
}

/**
 * Result of comparing a deploy profile's required VRAM against target GPU(s)
 * free VRAM (backend: app/backend/app/models/catalog.py VramFitCheck).
 * Backend is the sole source of truth for this comparison -- frontend only
 * reads `sufficient`, never recomputes it from raw GPU memory numbers.
 */
export interface VramFitCheck {
  sufficient: boolean
  required_gi: number
  available_gi: number
  short_gpu_index: number | null
}

export interface HardwareIdentitySource {
  provider: string
  confidence: 'exact' | 'mapped' | 'inferred'
}

export interface ComputeDeviceIdentity {
  compute_device_id: string
  kind: 'cpu' | 'gpu' | 'npu' | 'hpu' | 'tpu' | 'other' | null
  vendor: string | null
  model: string | null
  display_name: string | null
  provider: string
  provider_device_id: string | null
  pci: {
    address: string | null
    vendor_id: string | null
    device_id: string | null
    subsystem_vendor_id: string | null
    subsystem_device_id: string | null
  } | null
  parent_compute_device_id: string | null
  partition_profile: string | null
  memory: {
    model: 'dedicated' | 'unified' | 'host' | null
    capacity_bytes: number | null
  } | null
  access_backends: Array<{
    id: string
    status: 'available' | 'unavailable' | 'misconfigured'
    version: string | null
  }>
  capabilities: string[]
  identity_source: HardwareIdentitySource | null
  /** The GPU's CUDA compute capability, major.minor ("12.0"); null when the
   * node could not report it. */
  compute_capability: string | null
  /** The GPU's power limits in watts: the one it starts with and the range an
   * administrator may set. The limit enforced now is in the live stats
   * (`power_limit_enforced_watts`). Each is null when the node did not report it; it is
   * absent in an inventory stored before the node sent it. */
  power_limit_default_watts?: number | null
  power_limit_settable_min_watts?: number | null
  power_limit_settable_max_watts?: number | null
  /** Where the driver slows the GPU down and where it shuts it off, in °C. */
  temperature_slowdown_celsius?: number | null
  temperature_shutdown_celsius?: number | null
  vbios_version?: string | null
  /** The highest clocks the GPU can run at, in MHz. */
  sm_clock_max_megahertz?: number | null
  memory_clock_max_megahertz?: number | null
  /** How the GPU is attached to the machine. Each is null (or empty) when the
   * node did not report it, and absent in an inventory stored before the node
   * sent it. The NUMA nodes and CPUs closest to the GPU; the CPUs as the
   * kernel's list ("0-23,48-71"). */
  numa_node_ids?: number[]
  cpu_affinity_list?: string | null
  /** NVLink: the links the GPU has, the ones active now, their version
   * ("4.0"), and how many active links lead to an NVSwitch or a GPU. */
  nvlink_link_count?: number | null
  nvlink_active_link_count?: number | null
  nvlink_version?: string | null
  nvlink_active_links_to_nvswitch?: number | null
  nvlink_active_links_to_gpu?: number | null
  /** The NVLink fabric on NVSwitch systems: not-started, in-progress or
   * completed; its health once completed; the driver's error. */
  nvlink_fabric_state?: string | null
  nvlink_fabric_health?: string | null
  nvlink_fabric_error?: string | null
  /** The IOMMU mode of the GPU's PCI device: off, passthrough, translated,
   * or the kernel's own type. */
  iommu_mode?: string | null
}

/** How two GPUs of the machine are connected, one per unordered pair. */
export interface GpuPairConnection {
  compute_device_id_a: string
  compute_device_id_b: string
  /** single-pcie-switch (PIX), multiple-pcie-switches (PXB), host-bridge
   * (PHB), numa-node-interconnect (NODE), cpu-interconnect (SYS) or
   * same-board. */
  pcie_path: string | null
  nvlink_direct_link_count: number | null
  nvlink_through_nvswitch: boolean | null
  /** Whether the driver allows direct copies from a to b: "ok" or its reason. */
  p2p_read: string | null
  p2p_write: string | null
  p2p_atomics: string | null
  p2p_nvlink: string | null
  p2p_pcie: string | null
}

export interface NodeHardwareInventory {
  schema_version: number
  observed_at: string
  operating_system: {
    id: string | null
    name: string | null
    version: string | null
    build_id: string | null
    architecture: string | null
    /** Opaque diagnostic metadata; never parse application data from this value. */
    description: string | null
    kernel_name: string | null
    kernel_version: string | null
    libc_name: string | null
    libc_version: string | null
    /** The operating system installation's identity (/etc/machine-id); a
     * hardware fingerprint signal — survives a node reinstall, changes on an
     * OS reinstall. */
    machine_id: string | null
  }
  system: {
    vendor: string | null
    model: string | null
    model_identifier: string | null
    display_name: string | null
    sku: string | null
    environment_type: 'physical' | 'virtual-machine' | 'container' | null
    identity_source: HardwareIdentitySource | null
    vendor_display_name: string | null
    product_name: string | null
    product_version: string | null
    product_family: string | null
    /** The DMI identity facts of the hardware fingerprint: the SMBIOS system
     * UUID and the system and chassis serials — they identify one machine, not
     * just its model; null without the install-time read grant. */
    product_uuid: string | null
    serial: string | null
    chassis_serial: string | null
  }
  baseboard: {
    vendor: string | null
    vendor_display_name: string | null
    model: string | null
    model_identifier: string | null
    version: string | null
    /** The board serial, a hardware fingerprint signal. */
    serial: string | null
  } | null
  firmware: {
    vendor: string | null
    vendor_display_name: string | null
    version: string | null
    release_date: string | null
  } | null
  processors: Array<{
    processor_id: string | null
    kind: 'cpu' | 'gpu' | 'npu' | 'hpu' | 'tpu' | 'other' | null
    vendor: string | null
    model: string | null
    display_name: string | null
    architecture: string | null
    instruction_set: string | null
    identity_source: HardwareIdentitySource | null
  }>
  compute_devices: ComputeDeviceIdentity[]
  /** The hardware fingerprint's machine-identity signals: the TPM endorsement
   * key's public half (one opaque string), the physical interfaces' MAC
   * addresses, the local disks' serials. Each an honest absence. */
  tpm_ek_public_key: string | null
  network_interface_mac_addresses: string[]
  disk_serial_numbers: string[]
  /** The machine's local disks; empty from a node that reports none. */
  disks: DiskIdentity[]
  /** The machine's local filesystems, once each; their usage rides the
   * node's telemetry, keyed by `device`. */
  filesystems: FilesystemIdentity[]
  /** The machine's CPUs and memory as installed; null when not reported. */
  logical_cpu_count: number | null
  physical_cpu_core_count: number | null
  memory_total_bytes: number | null
  swap_total_bytes: number | null
  /** How the GPUs are connected to each other; absent in an inventory stored
   * before the node sent it. */
  gpu_pair_connections?: GpuPairConnection[]
}

/** One local whole disk. Absent facts are null, never placeholders. */
export interface DiskIdentity {
  /** The kernel's name ("nvme0n1", "sda"). */
  name: string
  model: string | null
  vendor: string | null
  size_bytes: number | null
  /** "nvme", "ssd", or "hdd"; null when the node cannot tell. */
  media: string | null
  removable: boolean | null
}

/** One local filesystem, once however many times it is mounted. */
export interface FilesystemIdentity {
  device: string
  type: string
  /** The mount point it is read by: the shortest one. */
  mount_point: string
  other_mount_points: string[]
  read_only: boolean
  /** The disk it lives on, by `DiskIdentity.name`; null when not traceable. */
  disk_name: string | null
  /** The Kubernetes volume's name when this is a volume Kubernetes mounted for
   * one of its pods; null for the machine's own filesystems. */
  kubernetes_volume_name: string | null
}

/** One hardware provider's detection outcome, the capability-based detection
 * contract the node reports: the overall verdict, the devices found even when
 * unusable, and every capability with one of four states — the panel renders
 * the reason verbatim; it is the node's own operator-facing text. */
export interface NodeProviderDetection {
  provider_name: string
  /** Why a provider that never applies on this platform carries no
   * hardware here; empty for every real verdict. */
  not_applicable_reason?: string
  overall:
    | 'unspecified'
    | 'not_applicable'
    | 'fully_capable'
    | 'partially_capable'
    | 'hardware_present_but_unusable'
    | 'not_present'
  devices: NodeDetectedHardware[]
  capabilities: NodeProviderCapability[]
  /** The dependency-version record the gates read (the driver, the NVML
   * library, CUDA, the container toolkit) — the debugging pair: a behavior
   * and the stack it happened on. Absent when a dependency's gate failed or
   * its backend cannot report it. */
  dependency_versions: NodeProviderDependencyVersion[]
  /** What the node ran for this detection and what came back, always — the
   * detection details the panel shows, so a verdict that looks wrong is
   * inspected from the exact raw answer the node read. */
  probe_evidence: NodeProbeEvidence[]
}

/** One probe a detection ran, with what came back — the transparency record
 * every detection carries, always: the command line (or the read described
 * as one line), the raw output redacted and bounded, and the probe's own
 * failure text when it failed. */
export interface NodeProbeEvidence {
  probe: string
  output: string
  error: string
}

/** What the node's container-runtime probe ran and what came back, as it
 * reports in its hello: the probe's reason with its code, message, and
 * context when the probe refused container execution, plus one evidence
 * entry per ordered check. `null` until the node has said hello, never an
 * empty list that would read as "the probe ran nothing". */
export interface NodeContainerRuntimeProbeError {
  code: string
  message: string
  retryable: boolean
  context: Record<string, string>
}

export interface NodeContainerRuntimeProbe {
  error: NodeContainerRuntimeProbeError | null
  evidence: NodeProbeEvidence[]
}

/** One dependency's version, as the detection chain read it; the version is
 * the vendor's own spelling, never normalized. */
export interface NodeProviderDependencyVersion {
  name: string
  /** The vendor's own version spelling; empty unless the state is
   * available. */
  version: string
  /** The gate's verdict. Every expected dependency carries a row whatever
   * the verdict: an absent row leaves the operator guessing, and the
   * absent row is often the diagnostic itself. */
  state: 'available' | 'not_checked' | 'unavailable' | 'not_applicable'
  /** The operator-facing reason when the state is anything but available.
   * UI strings never contain em dashes. */
  reason: string
  /** The finding's boundary as the node determined it from what it found:
   * host (on the machine) or containerized (packaged as an image);
   * unspecified when the gate could not run. The panel renders this field;
   * it never re-derives a form from a name. */
  form?: 'host' | 'containerized' | 'unspecified'
}

/** One inference engine's presence-check outcome, as the node reports it in
 * its hello: whether the engine is installed as a launchable host process,
 * the engine's own version spelling when it is installed and reports one,
 * and the node's own operator-facing reason for every verdict but detected
 * — the panel renders it verbatim, never re-derived. */
export interface NodeInferenceEngineDetection {
  engine_name: string
  status: 'detected' | 'not_detected' | 'unspecified'
  version: string
  reason: string
  /** What the node ran to find this engine and what came back, always. */
  probe_evidence: NodeProbeEvidence[]
}

/** One capability of one provider. `reason` carries the operator action when
 * unavailable, the blocking prerequisite when not checked, and the platform
 * reason when not applicable; empty when available. */
export interface NodeProviderCapability {
  name: string
  status: 'available' | 'unavailable' | 'not_checked' | 'not_applicable'
  reason: string
}

/** One device the detection chain found, reported even when unusable. */
export interface NodeDetectedHardware {
  device_identifier: string
  vendor: string
  model_name: string
  pci_identifier: string
  /** The GPU core count the platform stated for this device in its own
   * hardware report; 0 when the platform states none. */
  gpu_core_count: number
  /** `not_supported`: found, but this release does not include support for
   * its vendor. */
  usability: 'usable' | 'driver_failed' | 'unknown' | 'not_supported'
  usability_detail: string
}

/** The same inventory the control-plane REST API reports, keyed by the stable
 * `compute_device_id` / `processor_id` instead of sent as a list. This is the
 * shape the `inference_node_inventory` channel pushes and the only one the
 * browser joins telemetry against, so telemetry and hardware agree on a key.
 */
export interface KeyedNodeHardwareInventory {
  schema_version: number
  observed_at: string
  operating_system: NodeHardwareInventory['operating_system']
  system: NodeHardwareInventory['system']
  baseboard: NodeHardwareInventory['baseboard']
  firmware: NodeHardwareInventory['firmware']
  processors_by_id: Record<string, NodeHardwareInventory['processors'][number]>
  compute_devices_by_id: Record<string, ComputeDeviceIdentity>
  /** The hardware fingerprint's machine-identity signals, as the inventory
   * carries them: the TPM endorsement key's public half, the physical
   * interfaces' MAC addresses, the local disks' serials. */
  tpm_ek_public_key: NodeHardwareInventory['tpm_ek_public_key']
  network_interface_mac_addresses: NodeHardwareInventory['network_interface_mac_addresses']
  disk_serial_numbers: NodeHardwareInventory['disk_serial_numbers']
  disks: NodeHardwareInventory['disks']
  filesystems: NodeHardwareInventory['filesystems']
  logical_cpu_count: NodeHardwareInventory['logical_cpu_count']
  physical_cpu_core_count: NodeHardwareInventory['physical_cpu_core_count']
  memory_total_bytes: NodeHardwareInventory['memory_total_bytes']
  swap_total_bytes: NodeHardwareInventory['swap_total_bytes']
  gpu_pair_connections?: NodeHardwareInventory['gpu_pair_connections']
}

/** One candidate registration a hardware fingerprint proposal names. */
export interface HardwareFingerprintCandidateView {
  inference_node_id: string
  display_name: string | null
  last_contact_at: string | null
}

/** A registration's stored hardware fingerprint answer: its match, the
 * candidates it named, and the operator's resolution of the proposal. */
export interface HardwareFingerprintProposalView {
  /** `single_candidate`, `ambiguous`, or `no_match`. */
  match_status: string
  /** The canonical tier name the match answered from, null on no match. */
  matched_tier: string | null
  candidates: HardwareFingerprintCandidateView[]
  /** `confirmed`, `declined`, or null while the proposal waits for an answer. */
  resolution: string | null
  resolved_at: string | null
  resolved_by_username: string | null
}

/** What the control-plane backend instance that answered says its own version is. Read by the
 * header and footer; an inference node's version is a separate per-node number on Servers, and the
 * two differ legitimately while an upgrade is in progress.
 */
export interface ControlPlaneVersionResponse {
  control_plane_version: string
  /** True when the control plane runs from a development checkout: its version is
   * labelled "dev". */
  development_checkout: boolean
  /** Every flagged feature by name, on or off for this control plane; a feature not
   * listed is always on (control_plane/feature_flags.py). */
  features: Record<string, boolean>
}

/** One inference node as the control-plane API reports it. Mirrors the
 * control-plane Pydantic `InferenceNodeResponse` field-for-field; `inference_node_id`
 * is its immutable id.
 */
export interface InferenceNodeResponse {
  inference_node_id: string
  /** The name every surface shows: the nickname, or the hostname when none was given.
   * The control plane derives it; the page shows it as is. */
  display_name: string
  /** The name an operator gave the node; null when none was given. */
  nickname: string | null
  /** What the node reports on every connection. */
  hostname: string
  /** The version of the software the inference node reported at its last hello. */
  lifecycle_manager_version: string
  execution_class: string
  /** The deployment plan formats the node's software runs, as it last reported them;
   * empty for a node that runs none. */
  supported_deployment_plan_format_versions: number[]
  container_runtime: string
  container_runtime_version: string
  administrative_state: 'active' | 'removed'
  administrative_state_changed_at: string
  /** The node's maintenance as it last reported it; null for a node that reported none
   * (an earlier release, or none since it connected): it takes work. */
  maintenance: InferenceNodeMaintenance | null
  /** The card's words for the maintenance and why each action is unavailable, decided by
   * the control plane. */
  maintenance_display: InferenceNodeMaintenanceDisplay
  /** The raw connection status from the session lease, kept for diagnosis; what the
   * pages show is `operator_connection_status`. */
  connection_status: 'connected' | 'disconnected' | 'lost'
  /** The connection as the operator reads it, decided by the control plane. */
  operator_connection_status: OperatorConnectionStatus
  scheduling_eligible: boolean
  active_control_plane_node_id: string | null
  active_cp_backend_instance_id: string | null
  active_inference_node_session_id: string | null
  session_lease_expires_at: string | null
  last_contact_at: string | null
  latest_snapshot_at: string | null
  observed_state_revision: number
  applied_desired_state_revision: number
  hardware_inventory?: NodeHardwareInventory | null
  /** The node's full hardware provider detections, as reported in its hello:
   * each platform-instantiated provider's overall verdict, the devices it found
   * (even when unusable), and every capability with its four-state status and
   * the node's own operator-facing reason. `null` until the node has said
   * hello, and when its hello carries none (hardware discovery failed before
   * any provider was probed). */
  provider_detections?: NodeProviderDetection[] | null
  /** The node's inference-engine detections, as reported in its hello: one
   * presence check per engine the node can start as a host process, detected
   * with its version or not detected with the reason and next step. `null`
   * until the node has said hello. */
  inference_engine_detections?: NodeInferenceEngineDetection[] | null
  container_runtime_probe?: NodeContainerRuntimeProbe | null
  /** How this node's software is running: 'installed' (a release
   * directory) or 'development' (a working tree); empty until the node has
   * said hello. */
  installation?: string
  /** Why the node cannot be updated from the control plane, in operator
   * words; null when it can. The software update action stays drawn and is
   * disabled with this reason. */
  software_update_unavailable_reason?: string | null
  /** This inference node's data directory and cached file set directory, as it reported
   * them. `null` until a snapshot has carried them. The data directory is an
   * installation setting and read-only everywhere in the UI; the model weights
   * directory is changed from the server card's Config tab. */
  data_directories?: NodeDataDirectories | null
  /** The node's GPU health monitoring state: 'running', 'not_applicable' (no
   * NVIDIA GPU or no container runtime, so the node collects no GPU health metrics
   * by design), or 'failed' (the exporter should run but does not). `null` until the
   * node has reported one: never read as either. */
  gpu_health_monitoring_state?: 'running' | 'not_applicable' | 'failed' | null
  /** The complete operator-facing reason, including the exporter's own error,
   * when the state is 'failed'; null otherwise. */
  gpu_health_monitoring_failure_reason?: string | null
  /** The error report the failure wrote, to open from the card; null when the
   * failure wrote none. */
  gpu_health_monitoring_error_report_id?: string | null
  /** The node's own report of its VictoriaMetrics connection, including the error
   * detail when it could not connect. `null` until the node reports one. */
  victoria_metrics_connection?: InferenceNodeConnectionReport | null
  /** The node's outbound connection to the API gateway. */
  inference_gateway_connection?: InferenceNodeConnectionReport | null
  /** The node's own report of its management-stream connection to the
   * control plane: the address it dialed and the phase at reporting time. */
  management_connection?: InferenceNodeConnectionReport | null
  /** The control plane's sentence when the node's connection runs through an
   * address it used before because no announced control-plane address could be
   * reached, with the next step; `null` while it runs through an announced
   * address, and while it is not connected. */
  control_plane_address_fallback?: string | null
  /** The node's own report of its latest new connection to the control plane for a
   * file transfer: the address it dialed, the phase, and the error when it failed.
   * `null` until the node reports one. */
  file_transfers_connection?: InferenceNodeConnectionReport | null
  /** Why the last desired state the control plane sent failed to apply on the node,
   * or `null` when the applied revision is the intended one. */
  desired_state_error?: InferenceNodeErrorReport | null
  /** The source address of the node's current connection as the control plane
   * saw it; `null` while the node holds no connection. Through port mapping or
   * a load balancer it can be a gateway's address. */
  observed_lan_address?: string | null
  /** The address the license server saw for the node's internet traffic, with
   * when the node received it; `null` when never observed. Diagnostic only. */
  observed_public_address?: ObservedPublicAddress | null
  /** The hardware fingerprint's stored first answer for this registration: `null`
   * until the node has answered its identity signals, then the proposal the card's
   * banner renders (its match, its candidates, and the operator's resolution). */
  hardware_fingerprint_proposal: HardwareFingerprintProposalView | null
  /** Why the node's newest session ended, when a failure ended it: the control
   * plane's sentence for the card and the error report behind it. `null` while
   * connected, and when the last session ended normally. */
  last_connection_failure: InferenceNodeConnectionFailure | null
  /** The update_required state: the node's software is too old for this control
   * plane. Its models keep serving; the control plane changes nothing on it until it
   * is updated, and it is no deploy target. */
  update_required: boolean
  /** The control plane's sentence for a node in that state: what happened, why, and
   * the next step (Servers, the node's menu, Software update; or the install command
   * when no update can reach it). `null` when the node is not in the state. */
  update_required_reason: string | null
}

/** The control plane's `OperatorConnectionStatus`: a node's connection as the operator
 * reads it. `degraded` is a connected node whose other connections (API gateway,
 * metrics, file transfers) do not all work; `reconnecting` is a node whose connection
 * ended 10 seconds to a minute ago and that is not back yet (before that it still reads
 * `connected`); `updating` and `update_failed` are the raw
 * status explained by a software update the operator requested. The page shows `label`
 * and `message` as they are. */
export interface OperatorConnectionStatus {
  status: 'connected' | 'degraded' | 'reconnecting' | 'updating' | 'update_failed' | 'disconnected' | 'lost'
  label: string
  message: string
  /** The error report the software update wrote, for update_failed; null otherwise. */
  error_report_id: string | null
}

/** The control plane's `LastConnectionFailure`. */
export interface InferenceNodeConnectionFailure {
  error_code: string
  /** The error report the failure wrote; `null` for an expected refusal that wrote
   * none (a node whose software is newer than the control plane's). */
  error_report_id: string | null
  ended_at: string
  message: string
}

/** The contract's `ObservedPublicAddress`. */
export interface ObservedPublicAddress {
  address: string
  observed_at: string
}

/** The contract's `ErrorDetail`, kept complete: code, message, retry classification
 * and context. The card shows `message`; the rest stays available to the API. */
export interface InferenceNodeErrorReport {
  code: string
  message: string
  retryable: boolean
  context: Record<string, string>
}

/** A connection attempt an inference node reported, keyed by the same fields the
 * node sends: kind, phase, endpoint, and the error when the phase is a failure. */
export interface InferenceNodeConnectionReport {
  kind: string
  phase: string
  /** Null when the inference node reported none (a file transfers connection before
   * its first transfer). */
  endpoint: string | null
  changed_at: string | null
  error?: InferenceNodeErrorReport
}

/** The contract's `NodeDataDirectories`: the inference node's data directory and its
 * cached file set directory. Paths are absolute; an empty string means the inference node
 * could not resolve it. */
export interface NodeDataDirectories {
  data_directory: string
  cached_file_set_directory: string
}

export type DockerRuntimeCheckResult = 'passed' | 'failed' | 'skipped'

export interface DockerRuntimeCheck {
  name: string
  result: DockerRuntimeCheckResult
  detail: string | null
  elapsed_milliseconds: number
}

export interface DockerContainerVerificationResult {
  inference_node_id: string
  request_id: string
  state: 'running' | 'completed'
  succeeded: boolean | null
  reason_code: string | null
  message: string | null
  retryable: boolean
  checks: DockerRuntimeCheck[]
  container_removed: boolean | null
  container_removal_detail: string | null
  observed_at: string | null
}

export interface VolumeMount {
  name: string
  mount_path: string
  host_path: string
}

/**
 * VictoriaMetrics time-series shapes. Field names mirror the control-plane
 * Pydantic models in control_plane/api_gateway_sparklines.py.
 */
export interface TimeSeriesPoint {
  timestamp: number
  value: number
}

export interface TimeSeriesResponse {
  metric_name: string
  /** Structured PromQL labels (e.g. { model: "qwen36-35b-a3b" }) for matching series. */
  labels?: Record<string, string>
  points: TimeSeriesPoint[]
}

export interface MultiSeriesResponse {
  series: TimeSeriesResponse[]
}

export type TabType = 'resources' | 'pods'

export interface ModelFile {
  name: string
  filename: string
  path: string
  full_path: string
  size: number
  size_formatted: string
  modified: number
  modified_formatted: string
  extension: string
  parent_dir: string | null
  parts: number
  repo_id?: string
  hf_url?: string
}

export interface ModelsInfo {
  exists: boolean
  path: string
  readable: boolean
  model_count: number
  total_size: number
  total_size_formatted: string
}

export interface DiskUsageCategory {
  value_bytes: number
  error: string | null
}

export interface StorageInfo {
  total_space: number
  free_space: number
  used_space: number
  model_weights: DiskUsageCategory
  model_containers: DiskUsageCategory
  os_containers: DiskUsageCategory
  others: DiskUsageCategory
}

export interface InferenceService {
  name: string
  namespace: string
  runtime?: string
  url?: string
  internal_url?: string
  ready: boolean
  status: string
  created_at?: string
  model_uri?: string
  image?: string
  command?: string[]
  args?: string[]
  annotations?: Record<string, string>
  vram_model_gi?: number  // Model VRAM allocation in GiB per GPU
  vram_total_gi?: number  // Total configured VRAM allocation in GiB per GPU
  gpu_count?: number
  // Explicit placement intent. Missing means unknown; never infer indices.
  gpu_indices?: number[] | null
}

export interface InferenceServiceWithPods {
  inferenceservice: InferenceService
  pods: Pod[]
  // Enrichment fields added by backend pod_grouping (InferenceServiceResult)
  effective_status?: string
  has_active_errors?: boolean
  diagnostic_events?: DiagnosticEvent[]
  // Desired replica count from spec.predictor.minReplicas (KServe default 1).
  desired_replicas?: number
  // Per-status count lines for live (non-terminal) pods vs desired_replicas.
  // Backend-computed (PodStatusSummaryBuilder) so the denominator is never raw
  // pod count, which also includes terminal eviction corpses (#423).
  pod_status_summary?: PodStatusSummaryLine[]
  // Terminal pod corpses (evicted/completed/failed) that Kubernetes has not
  // garbage-collected, reported separately from the live readiness fraction.
  terminal_pod_summary?: TerminalPodSummary | null
}

/** One display line for a pod status count on a model card, e.g. "1/1 Ready". */
export interface PodStatusSummaryLine {
  status: string
  count: number
  total: number
  is_healthy: boolean
}

/** Summary of terminal pod corpses Kubernetes never garbage-collected (#423). */
export interface TerminalPodSummary {
  count: number
  dominant_reason: string
}

/** Diagnostic event emitted by the backend's event timeline builder. */
export interface DiagnosticEvent {
  ts?: string | null
  src?: string
  type?: string
  msg?: string
}

/** OpenAI-compatible model entry returned by /v1/models endpoint. */
export interface OpenAiModelEntry {
  id: string
  object?: string
  created?: number
  owned_by?: string
}



export interface ServiceWithPods {
  service: {
    name: string
    namespace: string
    port?: number
    internal_url?: string
  }
  pods: Pod[]
}

export interface StandalonePodsGroup {
  pods: Pod[]
}

export interface ApiKeyResponse {
  name: string
  key: string
  last_used: string | null
  total_tokens: number | null
}

/**
 * Context a hosting page provides to ModelIntegrationMenu. Every field is optional:
 * the menu hides any action whose required context is missing, so a page that lacks
 * some data shows fewer items and never a broken click. Values must come from
 * explicit associations (the gateway route, the catalog entry), never from name
 * matching.
 */
export interface ModelIntegrationContext {
  /** Gateway ai_model_id. Absent when the hosting page cannot resolve it. */
  aiModelId?: string | null
  /** Deploy profile path, if known. */
  deployProfilePath?: string | null
  /** Gateway schemas ('openai' | 'anthropic' | 'passthrough'), if known. */
  schemas?: string[] | null
  /** The inference services behind this row, for undeploy. Absent on pages
   * that cannot resolve them, and the undeploy item stays away. */
  inferenceServiceIds?: string[] | null
  /** True when the control plane says this row's inference node is lost (not
   * heard from): undeploy's wording tells the operator the machine is gone,
   * instead of implying the node will stop containers. */
  undeployNodeIsLost?: boolean
}

/** An inference node's maintenance as it last reported it. */
export interface InferenceNodeMaintenance {
  phase: 'accepting-work' | 'entering-maintenance' | 'in-maintenance'
  reason: 'operator-requested' | 'software-update' | 'machine-shutdown' | null
  note: string | null
  requester: {
    kind: 'control-plane-request' | 'node-command-user' | 'node-automatic'
    request_id: string | null
    node_command_user: string | null
  } | null
  /** ISO 8601, while entering maintenance: when the node stops what still runs. */
  grace_period_ends_at: string | null
  changed_at: string | null
  /** ISO 8601: when the control plane last heard this maintenance from the node. */
  observed_at: string | null
}

/** What a node's card shows of its maintenance, decided by the control plane. */
export interface InferenceNodeMaintenanceDisplay {
  /** Whether the node is entering or in maintenance: the card draws the maintenance
   * badge beside the connection badge then, as it draws the update_required badge. */
  in_maintenance: boolean
  label: string
  message: string
  start_unavailable_reason: string | null
  end_unavailable_reason: string | null
}
