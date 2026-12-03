import { describe, expect, it } from 'vitest'
import { deployProfileKey } from '@/utils/modelCatalogDeployProfiles'
import {
  CONTAINER_HEALTH_LABELS,
  CONTAINER_STATE_LABELS,
  INFERENCE_SERVICE_REPLICA_PHASE_NAMES,
  deploymentStateByDeployProfile,
  describeContainerStatus,
  describeInferenceServiceReplicaPhase,
  describePortAllocation,
  inferenceServiceReplicaErrorMessage,
  inferenceServiceReplicaErrorReportId,
  inferenceServiceReplicasOnInferenceNode,
  isInferenceServiceReplicaRunning,
  portAllocationAudience,
} from '@/utils/inferenceServiceReplicaPhases'
import type { ContainerStatusView } from '@/stores/liveStats'
import { PILL_AMBER, PILL_DESTRUCTIVE, PILL_NEUTRAL, PILL_PRIMARY } from '@/utils/statusPill'
import {
  inferenceNodeReplicaInventoryFixture,
  inferenceServiceInventoryFixture,
  replicaViewFixture,
} from '@/testing/inferenceServiceInventoryFixture'

// The labels the spec's Slice 3 observation table gives, phase for phase. Copied
// here so a change to either side has to be a deliberate change to both.
const EXPECTED_LABELS: Record<string, string> = {
  INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED: 'Unknown',
  INFERENCE_SERVICE_REPLICA_PHASE_PENDING: 'Queued',
  INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING: 'Preparing',
  INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED: 'Blocked',
  INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING: 'Pulling image',
  INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS: 'Waiting for GPUs',
  INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR: 'Stopping previous replica',
  INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM: 'Freeing GPU memory',
  INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING: 'Starting containers',
  INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING: 'Loading model',
  INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING: 'Starting inference engine',
  INFERENCE_SERVICE_REPLICA_PHASE_READY: 'Running',
  INFERENCE_SERVICE_REPLICA_PHASE_STOPPING: 'Stopping',
  INFERENCE_SERVICE_REPLICA_PHASE_STOPPED: 'Stopped',
  INFERENCE_SERVICE_REPLICA_PHASE_FAILED: 'Failed',
}

describe('describeInferenceServiceReplicaPhase', () => {
  it('covers every phase the contract defines', () => {
    expect([...INFERENCE_SERVICE_REPLICA_PHASE_NAMES].sort()).toEqual(
      Object.keys(EXPECTED_LABELS).sort(),
    )
  })

  it('gives the observation table label for each of them', () => {
    for (const [phase, label] of Object.entries(EXPECTED_LABELS)) {
      expect(describeInferenceServiceReplicaPhase(phase).label).toBe(label)
    }
  })

  it('calls the phases the node is working on in progress, and the rest not', () => {
    const inProgress = INFERENCE_SERVICE_REPLICA_PHASE_NAMES.filter(
      (phase) => describeInferenceServiceReplicaPhase(phase).inProgress,
    )
    expect(inProgress).toEqual([
      'INFERENCE_SERVICE_REPLICA_PHASE_PENDING',
      'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING',
      'INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING',
      'INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS',
      'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR',
      'INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM',
      'INFERENCE_SERVICE_REPLICA_PHASE_CONTAINER_STARTING',
      'INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING',
      'INFERENCE_SERVICE_REPLICA_PHASE_MODEL_STARTING',
      'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING',
    ])
  })

  it('marks only FAILED as failed, and gives it the destructive pill', () => {
    const failed = describeInferenceServiceReplicaPhase(
      'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
    )
    expect(failed.failed).toBe(true)
    expect(failed.pillClass).toBe(PILL_DESTRUCTIVE)
    expect(
      describeInferenceServiceReplicaPhase('INFERENCE_SERVICE_REPLICA_PHASE_STOPPED').failed,
    ).toBe(false)
  })

  it('shows a blocked dependencies wait without a spinner, and not as failed', () => {
    // Every unready weight or image is FAILED: nothing is moving, so the pill
    // must not promise activity it does not have, and the wait is not the
    // replica's failure — each dependency's own result carries the reason.
    const blocked = describeInferenceServiceReplicaPhase(
      'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED',
    )
    expect(blocked.label).toBe('Blocked')
    expect(blocked.inProgress).toBe(false)
    expect(blocked.failed).toBe(false)
    expect(blocked.pillClass).toBe(PILL_AMBER)
  })

  it('draws the expected steps of a start in the in-progress colour, never amber', () => {
    // Amber says "look at this"; pulling an image, waiting for GPUs, stopping the
    // previous replica and freeing GPU memory are steps a healthy deploy takes.
    for (const phase of [
      'INFERENCE_SERVICE_REPLICA_PHASE_IMAGE_PULLING',
      'INFERENCE_SERVICE_REPLICA_PHASE_WAITING_FOR_GPUS',
      'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING_PREDECESSOR',
      'INFERENCE_SERVICE_REPLICA_PHASE_DRAINING_VRAM',
    ]) {
      expect(describeInferenceServiceReplicaPhase(phase).pillClass).toBe(PILL_PRIMARY)
    }
  })

  it('shows a phase from a newer control plane verbatim instead of hiding it', () => {
    const unknown = describeInferenceServiceReplicaPhase(
      'INFERENCE_SERVICE_REPLICA_PHASE_QUIESCING',
    )
    expect(unknown.label).toBe('Quiescing')
    expect(unknown.pillClass).toBe(PILL_NEUTRAL)
    expect(unknown.inProgress).toBe(false)
  })
})

