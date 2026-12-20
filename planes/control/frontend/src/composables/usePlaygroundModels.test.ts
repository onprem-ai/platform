/**
 * The playground's availability is the control plane's, not a second opinion.
 *
 * The control plane computes each model name's availability and its reason; the
 * /apis page renders them, and these tests pin by behavior that this surface renders
 * the same values, reason and all, with nothing derived on the way.
 */

import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import axios from 'axios'
import { flushPromises } from '@vue/test-utils'

import { usePlaygroundModels } from '@/composables/usePlaygroundModels'
import { useLiveStatsStore } from '@/stores/liveStats'
import type { RoutingModelAvailabilityView } from '@/stores/liveStats'
import {
  inferenceNodeReplicaInventoryFixture,
  inferenceServiceInventoryFixture,
  replicaViewFixture,
  routingModelAvailabilityFixture,
} from '@/testing/inferenceServiceInventoryFixture'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

const axiosGet = vi.mocked(axios.get)

beforeEach(() => {
  axiosGet.mockReset()
  // An empty catalog is the honest minimum: names still appear (they are serving),
  // just without capability flags. The catalog join is not what these tests pin.
  axiosGet.mockResolvedValue({ data: listAnswer([]) })
})

/** The deploy profile list as the control plane answers it. */
function listAnswer(deployProfiles: Record<string, unknown>[]) {
  return { deploy_profiles: deployProfiles, errors: [], catalogs: [], filter_options: { catalogs: [], gpu_products: [] } }
}

async function playgroundModelsForNode(
  nodeOverrides: Parameters<typeof inferenceNodeReplicaInventoryFixture>[0],
  replicaOverrides: Parameters<typeof replicaViewFixture>[0] = {},
  routingModels: RoutingModelAvailabilityView[] | null = null,
) {
  setActivePinia(createPinia())
  const store = useLiveStatsStore()
  store.inferenceServiceInventory = inferenceServiceInventoryFixture(
    [
      inferenceNodeReplicaInventoryFixture({
        ...nodeOverrides,
        inference_service_replicas_by_id: {
          'replica-1': replicaViewFixture(replicaOverrides),
        },
      }),
    ],
    routingModels,
  )
  const { playgroundModels, refresh } = usePlaygroundModels()
  await refresh()
  // The shared deploy profile list answers on its own.
  await flushPromises()
  return playgroundModels.value
}

describe('the availability', () => {
  it('renders the control plane\'s serving availability, with no reason', async () => {
    const models = await playgroundModelsForNode({})

    expect(models).toHaveLength(1)
    expect(models[0].availability).toBe('SERVING')
    expect(models[0].availabilityReason).toBeNull()
  })

  it('renders a deploying model with the control plane\'s own reason, unchanged', async () => {
    const reason = 'On gpu-host-01: Downloading model weights (21.0 GiB of 50.0 GiB downloaded)'
    const models = await playgroundModelsForNode(
      {},
      { deploy_stage: 'PREPARING', deploy_stage_reason: 'Downloading model weights' },
      [
        routingModelAvailabilityFixture({
          routing_model_id: 'apertus-8b-instruct',
          availability: 'DEPLOYING',
          availability_reason: reason,
          serving_replica_count: 0,
          counted_replica_count: 0,
        }),
      ],
    )

    expect(models).toHaveLength(1)
    expect(models[0].availability).toBe('DEPLOYING')
    expect(models[0].availabilityReason).toBe(reason)
  })

  it('renders a model that does not serve with the control plane\'s reason', async () => {
    const reason = 'On gpu-host-01: The inference node has never been heard from'
    const models = await playgroundModelsForNode(
      {},
      { deploy_stage: 'UNAVAILABLE', deploy_stage_reason: 'The inference node has never been heard from' },
      [
        routingModelAvailabilityFixture({
          routing_model_id: 'apertus-8b-instruct',
          availability: 'NOT_SERVING',
          availability_reason: reason,
          serving_replica_count: 0,
          inference_node_lost: true,
        }),
      ],
    )

    expect(models[0].availability).toBe('NOT_SERVING')
    expect(models[0].availabilityReason).toBe(reason)
  })
})

/**
 * The panel a model gets and the request it starts from come from the control plane's
 * deploy profile summary: `passthrough_smoke_test`, the request the platform's smoke test
 * sends to the passthrough API, with the full API gateway path.
 */
