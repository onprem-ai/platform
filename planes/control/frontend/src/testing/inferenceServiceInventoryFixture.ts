/**
 * Typed builders for the `inference_service_inventory` payload.
 *
 * Every field of every builder is the wire form the control plane sends
 * (`control_plane/inference_service_inventory.py`), so a change to the payload that
 * the store's interfaces do not follow fails to compile here before any assertion
 * runs. Overrides are shallow on purpose: a test that cares about one field says so
 * and inherits the rest of a realistic replica.
 */
import type {
  InferenceNodeInferenceServiceReplicaInventory,
  InferenceServiceInventorySnapshot,
  InferenceServiceReplicaView,
  RoutingModelAvailabilityView,
} from '@/stores/liveStats'
import {
  CONTAINER_EXECUTION_CLASS,
  DIRECT_PROCESS_EXECUTION_CLASS,
} from '@/utils/inferenceServiceReplicaPhases'

// One home for these two names: the module the application imports. The fixture
// re-exports them so a test needs one import for a snapshot and its vocabulary.
export { CONTAINER_EXECUTION_CLASS, DIRECT_PROCESS_EXECUTION_CLASS }

export const GPU_UUID_A = 'GPU-11111111-2222-3333-4444-555555555555'
export const GPU_UUID_B = 'GPU-66666666-7777-8888-9999-aaaaaaaaaaaa'

export function replicaViewFixture(
  overrides: Partial<InferenceServiceReplicaView> = {},
): InferenceServiceReplicaView {
  const merged: InferenceServiceReplicaView = {
    inference_service_replica_id: 'replica-1',
    inference_service_id: 'service-1',
    inference_node_id: 'node-1',
    model_catalog_id: 'onprem-ai',
    deploy_profile_path: 'apertus-8b-instruct',
    model_catalog_revision_id: 'a'.repeat(40),
    deploy_profile_changed_since_deploy: false,
    deploy_profile_edited: false,
    redeploy_unavailable_reason: null,
    routing_model_id: 'apertus-8b-instruct',
    debug_service_path: '/_debug/services/___probe___-service/engine/8080/',
    requested_at: '2026-09-06T09:00:00Z',
    removal_requested_at: null,
    model_weight_directories: ['onprem-ai/swiss-ai--apertus-8b-instruct'],
    model_image_ids: ['vllm/vllm-openai:v0.19.1-cu130'],
    pinned_env_files: [],
    phase: 'INFERENCE_SERVICE_REPLICA_PHASE_READY',
    // What a running replica reports: no progress and no status line; the
    // phase is the status.
    progress_percent: null,
    status_message: '',
    status_summary: 'Running',
    console_log_stream_id: '',
    desired_gpu_allocations: [
      {
        gpu_uuid: GPU_UUID_A,
        vram_allocated_bytes: 84 * 1024 ** 3,
        vram_engine_limit_bytes: 84 * 1024 ** 3,
        vram_used_bytes: 61 * 1024 ** 3,
        vram_used_above_allocated: false,
      },
    ],
    gpu_allocations: [
      {
        gpu_uuid: GPU_UUID_A,
        vram_used_bytes: 61 * 1024 ** 3,
      },
    ],
    port_allocations: [
      {
        container_port: 8000,
        host_port: 38123,
        host_address: '127.0.0.1',
        protocol: 'TRANSPORT_PROTOCOL_TCP',
        exposure: 'INGRESS_EXPOSURE_GATEWAY',
        container_name: 'vllm',
      },
    ],
    port_allocations_without_container: [],
    inference_gateway_route: {
      phase: 'INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE',
      inference_gateway_session_id: 'gateway-session-1',
      changed_at: '2026-09-06T09:04:30Z',
      error: null,
      api_gateway_control_plane_node_id: null,
    },
    inference_gateway_routes: [],
    containers: [
      {
        name: 'vllm',
        state: 'CONTAINER_STATE_RUNNING',
        health: 'CONTAINER_HEALTH_HEALTHY',
        exit_code: 0,
        restart_count: 0,
        started_at: '2026-09-06T09:04:00Z',
        status_message: 'GET http://127.0.0.1:38123/health returned HTTP 200',
        model_image_id: 'vllm/vllm-openai:v0.11.0',
        runtime_container_name: 'onprem-ai-replica-replica-1-vllm',
        runtime_container_id: '4f3c2b1a0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a',
        runtime_image_id: 'sha256:abababababababababababababababababababababababababababababababab',
        finished_at: null,
        oom_killed: false,
        port_allocations: [
          {
            container_port: 8000,
            host_port: 38123,
            host_address: '127.0.0.1',
            protocol: 'TRANSPORT_PROTOCOL_TCP',
            exposure: 'INGRESS_EXPOSURE_GATEWAY',
            container_name: 'vllm',
          },
        ],
      },
    ],
    error: null,
    error_headline: null,
    observed_at: '2026-09-06T09:05:00Z',
    deploy_stage: 'SERVING',
    deploy_stage_reason: null,
    serving: true,
    ...overrides,
  }
  // The stage is the control plane's; a test that sets one states it. The serving flag
  // follows it, exactly as the control plane sets it.
  merged.serving = merged.deploy_stage === 'SERVING' || merged.deploy_stage === 'SATURATED'
  return merged
}

