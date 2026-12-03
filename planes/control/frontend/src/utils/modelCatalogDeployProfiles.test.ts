import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'

import {
  DEPLOY_PROFILE_GET_PATH,
  MODEL_CATALOG_LIST_PATH,
  deployProfileKey,
  fetchDeployProfileRecord,
  fetchModelCatalogDeployProfiles,
} from './modelCatalogDeployProfiles'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

const getMock = vi.mocked(axios.get)
const postMock = vi.mocked(axios.post)

const PROFILE = { model_catalog_id: 'onprem-ai', deploy_profile_path: 'rtx6k/llama-3.1-8b', routing_model_id: 'llama-3.1-8b' }
const CATALOG = {
  model_catalog_id: 'onprem-ai',
  status: 'current',
  rows_from_revision_id: 'a'.repeat(40),
  updating_to_revision_id: null,
  updating_since: null,
  updating_progress: null,
  failure: null,
}
const FILTER_OPTIONS = { catalogs: [], gpu_products: [] }

beforeEach(() => {
  getMock.mockReset()
  postMock.mockReset()
})

describe('fetchModelCatalogDeployProfiles', () => {
  it('reads the rows, the catalog statuses and the filter options from the keys the control plane sends', async () => {
    getMock.mockResolvedValue({
      data: { deploy_profiles: [PROFILE], errors: [], catalogs: [CATALOG], filter_options: FILTER_OPTIONS },
    } as never)

    const result = await fetchModelCatalogDeployProfiles()

    expect(getMock).toHaveBeenCalledWith(MODEL_CATALOG_LIST_PATH)
    expect(result).toEqual({
      deployProfiles: [PROFILE],
      errors: [],
      catalogs: [CATALOG],
      filterOptions: FILTER_OPTIONS,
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

  it('refuses a response without the catalog statuses, since whether rows are current cannot be told', async () => {
    getMock.mockResolvedValue({ data: { deploy_profiles: [PROFILE], filter_options: FILTER_OPTIONS } } as never)

    await expect(fetchModelCatalogDeployProfiles()).rejects.toThrow(/no `catalogs` array/)
  })

  it('refuses a response without the filter options', async () => {
    getMock.mockResolvedValue({ data: { deploy_profiles: [PROFILE], catalogs: [CATALOG] } } as never)

    await expect(fetchModelCatalogDeployProfiles()).rejects.toThrow(/no `filter_options`/)
  })

  it('carries every catalog file the control plane could not read, with its reason', async () => {
    const error = {
      deploy_profile_path: 'rtx6k/broken',
      file: 'rtx6k/broken/inference.yaml',
      error: 'ValueError: routing_model_id must be a non-empty string',
    }
    getMock.mockResolvedValue({
      data: { deploy_profiles: [], errors: [error], catalogs: [CATALOG], filter_options: FILTER_OPTIONS },
    } as never)

    const result = await fetchModelCatalogDeployProfiles()

    expect(result.deployProfiles).toEqual([])
    expect(result.errors).toEqual([error])
  })

  it('treats a missing error list as no errors, not as a broken response', async () => {
    getMock.mockResolvedValue({
      data: { deploy_profiles: [PROFILE], catalogs: [CATALOG], filter_options: FILTER_OPTIONS },
    } as never)

    await expect(fetchModelCatalogDeployProfiles()).resolves.toMatchObject({ deployProfiles: [PROFILE], errors: [] })
  })
})

describe('fetchDeployProfileRecord', () => {
  it('reads one profile by its catalog and its path', async () => {
    getMock.mockResolvedValue({ data: PROFILE } as never)

    await expect(fetchDeployProfileRecord('onprem-ai', 'rtx6k/llama-3.1-8b')).resolves.toEqual(PROFILE)
    expect(getMock).toHaveBeenCalledWith(DEPLOY_PROFILE_GET_PATH, {
      params: { model_catalog_id: 'onprem-ai', deploy_profile_path: 'rtx6k/llama-3.1-8b' },
    })
  })
})

describe('deployProfileKey', () => {
  it('keeps two catalogs that share a path apart', () => {
    expect(deployProfileKey('onprem-ai', 'rtx6k/a')).not.toBe(deployProfileKey('onprem-ai-draft', 'rtx6k/a'))
    expect(deployProfileKey('onprem-ai', 'rtx6k/a')).toBe(deployProfileKey('onprem-ai', 'rtx6k/a'))
  })
})
