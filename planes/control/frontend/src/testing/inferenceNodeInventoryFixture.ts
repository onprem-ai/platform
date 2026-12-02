/**
 * A typed `inference_node_inventory` entry with two GPUs.
 *
 * The hardware inventory is the operator-visible shape the control plane keys by
 * compute device id; `provider_device_id` is the GPU UUID the deploy command takes.
 * Telemetry is keyed by compute device id too, so a join with telemetry is by that id
 * and not by the UUID.
 */
import type {
  InferenceNodeInventoryEntry,
  InferenceNodeOverview,
  InferenceNodeStats,
} from '@/stores/liveStats'
import type {
  ComputeDeviceIdentity,
  HardwareFingerprintProposalView,
  KeyedNodeHardwareInventory,
  NodeDataDirectories,
  NodeInferenceEngineDetection,
  NodeProviderDetection,
} from '@/types'
import { GPU_UUID_A, GPU_UUID_B } from '@/testing/inferenceServiceInventoryFixture'

export function computeDeviceFixture(
  overrides: Partial<ComputeDeviceIdentity> = {},
): ComputeDeviceIdentity {
  return {
    compute_device_id: 'gpu-0',
    kind: 'gpu',
    vendor: 'NVIDIA',
    model: 'RTX PRO 6000 Blackwell Workstation Edition',
    display_name: 'NVIDIA RTX PRO 6000 Blackwell',
    provider: 'nvml',
    provider_device_id: GPU_UUID_A,
    pci: null,
    parent_compute_device_id: null,
    partition_profile: null,
    memory: { model: 'dedicated', capacity_bytes: 96 * 1024 ** 3 },
    access_backends: [],
    capabilities: [],
    identity_source: null,
    compute_capability: '12.0',
    ...overrides,
  }
}

function hardwareInventoryFixture(
  computeDevices: ComputeDeviceIdentity[],
): KeyedNodeHardwareInventory {
  return {
    schema_version: 1,
    observed_at: '2026-09-06T09:00:00Z',
    operating_system: {
      id: 'ubuntu', name: 'Ubuntu', version: '24.04', build_id: null, architecture: 'x86_64',
      description: null, kernel_name: 'Linux', kernel_version: '6.17.0', libc_name: 'glibc',
      libc_version: '2.39', machine_id: 'a1b2c3d4e5f60718293a4b5c6d7e8f9a',
    },
    system: {
      vendor: 'Supermicro', model: 'AS-4125GS', model_identifier: null, display_name: null,
      sku: null, environment_type: 'physical', identity_source: null,
      vendor_display_name: 'Supermicro', product_name: 'AS-4125GS', product_version: null,
      product_family: null, product_uuid: '4c4c4544-0042-3510-8054-b4c04f4e3510',
      serial: 'S1234567890', chassis_serial: 'C1122334455',
    },
    baseboard: null,
    firmware: null,
    processors_by_id: {},
    compute_devices_by_id: Object.fromEntries(
      computeDevices.map((device) => [device.compute_device_id, device]),
    ),
    tpm_ek_public_key: null,
    network_interface_mac_addresses: ['aa:bb:cc:dd:ee:01'],
    disk_serial_numbers: ['S6854000000'],
    // One NVMe disk carrying the root, the EFI partition, and a data volume
    // Kubernetes also mounts: the shape of a typical inference node.
    disks: [{
      name: 'nvme0n1', model: 'WD_BLACK SN7100 1TB', vendor: null,
      size_bytes: 1_000_204_886_016, media: 'nvme', removable: false,
    }],
    filesystems: [
      {
        device: '/dev/mapper/vg-root', type: 'btrfs', mount_point: '/',
        other_mount_points: [], read_only: false, disk_name: 'nvme0n1', kubernetes_volume_name: null,
      },
      {
        device: '/dev/nvme0n1p1', type: 'vfat', mount_point: '/boot/efi',
        other_mount_points: [], read_only: false, disk_name: 'nvme0n1', kubernetes_volume_name: null,
      },
      {
        device: '/dev/mapper/vg-data', type: 'xfs', mount_point: '/persistent',
        other_mount_points: ['/var/lib/kubelet/pods/abc/volumes/x'], read_only: false, disk_name: 'nvme0n1',
        kubernetes_volume_name: null,
      },
    ],
    logical_cpu_count: 64,
    physical_cpu_core_count: 32,
    memory_total_bytes: 512 * 1024 ** 3,
    swap_total_bytes: 8 * 1024 ** 3,
  }
}

