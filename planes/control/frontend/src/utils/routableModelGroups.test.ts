/**
 * The one place that groups what the API gateway can serve, and nothing more.
 *
 * Every judgement arrives computed by the control plane: each replica's deploy stage
 * and its reason, and each model name's availability, reason and counts. This module
 * groups them for display and passes them through unchanged; a derivation left here
 * would be a second answer to "can a client call this name" that could drift from
 * the control plane's.
 */

import { describe, expect, it } from 'vitest'
import type {
  InferenceServiceInventorySnapshot,
  InferenceServiceReplicaView,
  RoutingModelAvailabilityView,
} from '@/stores/liveStats'
import { routableModelsView } from '@/utils/routableModelGroups'
import { routingModelAvailabilityFixture } from '@/testing/inferenceServiceInventoryFixture'

function replica(overrides: Partial<InferenceServiceReplicaView>): InferenceServiceReplicaView {
  return {
    inference_service_replica_id: 'replica-1',
    inference_service_id: 'service-1',
    inference_node_id: 'node-1',
    model_catalog_id: 'onprem-ai',
    deploy_profile_path: 'rtx6k/model-a',
    model_catalog_revision_id: 'a'.repeat(40),
    deploy_profile_changed_since_deploy: false,
    deploy_profile_edited: false,
    redeploy_unavailable_reason: null,
    routing_model_id: 'model-a',
    debug_service_path: '/_debug/services/service-1/engine/8080/',
    requested_at: '2026-09-09T10:00:00Z',
    removal_requested_at: null,
    model_weight_directories: [],
    model_image_ids: [],
    pinned_env_files: [],
    phase: 'INFERENCE_SERVICE_REPLICA_PHASE_READY',
    progress_percent: null,
    status_message: '',
    status_summary: 'Running',
    desired_gpu_allocations: [],
    gpu_allocations: [],
    port_allocations: [],
    port_allocations_without_container: [],
    inference_gateway_route: {
      phase: 'INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE',
      inference_gateway_session_id: 'session-1',
      changed_at: '2026-09-09T10:01:00Z',
      error: null,
      api_gateway_control_plane_node_id: null,
    },
    inference_gateway_routes: [],
    containers: [],
    error: null,
    error_headline: null,
    observed_at: '2026-09-09T10:01:00Z',
    // The control plane's stage for the base fixture: serving. The scenarios override
    // it to what the control plane would say for their state.
    deploy_stage: 'SERVING',
    deploy_stage_reason: null,
    serving: true,
    console_log_stream_id: '',
    ...overrides,
  }
}

function snapshot(
  nodes: Array<{
    id: string
    displayName: string
    gatewayConnectionPhase?: string | null
    replicas: InferenceServiceReplicaView[]
  }>,
  routingModels: RoutingModelAvailabilityView[] = [
    routingModelAvailabilityFixture({ routing_model_id: 'model-a' }),
  ],
): InferenceServiceInventorySnapshot {
  return {
    generated_at: '2026-09-09T10:02:00Z',
    routing_models_by_id: Object.fromEntries(
      routingModels.map((model) => [model.routing_model_id, model]),
    ),
    inference_nodes_by_id: Object.fromEntries(
      nodes.map((node) => [
        node.id,
        {
          inference_node_id: node.id,
          display_name: node.displayName,
          connection_status: 'connected',
          inference_gateway_connection:
            node.gatewayConnectionPhase === undefined
              ? { kind: 'CONNECTION_KIND_INFERENCE_GATEWAY', phase: 'CONNECTION_PHASE_CONNECTED', endpoint: 'grpcs://127.0.0.1:8452', changed_at: '2026-09-09T10:00:00Z' }
              : node.gatewayConnectionPhase === null
                ? null
                : { kind: 'CONNECTION_KIND_INFERENCE_GATEWAY', phase: node.gatewayConnectionPhase, endpoint: 'grpcs://127.0.0.1:8452', changed_at: '2026-09-09T10:00:00Z' },
          execution_class: 'EXECUTION_CLASS_CONTAINER',
          gpu_vram_by_uuid: {},
          host_ram: {
            memory_total_bytes: null,
            host_ram_allocated_bytes: 0,
            container_memory_used_by_replicas_bytes: null,
            free_host_ram_bytes: null,
            largest_container_memory_limit_bytes: null,
            container_memory_limit_above_total_host_ram: false,
            replica_bookings: [],
          },
          inference_service_replicas_by_id: Object.fromEntries(
            node.replicas.map((r) => [r.inference_service_replica_id, r]),
          ),
        },
      ]),
    ),
  }
}