// The container vocabularies of the same contract. Two enums, ten names, none of
// which may reach an operator as written.
const CONTAINER_STATE_NAMES = [
  'CONTAINER_STATE_UNSPECIFIED',
  'CONTAINER_STATE_CREATED',
  'CONTAINER_STATE_RUNNING',
  'CONTAINER_STATE_RESTARTING',
  'CONTAINER_STATE_EXITED',
  'CONTAINER_STATE_DEAD',
]
const CONTAINER_HEALTH_NAMES = [
  'CONTAINER_HEALTH_UNSPECIFIED',
  'CONTAINER_HEALTH_STARTING',
  'CONTAINER_HEALTH_HEALTHY',
  'CONTAINER_HEALTH_UNHEALTHY',
]

function containerFixture(overrides: Partial<ContainerStatusView> = {}): ContainerStatusView {
  return {
    name: 'vllm',
    state: 'CONTAINER_STATE_RUNNING',
    health: 'CONTAINER_HEALTH_HEALTHY',
    exit_code: 0,
    restart_count: 0,
    started_at: '2026-09-06T09:04:00Z',
    status_message: 'Up 4 minutes (healthy)',
    model_image_id: null,
    port_allocations: [],
    runtime_container_name: null,
    runtime_container_id: null,
    runtime_image_id: null,
    finished_at: null,
    oom_killed: false,
    ...overrides,
  }
}

describe('container state and health words', () => {
  it('maps every name both container enums define, to a word and never to an enum', () => {
    expect(Object.keys(CONTAINER_STATE_LABELS).sort()).toEqual([...CONTAINER_STATE_NAMES].sort())
    expect(Object.keys(CONTAINER_HEALTH_LABELS).sort()).toEqual([...CONTAINER_HEALTH_NAMES].sort())
    for (const label of [
      ...Object.values(CONTAINER_STATE_LABELS),
      ...Object.values(CONTAINER_HEALTH_LABELS),
    ]) {
      expect(label).not.toMatch(/CONTAINER_|_/)
      expect(label).toBe(label.toLowerCase())
    }
  })

  it('reads one container as a sentence, never as an enum name', () => {
    expect(describeContainerStatus(containerFixture())).toBe('vllm - running - healthy')
    // No health check configured: said so, rather than an "unknown" read as a problem.
    expect(
      describeContainerStatus(containerFixture({ health: 'CONTAINER_HEALTH_UNSPECIFIED' })),
    ).toBe('vllm - running - no health check')
    expect(
      describeContainerStatus(containerFixture({
        state: 'CONTAINER_STATE_EXITED',
        health: 'CONTAINER_HEALTH_UNSPECIFIED',
        exit_code: 1,
        restart_count: 2,
      })),
    ).toBe('vllm - exited (code 1) after 2 restarts - no health check')
    expect(
      describeContainerStatus(containerFixture({ state: 'CONTAINER_STATE_QUIESCED' })),
    ).toBe('vllm - quiesced - healthy')
  })
})

