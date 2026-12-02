import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { defineComponent, h, KeepAlive, reactive } from 'vue'

import { useAuthStore } from '@/stores/auth'
import type { ModelCatalogView } from '@/utils/modelCatalogSources'
import {
  checkAllModelCatalogUpdates,
  fetchModelCatalogUpdates,
} from '@/utils/modelCatalogSources'
import { showFailureToast } from '@/utils/error'
import { toast } from 'vue-sonner'
import { formatAgo, useModelCatalogUpdates } from './useModelCatalogUpdates'

const liveStats = reactive({ modelCatalogInventory: null as unknown })
vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
vi.mock('@/utils/modelCatalogSources', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogSources')>()),
  checkAllModelCatalogUpdates: vi.fn(),
  fetchModelCatalogUpdates: vi.fn(),
}))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock('@/utils/error', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/error')>()),
  showFailureToast: vi.fn(),
}))

/** A catalog id in the form the control plane generates. */
const ACME = '0199e1a2-0000-7000-8000-0000000ac3e0'

function catalog(overrides: Partial<ModelCatalogView> = {}): ModelCatalogView {
  return {
    model_catalog_id: ACME,
    name: 'acme',
    draft_of_model_catalog_id: null,
    source_location: 'https://10.0.4.12/acme/catalog.git',
    git_ref: 'main',
    git_subdirectory: null,
    enabled: true,
    is_official: false,
    credential_configured: false,
    retained_revisions: 3,
    current_model_catalog_revision_id: 'a'.repeat(40),
    deploy_profile_count: 1,
    invalid_deploy_profile_count: 0,
    import_started_at: null,
    last_fetch_started_at: null,
    last_fetch_finished_at: null,
    last_fetch_status: 'ok',
    last_fetch_reason: null,
    available_model_catalog_revision_id: 'b'.repeat(40),
    available_checked_at: '2026-11-03T04:00:00Z',
    update_available: true,
    last_check_status: 'ok',
    last_check_reason: null,
    ...overrides,
  }
}

type Updates = ReturnType<typeof useModelCatalogUpdates>

async function mountWith(permissions: string[], onCatalogsUpdated = vi.fn()) {
  const pinia = createPinia()
  setActivePinia(pinia)
  useAuthStore().user = { permissions } as never
  let updates: Updates | null = null
  const Page = defineComponent({
    setup() {
      updates = useModelCatalogUpdates(onCatalogsUpdated)
      return () => h('div')
    },
  })
  const wrapper = mount(
    defineComponent({ setup: () => () => h(KeepAlive, null, [h(Page)]) }),
    { global: { plugins: [pinia] } },
  )
  await flushPromises()
  return { wrapper, updates: updates! }
}

beforeEach(() => {
  vi.mocked(checkAllModelCatalogUpdates).mockReset()
  vi.mocked(fetchModelCatalogUpdates).mockReset()
  vi.mocked(showFailureToast).mockClear()
  vi.mocked(toast.success).mockClear()
  liveStats.modelCatalogInventory = null
})