describe('the control plane\'s judgement, passed through', () => {
  it('a serving model carries the control plane\'s availability and no reason', () => {
    const view = routableModelsView(
      snapshot([{ id: 'node-1', displayName: 'gpu-1', replicas: [replica({})] }]),
    )

    const group = view.modelGroups[0]
    expect(group.availability).toBe('SERVING')
    expect(group.availabilityReason).toBeNull()
    expect(group.serving).toBe(true)
    expect(group.servingReplicaCount).toBe(1)
    expect(group.replicas[0].deployStage).toBe('SERVING')
    expect(group.replicas[0].deployStageReason).toBeNull()
  })

  it('a deploying model and its preparing replica keep the control plane\'s words', () => {
    const reason = 'Downloading model weights (21.0 GiB of 50.0 GiB downloaded)'
    const view = routableModelsView(
      snapshot(
        [
          {
            id: 'node-1',
            displayName: 'gpu-1',
            replicas: [
              replica({
                phase: 'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING',
                deploy_stage: 'PREPARING',
                deploy_stage_reason: reason,
                serving: false,
                inference_gateway_route: null,
              }),
            ],
          },
        ],
        [
          routingModelAvailabilityFixture({
            routing_model_id: 'model-a',
            availability: 'DEPLOYING',
            availability_reason: `On gpu-1: ${reason}`,
            serving_replica_count: 0,
            counted_replica_count: 0,
          }),
        ],
      ),
    )

    const group = view.modelGroups[0]
    expect(group.availability).toBe('DEPLOYING')
    expect(group.availabilityReason).toBe(`On gpu-1: ${reason}`)
    expect(group.serving).toBe(false)
    expect(group.replicas[0].deployStage).toBe('PREPARING')
    expect(group.replicas[0].deployStageReason).toBe(reason)
  })

  it('the lost-node flag is the control plane\'s, never read from a reason\'s wording', () => {
    const view = routableModelsView(
      snapshot(
        [
          {
            id: 'node-1',
            displayName: 'gpu-1',
            replicas: [
              replica({
                deploy_stage: 'UNAVAILABLE',
                deploy_stage_reason: 'The inference node has never been heard from',
                serving: false,
              }),
            ],
          },
        ],
        [
          routingModelAvailabilityFixture({
            routing_model_id: 'model-a',
            availability: 'NOT_SERVING',
            availability_reason: 'On gpu-1: The inference node has never been heard from',
            serving_replica_count: 0,
            inference_node_lost: true,
          }),
        ],
      ),
    )

    expect(view.modelGroups[0].inferenceNodeLost).toBe(true)
    expect(view.modelGroups[0].availability).toBe('NOT_SERVING')
  })

  it('a name the control plane carries no availability for is not drawn', () => {
    const view = routableModelsView(
      snapshot([{ id: 'node-1', displayName: 'gpu-1', replicas: [replica({})] }], []),
    )

    expect(view.modelGroups).toEqual([])
  })
})

