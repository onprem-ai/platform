/**
 * The one shared deploy profile list: read once per sign-in for every page that asks,
 * read again when a catalog changes and every 3 seconds while a catalog is updating,
 * and never blanked by a read in the background.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { reactive } from 'vue'

import {
  DEPLOY_PROFILES_UPDATING_POLL_MILLISECONDS,
  useDeployProfiles,
  useDeployProfilesStore,
} from '@/stores/deployProfiles'
import { useAuthStore } from '@/stores/auth'
import {
  fetchModelCatalogDeployProfiles,
  type DeployProfileListRow,
  type ModelCatalogBuildStatus,
  type ModelCatalogDeployProfileList,
} from '@/utils/modelCatalogDeployProfiles'
import type { ModelCatalogView } from '@/utils/modelCatalogSources'

const liveStats = reactive({
  modelCatalogInventory: null as { model_catalogs: ModelCatalogView[] } | null,
  subscribe: vi.fn(),
  unsubscribe: vi.fn(),
})
vi.mock('@/stores/liveStats', () => ({ useLiveStatsStore: () => liveStats }))
vi.mock('@/utils/modelCatalogDeployProfiles', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogDeployProfiles')>()),
  fetchModelCatalogDeployProfiles: vi.fn(),
}))

const fetchList = vi.mocked(fetchModelCatalogDeployProfiles)

function row(modelCatalogId: string, deployProfilePath: string): DeployProfileListRow {
  return { model_catalog_id: modelCatalogId, deploy_profile_path: deployProfilePath } as DeployProfileListRow
}

function status(state: ModelCatalogBuildStatus['status']): ModelCatalogBuildStatus {
  return {
    model_catalog_id: 'onprem-ai',
    status: state,
    rows_from_revision_id: 'a'.repeat(40),
    updating_to_revision_id: state === 'updating' ? 'b'.repeat(40) : null,
    updating_since: state === 'updating' ? '2026-12-03T10:00:00Z' : null,
    updating_progress: state === 'updating' ? { profiles_built: 1, profiles_total: 4 } : null,
    failure: null,
  }
}

function answer(rows: DeployProfileListRow[], catalogStatus: ModelCatalogBuildStatus['status'] = 'current'): ModelCatalogDeployProfileList {
  return { deployProfiles: rows, errors: [], catalogs: [status(catalogStatus)], filterOptions: {} as never }
}

function catalog(revision: string): { model_catalogs: ModelCatalogView[] } {
  return {
    model_catalogs: [
      {
        model_catalog_id: 'onprem-ai',
        name: 'onprem-ai',
        enabled: true,
        current_model_catalog_revision_id: revision,
      } as ModelCatalogView,
    ],
  }
}

beforeEach(() => {
  setActivePinia(createPinia())
  liveStats.modelCatalogInventory = null
  // Signed in: the store follows the catalogs' live channel.
  useAuthStore().user = { username: '___probe___' } as never
})

afterEach(() => {
  // The live channel is shared by every test: a store left running would read on the
  // next test's catalog changes.
  useDeployProfilesStore().$dispose()
  vi.useRealTimers()
  vi.clearAllMocks()
})

describe('the shared deploy profile list', () => {
  it('is read once for every page that asks for it', async () => {
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/a')]))

    const first = useDeployProfiles()
    expect(first.loading).toBe(true)
    expect(first.rows).toBeNull()
    useDeployProfiles()
    useDeployProfiles()
    await flushPromises()

    expect(fetchList).toHaveBeenCalledTimes(1)
    expect(first.loading).toBe(false)
    expect(first.rows).toEqual([row('onprem-ai', 'rtx6k/a')])
    expect(liveStats.subscribe).toHaveBeenCalledWith('model_catalog_inventory')
    expect(liveStats.subscribe).toHaveBeenCalledTimes(1)
  })

  it('keys a profile by its catalog and its path, so two catalogs sharing a path stay apart', async () => {
    fetchList.mockResolvedValue({
      ...answer([]),
      deployProfiles: [
        { ...row('onprem-ai', 'rtx6k/a'), routing_model_id: 'official' },
        { ...row('onprem-ai-draft', 'rtx6k/a'), routing_model_id: 'draft' },
      ] as DeployProfileListRow[],
    })
    const store = useDeployProfiles()
    await flushPromises()

    expect(store.rowOf('onprem-ai', 'rtx6k/a')?.routing_model_id).toBe('official')
    expect(store.rowOf('onprem-ai-draft', 'rtx6k/a')?.routing_model_id).toBe('draft')
    expect(store.rowOf('other', 'rtx6k/a')).toBeNull()
  })

  it('is read again in the background on every message of the catalogs channel', async () => {
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/a')]))
    liveStats.modelCatalogInventory = catalog('a'.repeat(40))
    const store = useDeployProfiles()
    await flushPromises()
    expect(fetchList).toHaveBeenCalledTimes(1)

    // A build of the same revision (a new control plane version, a retried build)
    // announces the same catalogs: the rows may still have changed, so it reads.
    let resolve: (value: ModelCatalogDeployProfileList) => void = () => {}
    fetchList.mockReturnValueOnce(new Promise((done) => { resolve = done }))
    liveStats.modelCatalogInventory = catalog('a'.repeat(40))
    await flushPromises()
    expect(fetchList).toHaveBeenCalledTimes(2)
    // While it reads, the rows already shown stay.
    expect(store.rows).toEqual([row('onprem-ai', 'rtx6k/a')])
    expect(store.loading).toBe(false)

    resolve(answer([row('onprem-ai', 'rtx6k/b')]))
    await flushPromises()
    expect(store.rows).toEqual([row('onprem-ai', 'rtx6k/b')])
  })

  it('coalesces a burst of messages into one read in flight and one after it', async () => {
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/a')]))
    useDeployProfiles()
    await flushPromises()
    expect(fetchList).toHaveBeenCalledTimes(1)

    let resolve: (value: ModelCatalogDeployProfileList) => void = () => {}
    fetchList.mockReturnValueOnce(new Promise((done) => { resolve = done }))
    for (const revision of ['b', 'c', 'd', 'e']) {
      liveStats.modelCatalogInventory = catalog(revision.repeat(40))
      await flushPromises()
    }
    expect(fetchList).toHaveBeenCalledTimes(2)

    resolve(answer([row('onprem-ai', 'rtx6k/a')]))
    await flushPromises()
    expect(fetchList).toHaveBeenCalledTimes(3)
  })

  it('is read every 3 seconds only while a catalog is updating', async () => {
    vi.useFakeTimers()
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/a')], 'updating'))
    const store = useDeployProfiles()
    await flushPromises()
    expect(fetchList).toHaveBeenCalledTimes(1)
    expect(store.anyCatalogUpdating).toBe(true)

    await vi.advanceTimersByTimeAsync(DEPLOY_PROFILES_UPDATING_POLL_MILLISECONDS - 1)
    expect(fetchList).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(fetchList).toHaveBeenCalledTimes(2)

    // The build finished: the catalog is current, and the reads stop.
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/b')], 'current'))
    await vi.advanceTimersByTimeAsync(DEPLOY_PROFILES_UPDATING_POLL_MILLISECONDS)
    expect(fetchList).toHaveBeenCalledTimes(3)
    expect(store.rows).toEqual([row('onprem-ai', 'rtx6k/b')])
    await vi.advanceTimersByTimeAsync(DEPLOY_PROFILES_UPDATING_POLL_MILLISECONDS * 5)
    expect(fetchList).toHaveBeenCalledTimes(3)
  })

  it('does not poll while every catalog is current or failed', async () => {
    vi.useFakeTimers()
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/a')], 'failed'))
    useDeployProfiles()
    await flushPromises()

    await vi.advanceTimersByTimeAsync(DEPLOY_PROFILES_UPDATING_POLL_MILLISECONDS * 5)
    expect(fetchList).toHaveBeenCalledTimes(1)
  })

  it('keeps the rows shown when a read in the background fails, and names the reason', async () => {
    fetchList.mockResolvedValueOnce(answer([row('onprem-ai', 'rtx6k/a')]))
    const store = useDeployProfiles()
    await flushPromises()

    fetchList.mockRejectedValueOnce({
      isAxiosError: true,
      response: { status: 503, data: { detail: 'The database is not reachable', error_report_id: 'er-___probe___' } },
    })
    await store.refresh()

    expect(store.rows).toEqual([row('onprem-ai', 'rtx6k/a')])
    expect(store.failure?.message).toContain('The database is not reachable')
    expect(store.loading).toBe(false)

    // The next answer clears the failure.
    fetchList.mockResolvedValueOnce(answer([row('onprem-ai', 'rtx6k/a')]))
    await store.refresh()
    expect(store.failure).toBeNull()
  })

  it('reports a failed first read as a failure, not as an empty list', async () => {
    fetchList.mockRejectedValueOnce(new Error('`deploy_profiles` missing'))
    const store = useDeployProfiles()
    await flushPromises()

    expect(store.rows).toBeNull()
    expect(store.loading).toBe(false)
    expect(store.failure?.message).toContain('`deploy_profiles` missing')
  })

  it('drops the list on sign-out and reads it again on the next sign-in', async () => {
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/a')]))
    const store = useDeployProfiles()
    await flushPromises()
    const auth = useAuthStore()

    auth.user = null
    await flushPromises()
    expect(store.rows).toBeNull()
    expect(liveStats.unsubscribe).toHaveBeenCalledWith('model_catalog_inventory')

    auth.user = { username: '___probe___' } as never
    await flushPromises()
    expect(fetchList).toHaveBeenCalledTimes(2)
    expect(store.rows).toEqual([row('onprem-ai', 'rtx6k/a')])
  })

  it('joins a read already running and reads once more after it, never two at once', async () => {
    let resolve: (value: ModelCatalogDeployProfileList) => void = () => {}
    fetchList.mockReturnValueOnce(new Promise((done) => { resolve = done }))
    fetchList.mockResolvedValue(answer([row('onprem-ai', 'rtx6k/second')]))
    const store = useDeployProfilesStore()
    store.ensureLoaded()
    void store.refresh()
    void store.refresh()
    expect(fetchList).toHaveBeenCalledTimes(1)

    resolve(answer([row('onprem-ai', 'rtx6k/first')]))
    await flushPromises()
    expect(fetchList).toHaveBeenCalledTimes(2)
    expect(store.rows).toEqual([row('onprem-ai', 'rtx6k/second')])
  })
})