describe('one replica', () => {
  it('is running only when the node reports READY', () => {
    expect(isInferenceServiceReplicaRunning(replicaViewFixture())).toBe(true)
    expect(
      isInferenceServiceReplicaRunning(
        replicaViewFixture({ phase: 'INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING' }),
      ),
    ).toBe(false)
  })

  it('words a published port with the address it is reachable on and who it is for', () => {
    const port = replicaViewFixture().containers[0].port_allocations[0]
    expect(describePortAllocation(port)).toBe('8000 → 127.0.0.1:38123')
    expect(portAllocationAudience(port)).toBe('API gateway traffic')
    expect(portAllocationAudience({ ...port, exposure: 'INGRESS_EXPOSURE_HOST_LOCAL' }))
      .toBe('local diagnostics')
    // No invented audience for an exposure that names none.
    expect(portAllocationAudience({ ...port, exposure: 'INGRESS_EXPOSURE_BYTE_STREAM' })).toBe(
      'control plane connections',
    )
    expect(portAllocationAudience({ ...port, exposure: 'INGRESS_EXPOSURE_NONE' })).toBeNull()
  })

  it('reports the complete error message and nothing when there is none', () => {
    expect(inferenceServiceReplicaErrorMessage(replicaViewFixture())).toBeNull()
    const message =
      'Container vllm exited with code 1: ValueError: The model\'s max seq len (131072) '
      + 'is larger than the maximum number of tokens that can be stored in the KV cache'
    expect(
      inferenceServiceReplicaErrorMessage(
        replicaViewFixture({
          phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
          error: {
            code: 'inference-service-replica-container-exited',
            message,
            retryable: false,
            context: { exit_code: '1' },
          },
        }),
      ),
    ).toBe(message)
  })

  it('names the error report written for the failure, and nothing when none was', () => {
    expect(inferenceServiceReplicaErrorReportId(replicaViewFixture())).toBeNull()
    expect(
      inferenceServiceReplicaErrorReportId(
        replicaViewFixture({
          phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
          error: {
            code: 'inference-service-replica-container-exited',
            message: 'Container vllm exited with code 1',
            retryable: true,
            context: { exit_code: '1' },
          },
        }),
      ),
    ).toBeNull()
    expect(
      inferenceServiceReplicaErrorReportId(
        replicaViewFixture({
          phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
          error: {
            code: 'inference-service-replica-container-exited',
            message: 'Container vllm exited with code 1',
            retryable: true,
            context: {
              exit_code: '1',
              error_report_id: '01a08b0e-b2c2-7414-a2c3-d9272e35c7b8',
            },
          },
        }),
      ),
    ).toBe('01a08b0e-b2c2-7414-a2c3-d9272e35c7b8')
  })
})

