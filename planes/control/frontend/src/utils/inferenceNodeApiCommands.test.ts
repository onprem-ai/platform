import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import {
  INFERENCE_NODES_COMMAND_PATH,
  changeCachedFileSetDirectory,
  listInferenceNodeModelArtifacts,
  removeModelImage,
  removeCachedFileSet,
  requestModelArtifactDownload,
  restartInferenceNode,
  startInferenceNodeMaintenance,
  endInferenceNodeMaintenance,
  retryModelImage,
  retryCachedFileSet,
  setInferenceNodeAdministrativeState,
} from '@/utils/inferenceNodeApiCommands'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

const get = vi.mocked(axios.get)
const post = vi.mocked(axios.post)

beforeEach(() => {
  get.mockReset().mockResolvedValue({ data: {} })
  post.mockReset().mockResolvedValue({ data: {} })
})

describe('the inference node API commands', () => {
  it('changes the cached file set directory with the node and the path in the body', async () => {
    const answer = {
      cached_file_set_directory: '/mnt/fast/cached-file-sets',
      previous_directory_removal_error: null,
    }
    post.mockResolvedValue({ data: answer })
    await expect(changeCachedFileSetDirectory('node-1', '/mnt/fast/cached-file-sets')).resolves.toEqual(answer)
    expect(post).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/cached-file-set-directory/change`,
      { inference_node_id: 'node-1', cached_file_set_directory: '/mnt/fast/cached-file-sets' },
    )
  })

  it('lists artifacts with the inference node id as its typed query', async () => {
    await listInferenceNodeModelArtifacts('node-1')
    expect(get).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/list`,
      { params: { inference_node_id: 'node-1' } },
    )
  })

  it('requests all artifacts of a profile named by its catalog and id', async () => {
    await requestModelArtifactDownload('node-1', 'acme-models', 'rtx6k/qwen')
    expect(post).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/request-download`,
      { inference_node_id: 'node-1', model_catalog_id: 'acme-models', deploy_profile_path: 'rtx6k/qwen' },
    )
  })

  it('leaves the catalog to the control plane when the listing named none', async () => {
    await requestModelArtifactDownload('node-1', null, 'rtx6k/qwen')
    expect(post).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/request-download`,
      { inference_node_id: 'node-1', deploy_profile_path: 'rtx6k/qwen' },
    )
  })

  it('addresses cached file set commands through typed bodies', async () => {
    const target = {
      inference_node_id: 'node-1',
      provider: 'huggingface',
      cache_key: 'org--model',
    }
    await removeCachedFileSet(target)
    expect(post).toHaveBeenLastCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/cached-file-sets/remove`,
      target,
    )
    await retryCachedFileSet(target)
    expect(post).toHaveBeenLastCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/cached-file-sets/retry`,
      target,
    )
  })

  it('keeps model image ids with slashes in the body', async () => {
    const target = { inference_node_id: 'node-1', model_image_id: 'vllm/vllm-openai:v1' }
    await removeModelImage(target)
    expect(post).toHaveBeenLastCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/model-images/remove`,
      target,
    )
    await retryModelImage(target)
    expect(post).toHaveBeenLastCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/model-artifacts/model-images/retry`,
      target,
    )
  })

  it('preserves the complete API error for the caller', async () => {
    const refusal = {
      response: {
        status: 409,
        data: { detail: 'Model image vllm/image:v1 is still used by replica replica-1' },
      },
    }
    post.mockRejectedValue(refusal)
    await expect(removeModelImage({
      inference_node_id: 'node-1',
      model_image_id: 'vllm/image:v1',
    })).rejects.toBe(refusal)
  })

  it('restarts an inference node with its id in the body', async () => {
    await restartInferenceNode('node-1')
    expect(post).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/restart`,
      { inference_node_id: 'node-1' },
    )
  })

  it('sets administrative state with the inference node id in the body', async () => {
    await setInferenceNodeAdministrativeState('node-1', 'removed')
    expect(post).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/set-administrative-state`,
      { inference_node_id: 'node-1', administrative_state: 'removed' },
    )
  })

  it('starts and ends a maintenance with the node, the note and the grace period', async () => {
    await startInferenceNodeMaintenance('node-1', '___probe___ note', 90)
    expect(post).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/start-maintenance`,
      { inference_node_id: 'node-1', note: '___probe___ note', grace_period_seconds: 90 },
    )
    await endInferenceNodeMaintenance('node-1')
    expect(post).toHaveBeenCalledWith(
      `${INFERENCE_NODES_COMMAND_PATH}/end-maintenance`,
      { inference_node_id: 'node-1' },
    )
  })
})
