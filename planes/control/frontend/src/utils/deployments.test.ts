import { describe, expect, it } from 'vitest'
import type { InferenceServiceInventorySnapshot } from '@/stores/liveStats'
import { deploymentsOf, describeReplicaAction } from '@/utils/deployments'

// A replica as the snapshot carries it; only the fields the Deployments page reads matter.
function replica(overrides: Record<string, unknown>) {
  return {
    inference_service_replica_id: 'replica-1',
    inference_service_id: 'service-1',
    routing_model_id: 'model-a',
    deploy_profile_path: 'profile-a',
    model_catalog_revision_id: 'a'.repeat(40),
    requested_at: '2026-10-20T10:00:00Z',
    desired_gpu_allocations: [{ gpu_uuid: 'GPU-aaaa', vram_allocated_bytes: 1024 }],
    deploy_stage: 'SERVING',
    deploy_stage_reason: null,
    serving: true,
    removal_requested_at: null,
    ...overrides,
  }
}

function node(id: string, name: string, replicas: ReturnType<typeof replica>[]) {
  return {
    inference_node_id: id,
    display_name: name,
    inference_service_replicas_by_id: Object.fromEntries(replicas.map((r) => [r.inference_service_replica_id, r])),
  }
}

function snapshot(nodes: ReturnType<typeof node>[], models: Record<string, unknown> = {}): InferenceServiceInventorySnapshot {
  return {
    generated_at: '2026-10-26T10:00:00Z',
    inference_nodes_by_id: Object.fromEntries(nodes.map((n) => [n.inference_node_id, n])),
    routing_models_by_id: models,
  } as unknown as InferenceServiceInventorySnapshot
}

const MODEL_A = {
  routing_model_id: 'model-a', availability: 'DEGRADED', availability_reason: '1 of 2 replicas serving',
  serving_replica_count: 1, counted_replica_count: 2, replica_count: 2, inference_node_lost: false,
}

describe('deploymentsOf', () => {
  it('gathers one service\'s replicas from every server into one deployment', () => {
    const deployments = deploymentsOf(snapshot([
      node('node-b', 'beta', [replica({ inference_service_replica_id: 'r2', requested_at: '2026-10-21T10:00:00Z', serving: false, deploy_stage: 'FAILED', deploy_stage_reason: 'The engine exited' })]),
      node('node-a', 'alpha', [replica({ inference_service_replica_id: 'r1' })]),
    ], { 'model-a': MODEL_A }))

    expect(deployments).toHaveLength(1)
    const [deployment] = deployments
    expect(deployment.routingModelId).toBe('model-a')
    expect(deployment.availability?.availability).toBe('DEGRADED')
    // Replicas by server name; the deployment began with its first replica.
    expect(deployment.replicas.map((r) => r.inferenceNodeDisplayName)).toEqual(['alpha', 'beta'])
    expect(deployment.servingReplicaCount).toBe(1)
    expect(deployment.deployedAt).toBe('2026-10-20T10:00:00Z')
    expect(deployment.replicas[1].deployStageReason).toBe('The engine exited')
    expect(deployment.replicas[0].gpus).toEqual([{ gpuUuid: 'GPU-aaaa', vramAllocatedBytes: 1024 }])
  })

  it('lists named models first, by name, and a service without a name after them, with no availability', () => {
    const deployments = deploymentsOf(snapshot([
      node('node-a', 'alpha', [
        replica({ inference_service_replica_id: 'r1', inference_service_id: 'svc-unnamed', routing_model_id: null }),
        replica({ inference_service_replica_id: 'r2', inference_service_id: 'svc-z', routing_model_id: 'model-z' }),
        replica({ inference_service_replica_id: 'r3', inference_service_id: 'svc-a', routing_model_id: 'model-a' }),
      ]),
    ], { 'model-a': MODEL_A, 'model-z': { ...MODEL_A, routing_model_id: 'model-z' } }))

    expect(deployments.map((d) => d.routingModelId)).toEqual(['model-a', 'model-z', null])
    expect(deployments[2].availability).toBeNull()
  })

  it('names each distinct catalog revision the replicas of a deployment run', () => {
    const [same] = deploymentsOf(snapshot([
      node('node-a', 'host-a', [replica({ inference_service_replica_id: 'replica-1' })]),
      node('node-b', 'host-b', [replica({ inference_service_replica_id: 'replica-2' })]),
    ]))
    const [differing] = deploymentsOf(snapshot([
      node('node-a', 'host-a', [replica({ inference_service_replica_id: 'replica-1', model_catalog_revision_id: 'c'.repeat(40) })]),
      node('node-b', 'host-b', [replica({ inference_service_replica_id: 'replica-2' })]),
    ]))
    const [unrecorded] = deploymentsOf(snapshot([
      node('node-a', 'host-a', [replica({ model_catalog_revision_id: null })]),
    ]))

    expect(same.modelCatalogRevisionIds).toEqual(['a'.repeat(40)])
    expect(differing.modelCatalogRevisionIds).toEqual(['a'.repeat(40), 'c'.repeat(40)])
    expect(unrecorded.modelCatalogRevisionIds).toEqual([])
  })

  it('answers an empty list for a snapshot with nothing deployed', () => {
    expect(deploymentsOf(snapshot([node('node-a', 'alpha', [])]))).toEqual([])
  })
})

describe('describeReplicaAction', () => {
  const deployments = deploymentsOf(snapshot([
    node('node-a', 'alpha', [
      replica({ inference_service_replica_id: 'r1' }),
      replica({ inference_service_replica_id: 'r2', serving: false }),
    ]),
    node('node-b', 'beta', [
      replica({ inference_service_replica_id: 'r3' }),
      // On its way out already: never counted as kept.
      replica({ inference_service_replica_id: 'r4', removal_requested_at: '2026-10-26T10:00:00Z' }),
      replica({ inference_service_replica_id: 'other', inference_service_id: 'service-2', routing_model_id: 'model-b' }),
    ]),
  ]))

  it('says what the deployment keeps, and how much of it serves', () => {
    expect(describeReplicaAction('undeploy', deployments, ['r1'])).toEqual([
      'model-a: 1 replica on alpha is stopped and removed. The deployment keeps 2 replicas, 1 serving now.',
    ])
  })

  it('says when nothing is left, per deployment', () => {
    const undeploy = describeReplicaAction('undeploy', deployments, ['r1', 'r2', 'other'])
    expect(undeploy).toHaveLength(2)
    expect(undeploy[0]).toContain('keeps 1 replica, 1 serving now')
    expect(undeploy[1]).toContain('model-b: 1 replica on beta is stopped and removed. No replica is left')
    const [restart] = describeReplicaAction('restart', deployments, ['r1', 'r2', 'r3'])
    expect(restart).toContain('3 replicas on alpha, beta are stopped and started again')
    expect(restart).toContain('requests fail until one has loaded the model again')
  })
})