describe('selectors over one snapshot', () => {
  it('lists a node\'s replicas oldest request first', () => {
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-2': replicaViewFixture({
            inference_service_replica_id: 'replica-2',
            requested_at: '2026-09-06T10:00:00Z',
          }),
          'replica-1': replicaViewFixture({ requested_at: '2026-09-06T09:00:00Z' }),
        },
      }),
    ])
    expect(
      inferenceServiceReplicasOnInferenceNode(snapshot, 'node-1').map(
        (replica) => replica.inference_service_replica_id,
      ),
    ).toEqual(['replica-1', 'replica-2'])
  })

  it('returns nothing for an unknown node and for no snapshot', () => {
    expect(inferenceServiceReplicasOnInferenceNode(null, 'node-1')).toEqual([])
    expect(
      inferenceServiceReplicasOnInferenceNode(inferenceServiceInventoryFixture(), 'node-9'),
    ).toEqual([])
  })

  it('aggregates a deploy profile as deployed, deploying or failed across nodes', () => {
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture(),
      inferenceNodeReplicaInventoryFixture({
        inference_node_id: 'node-2',
        display_name: 'gpu-host-02',
        inference_service_replicas_by_id: {
          'replica-2': replicaViewFixture({
            inference_service_replica_id: 'replica-2',
            inference_node_id: 'node-2',
            deploy_profile_path: 'qwen3-32b',
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING',
            deploy_stage: 'PREPARING',
          }),
          'replica-3': replicaViewFixture({
            inference_service_replica_id: 'replica-3',
            inference_node_id: 'node-2',
            deploy_profile_path: 'gemma3-27b',
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
            deploy_stage: 'FAILED',
            error: {
              code: 'inference-service-replica-phase-time-limit-exceeded',
              message: 'MODEL_LOADING exceeded its 30 minute limit after 30 m 4 s',
              retryable: true,
              context: {},
            },
          }),
        },
      }),
    ])
    const byConfigId = deploymentStateByDeployProfile(snapshot)
    expect(byConfigId.get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))?.deployedOn).toEqual([
      { inferenceNodeId: 'node-1', inferenceNodeDisplayName: 'gpu-host-01', replicaCount: 1 },
    ])
    expect(byConfigId.get(deployProfileKey('onprem-ai', 'qwen3-32b'))?.deployingOn).toEqual([
      { inferenceNodeId: 'node-2', inferenceNodeDisplayName: 'gpu-host-02', replicaCount: 1 },
    ])
    expect(byConfigId.get(deployProfileKey('onprem-ai', 'gemma3-27b'))?.failedOn[0].message).toBe(
      'MODEL_LOADING exceeded its 30 minute limit after 30 m 4 s',
    )
    expect(deploymentStateByDeployProfile(null).size).toBe(0)
  })

  it('keeps a stopping replica and an unknown stage out of deployingOn and deployedOn', () => {
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-1': replicaViewFixture({
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_STOPPING',
            deploy_stage: 'STOPPING',
          }),
        },
      }),
      inferenceNodeReplicaInventoryFixture({
        inference_node_id: 'node-2',
        display_name: 'gpu-host-02',
        inference_service_replicas_by_id: {
          'replica-2': replicaViewFixture({
            inference_service_replica_id: 'replica-2',
            inference_node_id: 'node-2',
            deploy_profile_path: 'qwen3-32b',
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_STOPPED',
            deploy_stage: 'STOPPING',
          }),
        },
      }),
      inferenceNodeReplicaInventoryFixture({
        inference_node_id: 'node-3',
        display_name: 'gpu-host-03',
        inference_service_replicas_by_id: {
          'replica-3': replicaViewFixture({
            inference_service_replica_id: 'replica-3',
            inference_node_id: 'node-3',
            deploy_profile_path: 'gemma3-27b',
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_QUIESCING',
            // A stage from a control plane newer than this frontend.
            deploy_stage: 'QUIESCING' as never,
          }),
        },
      }),
    ])
    const byConfigId = deploymentStateByDeployProfile(snapshot)

    const stopping = byConfigId.get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))!
    expect(stopping.deployingOn).toEqual([])
    expect(stopping.deployedOn).toEqual([])
    expect(stopping.otherOn).toEqual([
      {
        inferenceNodeId: 'node-1', inferenceNodeDisplayName: 'gpu-host-01',
        replicaCount: 1, phaseLabel: 'Stopping',
      },
    ])

    const stopped = byConfigId.get(deployProfileKey('onprem-ai', 'qwen3-32b'))!
    expect(stopped.deployingOn).toEqual([])
    expect(stopped.deployedOn).toEqual([])
    expect(stopped.otherOn).toEqual([
      {
        inferenceNodeId: 'node-2', inferenceNodeDisplayName: 'gpu-host-02',
        replicaCount: 1, phaseLabel: 'Stopping',
      },
    ])

    const unknown = byConfigId.get(deployProfileKey('onprem-ai', 'gemma3-27b'))!
    expect(unknown.deployingOn).toEqual([])
    expect(unknown.deployedOn).toEqual([])
    expect(unknown.otherOn).toEqual([
      {
        inferenceNodeId: 'node-3', inferenceNodeDisplayName: 'gpu-host-03',
        replicaCount: 1, phaseLabel: 'Quiescing',
      },
    ])
  })

  it('reports a blocked dependencies wait by its stage, not as deploying or failed', () => {
    // A blocked wait is neither a deployment in flight (nothing is moving) nor a
    // failure (the replica is fine; each dependency's own result carries the reason),
    // so it lands in the bucket its stage names: "Blocked on gpu-host-01".
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-1': replicaViewFixture({
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_BLOCKED',
            deploy_stage: 'BLOCKED',
          }),
        },
      }),
    ])
    const state = deploymentStateByDeployProfile(snapshot).get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))!
    expect(state.deployingOn).toEqual([])
    expect(state.deployedOn).toEqual([])
    expect(state.failedOn).toEqual([])
    expect(state.otherOn).toEqual([
      {
        inferenceNodeId: 'node-1', inferenceNodeDisplayName: 'gpu-host-01',
        replicaCount: 1, phaseLabel: 'Blocked',
      },
    ])
  })

  it('names one inference node once when it runs several services of one profile', () => {
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-a': replicaViewFixture({
            inference_service_replica_id: 'replica-a',
            inference_node_id: 'node-1',
            deploy_profile_path: 'apertus-8b-instruct',
          }),
          'replica-b': replicaViewFixture({
            inference_service_replica_id: 'replica-b',
            inference_node_id: 'node-1',
            deploy_profile_path: 'apertus-8b-instruct',
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
            deploy_stage: 'FAILED',
            error: {
              code: 'inference-service-replica-phase-time-limit-exceeded',
              message: 'MODEL_LOADING exceeded its 30 minute limit after 31 m 2 s',
              retryable: true,
              context: {},
            },
          }),
        },
      }),
    ])
    const state = deploymentStateByDeployProfile(snapshot).get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))!
    // Two services on one machine are one node with two replicas, and both the running
    // and the failed one are reported: neither is folded into the other.
    expect(state.deployedOn).toEqual([
      { inferenceNodeId: 'node-1', inferenceNodeDisplayName: 'gpu-host-01', replicaCount: 1 },
    ])
    expect(state.failedOn).toHaveLength(1)
    expect(state.failedOn[0].replicaCount).toBe(1)
    expect(state.failedOn[0].message).toContain('31 m 2 s')
  })

  it('keeps every failure reason when several replicas of one profile fail on one node', () => {
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-a': replicaViewFixture({
            inference_service_replica_id: 'replica-a',
            inference_node_id: 'node-1',
            deploy_profile_path: 'apertus-8b-instruct',
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
            deploy_stage: 'FAILED',
            error: {
              code: 'inference-service-replica-phase-container-launch-failed',
              message: 'Container exited with status 137 (OOM)',
              retryable: false,
              context: {},
            },
          }),
          'replica-b': replicaViewFixture({
            inference_service_replica_id: 'replica-b',
            inference_node_id: 'node-1',
            deploy_profile_path: 'apertus-8b-instruct',
            phase: 'INFERENCE_SERVICE_REPLICA_PHASE_FAILED',
            deploy_stage: 'FAILED',
            error: {
              code: 'inference-service-replica-phase-time-limit-exceeded',
              message: 'MODEL_LOADING exceeded its 30 minute limit after 30 m 4 s',
              retryable: true,
              context: {},
            },
          }),
        },
      }),
    ])
    const state = deploymentStateByDeployProfile(snapshot).get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))!
    expect(state.failedOn).toHaveLength(1)
    expect(state.failedOn[0].replicaCount).toBe(2)
    expect(state.failedOn[0].message).toContain('Container exited with status 137 (OOM)')
    expect(state.failedOn[0].message).toContain('MODEL_LOADING exceeded its 30 minute limit')
  })
})