function statsFixture(): InferenceNodeStats {
  return {
    inference_node_id: 'node-1',
    telemetry_sequence: 42,
    observed_at: '2026-09-06T09:05:00Z',
    cached_at: '2026-09-06T09:05:00Z',
    expires_at: '2026-09-06T09:05:30Z',
    host: {
      cpu_utilization_percent: 12,
      memory_total_bytes: 512 * 1024 ** 3,
      memory_used_bytes: 64 * 1024 ** 3,
      memory_utilization_percent: 12.5,
      swap_used_bytes: 1024 ** 3,
      filesystem_usage: [
        {
          device: '/dev/mapper/vg-root', total_bytes: 68_719_476_736, used_bytes: 27_081_547_776,
          available_bytes: 38_762_668_032, used_percent: 41.1, error: null,
        },
        {
          device: '/dev/nvme0n1p1', total_bytes: 535_805_952, used_bytes: 3_985_408,
          available_bytes: 531_820_544, used_percent: 0.7, error: null,
        },
        {
          device: '/dev/mapper/vg-data', total_bytes: 824_230_019_072, used_bytes: 556_072_202_240,
          available_bytes: 268_157_816_832, used_percent: 67.5, error: null,
        },
      ],
    },
    gpu_devices_by_id: {
      'gpu-0': {
        compute_device_id: 'gpu-0', gpu_uuid: GPU_UUID_A, pci_bus_id: '0000:01:00.0',
        vendor: 'NVIDIA', model_name: 'RTX PRO 6000', vram_total_bytes: 96 * 1024 ** 3,
        vram_used_bytes: 61 * 1024 ** 3, gpu_utilization_percent: 74,
        temperature_celsius: 61, power_usage_watts: 410, health: 'healthy',
        mig_devices_by_id: {},
      },
    },
  }
}

/** What a Linux inference node installed as a system service reports. */
export function nodeDataDirectoriesFixture(
  overrides: Partial<NodeDataDirectories> = {},
): NodeDataDirectories {
  return {
    data_directory: '/var/lib/onprem-ai/inference-node',
    cached_file_set_directory: '/var/lib/onprem-ai/inference-node/cached-file-sets',
    ...overrides,
  }
}

const overviewFixture = (
  hardware: KeyedNodeHardwareInventory,
  dataDirectories: NodeDataDirectories | null,
): InferenceNodeOverview => ({
  inference_node_id: 'node-1',
  display_name: 'gpu-host-01',
  nickname: null,
  hostname: 'gpu-host-01',
  lifecycle_manager_version: 'v1.4.2',
  supported_deployment_plan_format_versions: [2],
  execution_class: 'container',
  container_runtime: 'docker',
  container_runtime_version: '27.3.1',
  administrative_state: 'active',
  administrative_state_changed_at: '2026-09-01T00:00:00Z',
  connection_status: 'connected',
  operator_connection_status: {
    status: 'connected',
    label: 'Connected',
    message: 'Inference node gpu-host-01 is connected to the control plane.',
    error_report_id: null,
  },
  scheduling_eligible: true,
  maintenance: {
    phase: 'accepting-work',
    reason: null,
    note: null,
    requester: null,
    grace_period_ends_at: null,
    changed_at: null,
    observed_at: null,
  },
  maintenance_display: {
    in_maintenance: false,
    label: 'Accepting work',
    message: 'gpu-host-1 takes work.',
    start_unavailable_reason: null,
    end_unavailable_reason: 'gpu-host-1 is not in maintenance.',
  },
  active_control_plane_node_id: 'cp-node-1',
  active_cp_backend_instance_id: 'cp-backend-instance-1',
  active_inference_node_session_id: 'session-1',
  session_lease_expires_at: '2026-09-01T00:05:00Z',
  last_contact_at: '2026-09-01T00:00:00Z',
  latest_snapshot_at: '2026-09-01T00:00:00Z',
  observed_state_revision: 4,
  applied_desired_state_revision: 4,
  hardware_inventory: hardware,
  // The node's provider and engine detections: null until the node has said
  // hello.
  provider_detections: null,
  inference_engine_detections: null,
  data_directories: dataDirectories,
  // Both stay null until the inference node reports them: a node that has
  // connected to metrics, or that failed to apply a desired state, fills them in.
  victoria_metrics_connection: null,
  inference_gateway_connection: null,
  control_plane_address_fallback: null,
  // No file transfer has opened a new connection yet: no report, no reason.
  file_transfers_connection: null,
  desired_state_error: null,
  // The hardware fingerprint's stored answer: null until the node has
  // answered its identity signals.
  hardware_fingerprint_proposal: null,
  // Connected, or its last session ended normally: no failure to show.
  last_connection_failure: null,
  update_required: false,
  update_required_reason: null,
})