describe('the passthrough smoke test', () => {
  const OCR_SMOKE_TEST = {
    method: 'POST',
    path: '/apertus-8b-instruct/ocr',
    headers: { 'Content-Type': 'application/json' },
    body: { file: '___probe___', fileType: 1 },
    multipart: null,
    expected_status: 200,
  }

  function catalogEntry(overrides: Record<string, unknown>) {
    return {
      model_catalog_id: 'onprem-ai',
      deploy_profile_path: 'apertus-8b-instruct',
      routing_model_id: 'apertus-8b-instruct',
      display: { name: 'Probe OCR', short_description: 'A probe profile.', logo_url: null },
      runtime: 'paddlex',
      embedding: false,
      decisions: false,
      multimodal: true,
      reasoning: false,
      tool_use: false,
      image_output: false,
      capabilities: ['vision'],
      context_length: null,
      gateway_path: '/apertus-8b-instruct',
      passthrough_endpoints: [{ method: 'POST', path: '/apertus-8b-instruct/ocr' }],
      passthrough_smoke_test: OCR_SMOKE_TEST,
      ...overrides,
    }
  }

  async function playgroundModelFor(entry: Record<string, unknown>) {
    axiosGet.mockResolvedValue({ data: listAnswer([entry]) })
    const models = await playgroundModelsForNode({})
    expect(models).toHaveLength(1)
    return models[0]
  }

  it('gives a model with a passthrough smoke test the passthrough-json panel, pre-filled from it', async () => {
    const model = await playgroundModelFor(catalogEntry({}))

    expect(model.playgroundType).toBe('passthrough-json')
    // The control plane's full API gateway path, not a path the browser joins.
    expect(model.passthroughSmokeTest).toEqual(OCR_SMOKE_TEST)
  })

  it('gives a transcription model the transcription panel, from the capabilities the control plane derives', async () => {
    const model = await playgroundModelFor(catalogEntry({ capabilities: ['audio', 'transcription'] }))

    expect(model.playgroundType).toBe('transcription')
  })

  it('gives an image-generation model the image-gen panel', async () => {
    const model = await playgroundModelFor(catalogEntry({ capabilities: ['image-gen'] }))

    expect(model.playgroundType).toBe('image-gen')
  })

  it('gives an image model on a general engine the image-gen panel, also with two endpoints and no smoke test', async () => {
    // FLUX on SGLang Diffusion: the profile declares image output and two endpoints, so
    // the control plane renders no smoke test request.
    const endpoints = [
      { method: 'POST', path: '/flux-probe/v1/images/generations' },
      { method: 'POST', path: '/flux-probe/v1/images/edits' },
    ]
    const model = await playgroundModelFor(
      catalogEntry({
        runtime: 'sglang-diffusion',
        image_output: true,
        capabilities: ['vision', 'image-gen'],
        passthrough_endpoints: endpoints,
        passthrough_smoke_test: null,
      }),
    )

    expect(model.playgroundType).toBe('image-gen')
    expect(model.passthroughEndpoints).toEqual(endpoints)
  })

  it('gives an image model without a passthrough API the chat panel', async () => {
    const model = await playgroundModelFor(
      catalogEntry({
        image_output: true,
        capabilities: ['vision', 'image-gen'],
        gateway_path: null,
        passthrough_endpoints: [],
        passthrough_smoke_test: null,
      }),
    )

    expect(model.playgroundType).toBe('chat')
  })

  it('gives a model without a passthrough smoke test the chat panel', async () => {
    const model = await playgroundModelFor(
      catalogEntry({ gateway_path: null, passthrough_endpoints: [], passthrough_smoke_test: null }),
    )

    expect(model.playgroundType).toBe('chat')
    expect(model.passthroughSmokeTest).toBeNull()
  })

  it('gives an embedding model the embeddings panel, not the chat panel', async () => {
    const model = await playgroundModelFor(
      catalogEntry({ gateway_path: null, passthrough_endpoints: [], passthrough_smoke_test: null, embedding: true }),
    )

    expect(model.playgroundType).toBe('embeddings')
  })
})

describe('refresh', () => {
  it('reads the shared deploy profile list again, beside the endpoints', async () => {
    setActivePinia(createPinia())
    const listReads = () =>
      axiosGet.mock.calls.filter(([url]) => url === '/api/v1/model-catalog/deploy-profiles/list').length
    const { refresh } = usePlaygroundModels()
    await flushPromises()
    expect(listReads()).toBe(1)

    await refresh()
    expect(listReads()).toBe(2)
  })
})
