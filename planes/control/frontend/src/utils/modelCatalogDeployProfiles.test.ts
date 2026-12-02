import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'

import {
  MODEL_CATALOG_LIST_PATH,
  fetchModelCatalogDeployProfiles,
} from './modelCatalogDeployProfiles'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

const getMock = vi.mocked(axios.get)
const postMock = vi.mocked(axios.post)

const PROFILE = { id: 'rtx6k/llama-3.1-8b', name: 'Llama 3.1 8B', routing_model_id: 'llama-3.1-8b' }

beforeEach(() => {
  getMock.mockReset()
  postMock.mockReset()
})

describe('fetchModelCatalogDeployProfiles', () => {
  it('reads the deploy profile list from the key the control plane sends', async () => {
    getMock.mockResolvedValue({ data: { deploy_profiles: [PROFILE], errors: [] } } as never)

    const result = await fetchModelCatalogDeployProfiles<typeof PROFILE>()

    expect(getMock).toHaveBeenCalledWith(MODEL_CATALOG_LIST_PATH, undefined)
    expect(result.deployProfiles).toEqual([PROFILE])
  })

  it('scopes the list to one model catalog when asked', async () => {
    getMock.mockResolvedValue({ data: { deploy_profiles: [PROFILE], errors: [] } } as never)

    await fetchModelCatalogDeployProfiles<typeof PROFILE>({ catalogId: 'onprem-ai' })

    expect(getMock).toHaveBeenCalledWith(MODEL_CATALOG_LIST_PATH, {
      params: { model_catalog_id: 'onprem-ai' },
    })
  })

  /**
   * The regression this module exists for. `configs` is the key the endpoint used to send; a
   * response carrying it instead of `deploy_profiles` means one side of the contract moved.
   * Silently reading `[]` there is what emptied the model catalog page while every request
   * returned 200, so it must be an error, and the error has to say what it actually got.
   */
  it('refuses to read a response that has no deploy profile list', async () => {
    getMock.mockResolvedValue({ data: { configs: [PROFILE], errors: [] } } as never)

    await expect(fetchModelCatalogDeployProfiles()).rejects.toThrow(
      /no `deploy_profiles` array.*configs/s,
    )
  })

  it('carries every catalog file the control plane could not read, with its reason', async () => {
    getMock.mockResolvedValue({
      data: {
        deploy_profiles: [],
        errors: [
          {
            deploy_profile_path: 'rtx6k/broken',
            file: 'rtx6k/broken/inference.yaml',
            error: 'ValueError: routing_model_id must be a non-empty string',
          },
        ],
      },
    } as never)

    const result = await fetchModelCatalogDeployProfiles()

    expect(result.deployProfiles).toEqual([])
    expect(result.errors).toEqual([
      {
        deploy_profile_path: 'rtx6k/broken',
        file: 'rtx6k/broken/inference.yaml',
        error: 'ValueError: routing_model_id must be a non-empty string',
      },
    ])
  })

  it('treats a missing error list as no errors, not as a broken response', async () => {
    getMock.mockResolvedValue({ data: { deploy_profiles: [PROFILE] } } as never)

    await expect(fetchModelCatalogDeployProfiles()).resolves.toEqual({
      deployProfiles: [PROFILE],
      errors: [],
      filterOptions: null,
    })
  })
})