export function inferenceNodeInventoryEntryFixture(
  computeDevices: ComputeDeviceIdentity[] = [
    computeDeviceFixture(),
    computeDeviceFixture({
      compute_device_id: 'gpu-1',
      provider_device_id: GPU_UUID_B,
      display_name: 'NVIDIA RTX PRO 6000 Blackwell',
    }),
  ],
  dataDirectories: NodeDataDirectories | null = nodeDataDirectoriesFixture(),
  providerDetections: NodeProviderDetection[] | null = null,
  engineDetections: NodeInferenceEngineDetection[] | null = null,
): InferenceNodeInventoryEntry {
  return {
    inference_node_id: 'node-1',
    overview: Object.assign(
      overviewFixture(hardwareInventoryFixture(computeDevices), dataDirectories),
      { provider_detections: providerDetections, inference_engine_detections: engineDetections },
    ),
    stats: statsFixture(),
  }
}

/** A fully capable NVIDIA detection: one GPU, every capability available —
 * the panel's healthy Hardware block. */
export function fullyCapableNvidiaDetectionFixture(): NodeProviderDetection {
  return {
    provider_name: 'nvidia',
    overall: 'fully_capable',
    devices: [
      {
        device_identifier: 'GPU-5c0a',
        vendor: 'nvidia',
        model_name: 'NVIDIA RTX PRO 6000 Blackwell',
        pci_identifier: '10de:2bb1',
        gpu_core_count: 0,
        usability: 'usable',
        usability_detail: '',
      },
    ],
    capabilities: [
      { name: 'inference_direct_process', status: 'available', reason: '' },
      { name: 'inference_container', status: 'available', reason: '' },
      { name: 'monitoring_per_process', status: 'available', reason: '' },
      { name: 'monitoring_device_health', status: 'available', reason: '' },
    ],
    dependency_versions: [
      { name: 'driver', version: '595.71.05', state: 'available', reason: '', form: 'host' },
      { name: 'nvml-library', version: '13.0.0', state: 'available', reason: '', form: 'host' },
      { name: 'cuda', version: '13.2', state: 'available', reason: '', form: 'host' },
      {
        name: 'cuda-toolkit',
        version: '',
        state: 'unavailable',
        reason:
          'no CUDA toolkit on this host; container engines bring their own, so this matters only for direct-process GPU engines',
        form: 'host',
      },
      { name: 'nvidia-container-toolkit', version: '1.19.1', state: 'available', reason: '', form: 'host' },
      { name: 'dcgm-exporter', version: '4.8.3', state: 'available', reason: '', form: 'containerized' },
    ],
    probe_evidence: [
      {
        probe: 'read /sys/bus/pci/devices for 10de display controllers (the kernel\'s PCI device list)',
        output: '0000:01:00.0 10de:2bb1',
        error: '',
      },
    ],
  }
}

/** A not-present vendor detection — the gate-1 answer for a vendor this
 * node's platform checked and whose hardware is not in the machine: the
 * panel's compact "checked, no hardware found" line. */
export function notPresentAmdDetectionFixture(): NodeProviderDetection {
  return {
    provider_name: 'amd',
    overall: 'not_present',
    devices: [],
    capabilities: [
      {
        name: 'inference_container',
        status: 'not_checked',
        reason:
          'not checked: no AMD GPU was found in this machine (the node looked at this '
          + "machine's PCI device list for AMD display controllers and at its device nodes), "
          + 'so this capability could not be tested',
      },
      {
        name: 'inference_direct_process',
        status: 'not_checked',
        reason:
          'not checked: no AMD GPU was found in this machine (the node looked at this '
          + "machine's PCI device list for AMD display controllers and at its device nodes), "
          + 'so this capability could not be tested',
      },
    ],
    dependency_versions: [],
    probe_evidence: [],
  }
}

/** A not-present Intel detection, the second checked-and-absent vendor a
 * Linux node reports. */
export function notPresentIntelDetectionFixture(): NodeProviderDetection {
  return {
    provider_name: 'intel',
    overall: 'not_present',
    devices: [],
    capabilities: [
      {
        name: 'inference_container',
        status: 'not_checked',
        reason:
          'not checked: no Intel GPU was found in this machine (the node looked at this '
          + "machine's PCI device list for Intel display controllers), so this capability "
          + 'could not be tested',
      },
    ],
    dependency_versions: [],
    probe_evidence: [],
  }
}