describe('the deploy profile buckets follow the control plane\'s stage', () => {
  it('counts a ready replica waiting for its first test request as deploying', () => {
    // READY on the node, not yet answering through the API gateway: an expected step
    // of a deploy, never a separate "not serving" state.
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-1': replicaViewFixture({
            deploy_stage: 'STARTING',
            deploy_stage_reason: 'Waiting for the first test request through the API gateway to pass',
          }),
        },
      }),
    ])
    const state = deploymentStateByDeployProfile(snapshot).get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))!
    expect(state.deployingOn).toEqual([
      { inferenceNodeId: 'node-1', inferenceNodeDisplayName: 'gpu-host-01', replicaCount: 1 },
    ])
    expect(state.otherOn).toEqual([])
  })

  it('names a replica that should serve and does not by its stage', () => {
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-1': replicaViewFixture({
            deploy_stage: 'UNAVAILABLE',
            deploy_stage_reason: "The inference node's connection to the API gateway is failed",
          }),
        },
      }),
    ])
    const state = deploymentStateByDeployProfile(snapshot).get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))!
    expect(state.otherOn).toEqual([
      {
        inferenceNodeId: 'node-1', inferenceNodeDisplayName: 'gpu-host-01',
        replicaCount: 1, phaseLabel: 'Unavailable',
      },
    ])
  })
})

describe('a saturated replica', () => {
  it('counts as deployed: it serves clients, at its capacity', () => {
    const snapshot = inferenceServiceInventoryFixture([
      inferenceNodeReplicaInventoryFixture({
        inference_service_replicas_by_id: {
          'replica-1': replicaViewFixture({
            deploy_stage: 'SATURATED',
            deploy_stage_reason: 'Serving clients at its capacity',
          }),
        },
      }),
    ])
    const state = deploymentStateByDeployProfile(snapshot).get(deployProfileKey('onprem-ai', 'apertus-8b-instruct'))!
    expect(state.deployedOn).toHaveLength(1)
    expect(state.otherOn).toEqual([])
  })
})
