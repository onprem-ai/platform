import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'

import { checkAllModelCatalogUpdates } from './modelCatalogSources'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))
const postMock = vi.mocked(axios.post)

const ANSWER = { model_catalogs: [], check_ran: true, checked_model_catalog_ids: [] }

beforeEach(() => {
  postMock.mockReset()
})

describe('checkAllModelCatalogUpdates', () => {
  it('passes on the control plane time of the last check, and null as no time', async () => {
    postMock.mockResolvedValueOnce({ data: { ...ANSWER, every_catalog_checked_at: '2026-11-03T05:52:26.249335Z' } })
    expect((await checkAllModelCatalogUpdates()).every_catalog_checked_at).toBe(
      '2026-11-03T05:52:26.249335Z',
    )
    postMock.mockResolvedValueOnce({ data: { ...ANSWER, every_catalog_checked_at: null } })
    expect((await checkAllModelCatalogUpdates()).every_catalog_checked_at).toBeNull()
  })

  // An older control plane does not send the field: the page must fail with the
  // reason, never count minutes from a missing time ("Checked NaN ago").
  it.each([
    ['missing', ANSWER],
    ['unreadable', { ...ANSWER, every_catalog_checked_at: 'yesterday' }],
  ])('refuses a %s time with the reason and the next step', async (_case, data) => {
    postMock.mockResolvedValueOnce({ data })
    await expect(checkAllModelCatalogUpdates()).rejects.toThrow(
      /every_catalog_checked_at.*Reload the page/,
    )
  })
})