/** The engine presence detections a node reports: one check per engine it
 * can start as a host process — llama-server detected with its version, the
 * rest not installed, each with the node's own reason and next step. */
export function inferenceEngineDetectionsFixture(): NodeInferenceEngineDetection[] {
  return [
    {
      engine_name: 'INFERENCE_ENGINE_LLAMA_SERVER',
      status: 'detected',
      version: 'b4500',
      reason: '',
      probe_evidence: [
        {
          probe: 'locate llama-server on this machine\'s PATH',
          output: '/usr/local/bin/llama-server',
          error: '',
        },
        {
          probe: '/usr/local/bin/llama-server --version',
          output: 'version: b4500 (commit abc)',
          error: '',
        },
      ],
    },
    {
      engine_name: 'INFERENCE_ENGINE_MLX_LM',
      status: 'not_detected',
      version: '',
      reason:
        'could not find the MLX-LM engine: the mlx_lm package is not installed for this '
        + 'python3: install it on this node (for example `python3 -m pip install mlx-lm`), '
        + 'then run `onprem-ai-node doctor` to confirm',
      probe_evidence: [
        {
          probe: 'locate python3 on this machine\'s PATH',
          output: '/usr/bin/python3',
          error: '',
        },
        {
          probe: `/usr/bin/python3 -c "import mlx_lm; print(getattr(mlx_lm, '__version__', ''))"`,
          output: "Traceback (most recent call last):\nModuleNotFoundError: No module named 'mlx_lm'",
          error: 'exit status 1',
        },
      ],
    },
    {
      engine_name: 'INFERENCE_ENGINE_OMLX',
      status: 'not_detected',
      version: '',
      reason:
        'could not find the oMLX engine: the omlx command is not on PATH; install oMLX on '
        + 'this node and put its omlx command on PATH, then run `onprem-ai-node doctor` to '
        + 'confirm',
      probe_evidence: [
        {
          probe: 'locate omlx on this machine\'s PATH',
          output: '',
          error: 'executable file not found in $PATH',
        },
      ],
    },
    {
      engine_name: 'INFERENCE_ENGINE_OLLAMA',
      status: 'detected',
      version: '',
      reason: '',
      probe_evidence: [
        {
          probe: 'locate ollama on this machine\'s PATH',
          output: '/usr/local/bin/ollama',
          error: '',
        },
        {
          probe: '/usr/local/bin/ollama --version',
          output: 'ollama version is 0.12.6',
          error: '',
        },
      ],
    },
  ]
}

/** A driver-failed NVIDIA detection: the GPU was found, the driver did not
 * answer, and every downstream capability is blocked — the panel's broken
 * Hardware block with the driver warning line. */
export function driverFailedNvidiaDetectionFixture(): NodeProviderDetection {
  return {
    provider_name: 'nvidia',
    overall: 'hardware_present_but_unusable',
    devices: [
      {
        device_identifier: '0000:01:00.0',
        vendor: 'nvidia',
        model_name: '',
        pci_identifier: '10de:2bb1',
        gpu_core_count: 0,
        usability: 'driver_failed',
        usability_detail:
          'NVML failed (NVML initialization failed: driver/library version mismatch); '
          + 'nvidia-smi also failed: nvidia-smi exited with code 255',
      },
    ],
    // No dependency versions: the driver gate failed, so nothing settled.
    dependency_versions: [],
    capabilities: [
      {
        name: 'inference_direct_process',
        status: 'unavailable',
        reason:
          'an NVIDIA GPU was found in this machine but the driver failed, so nothing can '
          + 'run on it: reinstall or update the NVIDIA driver, then run '
          + '`onprem-ai-node doctor` again',
      },
      {
        name: 'inference_container',
        status: 'not_checked',
        reason: 'not checked: the NVIDIA driver gate failed',
      },
      {
        name: 'monitoring_per_process',
        status: 'not_checked',
        reason: 'not checked: the NVIDIA driver gate failed',
      },
      {
        name: 'monitoring_device_health',
        status: 'not_checked',
        reason: 'not checked: the NVIDIA driver gate failed',
      },
    ],
    probe_evidence: [
      {
        probe: 'initialize the NVML library (the NVIDIA driver\'s monitoring interface) and count the GPUs it sees',
        output: '',
        error: 'NVML initialization failed: driver/library version mismatch',
      },
    ],
  }
}

/** An unusable Apple Metal detection — the Apple GPU was found but this
 * Mac's hardware report does not state its Metal support, so the node
 * could not determine whether Metal is usable: the panel's
 * "✓ 1x — not usable" row whose reason (the gate that could not run and
 * the next step) opens from the info icon. No `usability_detail`, and no
 * unavailable capability — the story lives on the blocked capabilities. */