describe('the grouping', () => {
  it('one name served by several services and nodes is one row with counts', () => {
    const view = routableModelsView(
      snapshot([
        {
          id: 'node-1',
          displayName: 'gpu-1',
          replicas: [
            replica({ inference_service_replica_id: 'r1', inference_service_id: 'service-1' }),
          ],
        },
        {
          id: 'node-2',
          displayName: 'gpu-2',
          replicas: [
            replica({
              inference_service_replica_id: 'r2',
              inference_service_id: 'service-2',
              deploy_profile_path: 'rtx6k/model-a-quant',
            }),
          ],
        },
      ], [
        routingModelAvailabilityFixture({
          routing_model_id: 'model-a',
          serving_replica_count: 2,
          counted_replica_count: 2,
          replica_count: 2,
        }),
      ]),
    )

    expect(view.modelGroups).toHaveLength(1)
    const group = view.modelGroups[0]
    expect(group.routingModelId).toBe('model-a')
    expect(group.replicas).toHaveLength(2)
    expect(group.inferenceServiceIds).toEqual(['service-1', 'service-2'])
    expect(group.deployProfilePaths).toEqual(['rtx6k/model-a', 'rtx6k/model-a-quant'])
    expect(group.deployProfiles).toEqual([
      { modelCatalogId: 'onprem-ai', deployProfilePath: 'rtx6k/model-a' },
      { modelCatalogId: 'onprem-ai', deployProfilePath: 'rtx6k/model-a-quant' },
    ])
    expect(group.inferenceNodes.map((node) => node.displayName)).toEqual(['gpu-1', 'gpu-2'])
    expect(group.servingReplicaCount).toBe(2)
    expect(group.servingInferenceServiceCount).toBe(2)
  })

  it('keeps one path deployed from two catalogs as two profiles', () => {
    const view = routableModelsView(
      snapshot([
        {
          id: 'node-1',
          displayName: 'gpu-1',
          replicas: [
            replica({ inference_service_replica_id: 'r1', inference_service_id: 'service-1' }),
            replica({
              inference_service_replica_id: 'r2',
              inference_service_id: 'service-2',
              model_catalog_id: 'onprem-ai-draft',
            }),
          ],
        },
      ], [
        routingModelAvailabilityFixture({ routing_model_id: 'model-a', serving_replica_count: 2, counted_replica_count: 2, replica_count: 2 }),
      ]),
    )

    expect(view.modelGroups[0].deployProfiles).toEqual([
      { modelCatalogId: 'onprem-ai', deployProfilePath: 'rtx6k/model-a' },
      { modelCatalogId: 'onprem-ai-draft', deployProfilePath: 'rtx6k/model-a' },
    ])
  })

  it('counts a service as serving when any of its replicas serves, once', () => {
    const view = routableModelsView(
      snapshot([
        {
          id: 'node-1',
          displayName: 'gpu-1',
          replicas: [
            replica({ inference_service_replica_id: 'r1', inference_service_id: 'service-1' }),
            replica({ inference_service_replica_id: 'r2', inference_service_id: 'service-1' }),
            replica({
              inference_service_replica_id: 'r3',
              inference_service_id: 'service-2',
              deploy_stage: 'UNAVAILABLE',
              deploy_stage_reason: "The inference node's connection to the API gateway is failed",
              serving: false,
            }),
          ],
        },
      ], [
        routingModelAvailabilityFixture({
          routing_model_id: 'model-a',
          availability: 'DEGRADED',
          serving_replica_count: 2,
          counted_replica_count: 3,
          replica_count: 3,
        }),
      ]),
    )

    const group = view.modelGroups[0]
    expect(group.inferenceServiceIds).toEqual(['service-1', 'service-2'])
    expect(group.servingInferenceServiceCount).toBe(1)
    expect(group.servingReplicaCount).toBe(2)
  })

  it('a name served by one healthy and one failed replica still serves, with both visible', () => {
    const view = routableModelsView(
      snapshot([
        {
          id: 'node-1',
          displayName: 'gpu-1',
          replicas: [
            replica({ inference_service_replica_id: 'r1' }),
            replica({
              inference_service_replica_id: 'r2',
              deploy_stage: 'FAILED',
              deploy_stage_reason: 'CUDA out of memory',
              serving: false,
              phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
              inference_gateway_route: null,
              inference_gateway_routes: [],
              error: { code: 'engine-exited', message: 'CUDA out of memory', retryable: false, context: {} },
            }),
          ],
        },
      ], [
        routingModelAvailabilityFixture({
          routing_model_id: 'model-a',
          availability: 'DEGRADED',
          serving_replica_count: 1,
          counted_replica_count: 2,
          replica_count: 2,
        }),
      ]),
    )

    const group = view.modelGroups[0]
    expect(group.serving).toBe(true)
    expect(group.servingReplicaCount).toBe(1)
    expect(group.replicas.map((r) => r.phaseLabel)).toEqual(['Running', 'Failed'])
  })

  it('services without a model name are listed separately with the tunnel path, never a name', () => {
    const view = routableModelsView(
      snapshot([
        {
          id: 'node-1',
          displayName: 'gpu-1',
          replicas: [
            replica({
              routing_model_id: null,
              inference_service_id: 'service-no-name',
              debug_service_path: '/_debug/services/service-no-name/engine/8080/',
            }),
          ],
        },
      ]),
    )

    expect(view.modelGroups).toHaveLength(0)
    expect(view.serviceAddressed).toHaveLength(1)
    expect(view.serviceAddressed[0].inferenceServiceId).toBe('service-no-name')
    // The path is the control plane's, shown as it was sent.
    expect(view.serviceAddressed[0].debugServicePath).toBe(
      '/_debug/services/service-no-name/engine/8080/',
    )
  })

  it('no snapshot is an empty view, not an error', () => {
    const view = routableModelsView(null)

    expect(view.modelGroups).toEqual([])
    expect(view.serviceAddressed).toEqual([])
  })
})
