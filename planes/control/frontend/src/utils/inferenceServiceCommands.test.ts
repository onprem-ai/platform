import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import {
  INFERENCE_SERVICES_COMMAND_PATH,
  deployInferenceService,
  restartInferenceServiceReplicas,
  retryInferenceServiceReplicas,
  undeployInferenceService,
  undeployInferenceServiceReplicas,
} from '@/utils/inferenceServiceCommands'
import { formatApiError } from '@/utils/error'
import { GPU_UUID_A, replicaViewFixture } from '@/testing/inferenceServiceInventoryFixture'

vi.mock('axios', () => ({ default: { post: vi.fn() } }))

const post = vi.mocked(axios.post)

describe('the inference service commands', () => {
  beforeEach(() => {
    post.mockReset()
  })

  it('deploys with the body the control plane validates', async () => {
    post.mockResolvedValue({
      data: {
        inference_service: {
          inference_service_id: 'service-1',
          deploy_profile_path: 'apertus-8b-instruct',
          requested_at: '2026-09-06T09:00:00Z',
          replicas: [replicaViewFixture()],
        },
        dry_run_result: null,
        warnings: [],
      },
    })
    const command = {
      deploy_request_id: '00000000-0000-4000-8000-000000000001',
      deploy_profile_path: 'apertus-8b-instruct',
      replicas: [{ inference_node_id: 'node-1', gpu_uuids: [GPU_UUID_A] }],
    }
    const result = await deployInferenceService(command)
    expect(post).toHaveBeenCalledWith(`${INFERENCE_SERVICES_COMMAND_PATH}/deploy`, command)
    expect(result.inference_service?.replicas[0].inference_service_replica_id).toBe('replica-1')
    expect(result.warnings).toEqual([])
  })

  it('addresses undeploy by inference service and the replica commands by replica', async () => {
    post.mockResolvedValue({ data: '' })
    await undeployInferenceService('service-1')
    expect(post).toHaveBeenCalledWith(`${INFERENCE_SERVICES_COMMAND_PATH}/undeploy`, {
      inference_service_id: 'service-1',
    })
    post.mockResolvedValue({ data: { inference_service_id: 's', deploy_profile_path: 'c', requested_at: 't', replicas: [] } })
    await undeployInferenceServiceReplicas(['replica-1'])
    expect(post).toHaveBeenLastCalledWith(`${INFERENCE_SERVICES_COMMAND_PATH}/replicas/undeploy`, {
      inference_service_replica_ids: ['replica-1'],
    })
    await restartInferenceServiceReplicas(['replica-1', 'replica-2'])
    expect(post).toHaveBeenLastCalledWith(`${INFERENCE_SERVICES_COMMAND_PATH}/replicas/restart`, {
      inference_service_replica_ids: ['replica-1', 'replica-2'],
    })
    await retryInferenceServiceReplicas(['replica-1', 'replica-2'])
    expect(post).toHaveBeenLastCalledWith(`${INFERENCE_SERVICES_COMMAND_PATH}/replicas/retry`, {
      inference_service_replica_ids: ['replica-1', 'replica-2'],
    })
  })

  it('lets the control plane\'s complete sentence reach the caller', async () => {
    const detail =
      'Inference node node-1 has not reported its hardware inventory yet, so its GPUs '
      + 'cannot be selected; wait for the node to connect and report, then deploy again'
    post.mockRejectedValue({ response: { status: 409, data: { detail } }, message: 'Request failed with status code 409' })
    await expect(
      deployInferenceService({
        deploy_request_id: '00000000-0000-4000-8000-000000000002',
        deploy_profile_path: 'apertus-8b-instruct',
        replicas: [{ inference_node_id: 'node-1', gpu_uuids: [GPU_UUID_A] }],
      }),
    ).rejects.toMatchObject({ response: { status: 409 } })
    try {
      await deployInferenceService({
        deploy_request_id: '00000000-0000-4000-8000-000000000002',
        deploy_profile_path: 'apertus-8b-instruct',
        replicas: [{ inference_node_id: 'node-1', gpu_uuids: [GPU_UUID_A] }],
      })
      expect.unreachable('deploy must reject')
    } catch (error: unknown) {
      expect(formatApiError(error, 'fallback')).toBe(detail)
    }
  })
})