describe('useModelCatalogUpdates', () => {
  it('checks in the background when the page opens, without forcing the source', async () => {
    vi.mocked(checkAllModelCatalogUpdates).mockResolvedValue({
      model_catalogs: [catalog(), catalog({ model_catalog_id: 'plain', update_available: false })],
      check_ran: true,
      checked_model_catalog_ids: [ACME],
      every_catalog_checked_at: null,
    })
    const { updates } = await mountWith(['model-catalog:write'])

    expect(checkAllModelCatalogUpdates).toHaveBeenCalledTimes(1)
    expect(vi.mocked(checkAllModelCatalogUpdates).mock.calls[0]).toEqual([])
    expect(updates.catalogsWithUpdate.value.map((c) => c.model_catalog_id)).toEqual([ACME])
    expect(updates.applyUnavailableReason.value).toBeNull()
  })

  it('updates every catalog that offers an update, then reloads the profiles', async () => {
    vi.mocked(checkAllModelCatalogUpdates).mockResolvedValue({
      model_catalogs: [catalog()],
      check_ran: true,
      checked_model_catalog_ids: [],
      every_catalog_checked_at: null,
    })
    vi.mocked(fetchModelCatalogUpdates).mockResolvedValue(catalog({ update_available: false }))
    const onCatalogsUpdated = vi.fn()
    const { updates } = await mountWith(['model-catalog:write'], onCatalogsUpdated)

    await updates.applyUpdates()

    expect(fetchModelCatalogUpdates).toHaveBeenCalledWith(ACME)
    expect(onCatalogsUpdated).toHaveBeenCalledTimes(1)
  })

  it('never asks the control plane for an account that cannot change catalogs, and says why', async () => {
    const { updates } = await mountWith(['model-catalog:read'])

    expect(checkAllModelCatalogUpdates).not.toHaveBeenCalled()
    expect(updates.applyUnavailableReason.value).toContain('model-catalog:write')
    // No answer, so no time: never an invented one.
    expect(updates.checkedAgo.value).toBeNull()
  })

  it('says every catalog is up to date when none offers an update', async () => {
    vi.mocked(checkAllModelCatalogUpdates).mockResolvedValue({
      model_catalogs: [catalog({ update_available: false })],
      check_ran: true,
      checked_model_catalog_ids: [ACME],
      every_catalog_checked_at: new Date(Date.now() - 2 * 60_000).toISOString(),
    })
    const { updates } = await mountWith(['model-catalog:write'])

    // The control plane's time of the last check, counted in minutes.
    expect(updates.checkedAgo.value).toBe('Checked 2 min ago')
    expect(updates.catalogsWithUpdate.value).toEqual([])
    expect(updates.applyUnavailableReason.value).toBe('Every model catalog is up to date')
  })
})

describe('checkNow', () => {
  it('asks every source with force and says what it found', async () => {
    vi.mocked(checkAllModelCatalogUpdates).mockResolvedValue({
      model_catalogs: [catalog({ update_available: false })],
      check_ran: true,
      checked_model_catalog_ids: [ACME],
      every_catalog_checked_at: null,
    })
    const { updates } = await mountWith(['model-catalog:write'])
    vi.mocked(checkAllModelCatalogUpdates).mockResolvedValue({
      model_catalogs: [catalog()],
      check_ran: true,
      checked_model_catalog_ids: [ACME],
      every_catalog_checked_at: null,
    })

    await updates.checkNow()

    expect(vi.mocked(checkAllModelCatalogUpdates).mock.calls[1]).toEqual([{ force: true }])
    expect(updates.catalogsWithUpdate.value.map((c) => c.model_catalog_id)).toEqual([ACME])
    expect(toast.success).toHaveBeenCalledWith('1 model catalog has an update')
  })

  it('tells the failure with its reason', async () => {
    vi.mocked(checkAllModelCatalogUpdates).mockResolvedValue({
      model_catalogs: [],
      check_ran: true,
      checked_model_catalog_ids: [],
      every_catalog_checked_at: null,
    })
    const { updates } = await mountWith(['model-catalog:write'])
    vi.mocked(checkAllModelCatalogUpdates).mockRejectedValue(new Error('the repository at 10.0.4.12 refused the connection'))

    await updates.checkNow()

    expect(showFailureToast).toHaveBeenCalledTimes(1)
    expect(vi.mocked(showFailureToast).mock.calls[0]![1]).toBeInstanceOf(Error)
    expect(updates.applyUnavailableReason.value).toContain('refused the connection')
  })

  it('is disabled with the reason for an account that cannot change catalogs', async () => {
    const { updates } = await mountWith(['model-catalog:read'])

    expect(updates.checkUnavailableReason.value).toContain('model-catalog:write')
    await updates.checkNow()
    expect(checkAllModelCatalogUpdates).not.toHaveBeenCalled()
  })
})

describe('formatAgo', () => {
  it.each([
    [10_000, 'just now'],
    [2 * 60_000, '2 min ago'],
    [59 * 60_000, '59 min ago'],
    [3 * 3_600_000, '3 h ago'],
    [26 * 3_600_000, '1 day ago'],
    [3 * 86_400_000, '3 days ago'],
  ])('%i ms reads as %s', (elapsed, text) => {
    expect(formatAgo(elapsed)).toBe(text)
  })
})