export function unusableAppleMetalDetectionFixture(): NodeProviderDetection {
  const blockedReason =
    'not checked: the Metal framework gate could not run; the node read this Mac\'s '
    + 'hardware report twice (default detail and full detail; both raw reports are in this '
    + 'detection\'s details) and the Apple GPU\'s entry states no Metal support in any '
    + 'spelling the node knows; contact support with the detection details so the reading '
    + 'can be taught the new spelling'
  return {
    provider_name: 'apple-metal',
    overall: 'hardware_present_but_unusable',
    devices: [
      {
        device_identifier: 'Apple M3 Max',
        vendor: 'apple',
        model_name: 'Apple M3 Max',
        pci_identifier: '',
        gpu_core_count: 0,
        usability: 'unknown',
        usability_detail: '',
      },
    ],
    capabilities: [
      { name: 'inference_direct_process', status: 'not_checked', reason: blockedReason },
      {
        name: 'inference_container',
        status: 'not_applicable',
        reason:
          'not applicable: macOS executes containers inside a Linux virtual machine with no '
          + 'Metal passthrough, so no GPU reaches a container on a Mac',
      },
      { name: 'monitoring_per_process', status: 'not_checked', reason: blockedReason },
      { name: 'monitoring_device_health', status: 'not_checked', reason: blockedReason },
    ],
    dependency_versions: [],
    probe_evidence: [
      {
        probe: '/usr/sbin/system_profiler SPDisplaysDataType -json',
        output:
          '{"SPDisplaysDataType":[{"_name":"spdisplays_gpu","spdisplays_chipset-model":'
          + '"Apple M3 Max","spdisplays_vendor":"sppci_vendor_apple","spdisplays_metal":'
          + '"spdisplays_notsupported"}]}',
        error: '',
      },
      {
        probe: '/usr/sbin/system_profiler SPDisplaysDataType -json -detailLevel full',
        output:
          '{"SPDisplaysDataType":[{"_name":"spdisplays_gpu","spdisplays_chipset-model":'
          + '"Apple M3 Max","spdisplays_vendor":"sppci_vendor_apple","spdisplays_metal":'
          + '"spdisplays_notsupported","spdisplays_metal-headless":false}]}',
        error: '',
      },
    ],
  }
}

/** A partially capable Apple Metal detection — the Apple GPU is usable for
 * direct-process inference, and the monitoring capabilities are honestly
 * not implemented in this release: the panel's "✓ 1x" row that still
 * carries an info icon, one paragraph per unavailable capability. */
export function partiallyCapableAppleMetalDetectionFixture(): NodeProviderDetection {
  return {
    provider_name: 'apple-metal',
    overall: 'partially_capable',
    devices: [
      {
        device_identifier: 'Apple M3 Max',
        vendor: 'apple',
        model_name: 'Apple M3 Max',
        pci_identifier: '',
        gpu_core_count: 40,
        usability: 'usable',
        usability_detail: '',
      },
    ],
    capabilities: [
      { name: 'inference_direct_process', status: 'available', reason: '' },
      {
        name: 'inference_container',
        status: 'not_applicable',
        reason:
          'not applicable: macOS executes containers inside a Linux virtual machine with no '
          + 'Metal passthrough, so no GPU reaches a container on a Mac',
      },
      {
        name: 'monitoring_per_process',
        status: 'unavailable',
        reason:
          'per-process GPU accounting on Apple GPUs is not implemented in this release yet; '
          + 'device-level telemetry arrives with the macOS monitoring work, and per-process '
          + 'attribution after it',
      },
      {
        name: 'monitoring_device_health',
        status: 'unavailable',
        reason:
          'Apple GPU hardware health monitoring is not implemented in this release yet; it '
          + 'arrives with the macOS monitoring work',
      },
    ],
    dependency_versions: [
      { name: 'metal', version: '4', state: 'available', reason: '', form: 'host' },
    ],
    probe_evidence: [],
  }
}


export function hardwareFingerprintProposalFixture(
  overrides: Partial<HardwareFingerprintProposalView> = {},
): HardwareFingerprintProposalView {
  return {
    match_status: 'single_candidate',
    matched_tier: 'board-serial',
    candidates: [
      {
        inference_node_id: 'node-previous',
        display_name: 'gpu-host-00',
        last_contact_at: '2026-09-18T08:34:00Z',
      },
    ],
    resolution: null,
    resolved_at: null,
    resolved_by_username: null,
    ...overrides,
  }
}