/** The availability the control plane would send for one model name: SERVING unless
 * a test states otherwise. */
export function routingModelAvailabilityFixture(
  overrides: Partial<RoutingModelAvailabilityView> & { routing_model_id: string },
): RoutingModelAvailabilityView {
  return {
    availability: 'SERVING',
    availability_reason: null,
    serving_replica_count: 1,
    counted_replica_count: 1,
    replica_count: 1,
    inference_node_lost: false,
    ...overrides,
  }
}

export function inferenceNodeReplicaInventoryFixture(
  overrides: Partial<InferenceNodeInferenceServiceReplicaInventory> = {},
): InferenceNodeInferenceServiceReplicaInventory {
  const replicas = overrides.inference_service_replicas_by_id ?? {
    'replica-1': replicaViewFixture(),
  }
  return {
    inference_node_id: 'node-1',
    display_name: 'gpu-host-01',
    connection_status: 'connected',
    inference_gateway_connection: {
      kind: 'CONNECTION_KIND_INFERENCE_GATEWAY',
      phase: 'CONNECTION_PHASE_CONNECTED',
      endpoint: 'grpcs://gateway.example:8452',
      changed_at: '2026-09-06T09:04:00Z',
    },
    execution_class: CONTAINER_EXECUTION_CLASS,
    // GPU A carries replica-1's booking and measured use, as the control plane's ledger
    // would: 84 GiB allocated and 61 GiB used of 96 GiB.
    gpu_vram_by_uuid: {
      [GPU_UUID_A]: {
        gpu_uuid: GPU_UUID_A,
        total_vram_bytes: 96 * 1024 ** 3,
        vram_allocated_bytes: 84 * 1024 ** 3,
        vram_used_by_replicas_bytes: 61 * 1024 ** 3,
        vram_used_by_other_programs_bytes: null,
        free_vram_bytes: 12 * 1024 ** 3,
        replica_bookings: [{
          inference_service_replica_id: 'replica-1',
          inference_service_id: 'service-1',
          vram_allocated_bytes: 84 * 1024 ** 3,
          vram_used_bytes: 61 * 1024 ** 3,
        }],
        hardware_product_id: 'nvidia-rtx-pro-6000-blackwell',
        hardware_product_memory_mismatch: null,
        hardware_product_nvidia_cuda_compute_capability_mismatch: null,
      },
    },
    // replica-1 booked 16 GiB of the node's 64 GiB of RAM and its container holds
    // 6 GiB; its 48 GiB limit is within the RAM.
    host_ram: {
      memory_total_bytes: 64 * 1024 ** 3,
      host_ram_allocated_bytes: 16 * 1024 ** 3,
      container_memory_used_by_replicas_bytes: 6 * 1024 ** 3,
      free_host_ram_bytes: 48 * 1024 ** 3,
      largest_container_memory_limit_bytes: 48 * 1024 ** 3,
      container_memory_limit_above_total_host_ram: false,
      replica_bookings: [{
        inference_service_replica_id: 'replica-1',
        inference_service_id: 'service-1',
        host_ram_allocated_bytes: 16 * 1024 ** 3,
        container_memory_used_bytes: 6 * 1024 ** 3,
        container_memory_limit_bytes: 48 * 1024 ** 3,
      }],
    },
    ...overrides,
    inference_service_replicas_by_id: replicas,
  }
}

export function inferenceServiceInventoryFixture(
  nodes: InferenceNodeInferenceServiceReplicaInventory[] = [
    inferenceNodeReplicaInventoryFixture(),
  ],
  routingModels: RoutingModelAvailabilityView[] | null = null,
): InferenceServiceInventorySnapshot {
  // Without stated availabilities, every model name a replica carries gets the
  // availability its replicas' serving flags imply: SERVING when one serves.
  const models = routingModels ?? defaultRoutingModels(nodes)
  return {
    generated_at: '2026-09-06T09:05:01Z',
    inference_nodes_by_id: Object.fromEntries(
      nodes.map((node) => [node.inference_node_id, node]),
    ),
    routing_models_by_id: Object.fromEntries(
      models.map((model) => [model.routing_model_id, model]),
    ),
  }
}

function defaultRoutingModels(
  nodes: InferenceNodeInferenceServiceReplicaInventory[],
): RoutingModelAvailabilityView[] {
  const byName = new Map<string, InferenceServiceReplicaView[]>()
  for (const node of nodes) {
    for (const replica of Object.values(node.inference_service_replicas_by_id)) {
      if (replica.routing_model_id === null) continue
      byName.set(replica.routing_model_id, [...(byName.get(replica.routing_model_id) ?? []), replica])
    }
  }
  return [...byName.entries()].map(([routing_model_id, replicas]) => {
    const serving = replicas.filter((replica) => replica.serving).length
    return routingModelAvailabilityFixture({
      routing_model_id,
      availability: serving > 0 ? 'SERVING' : 'NOT_SERVING',
      availability_reason: serving > 0 ? null : 'On gpu-host-01: Loading the model',
      serving_replica_count: serving,
      counted_replica_count: replicas.length,
      replica_count: replicas.length,
    })
  })
}
