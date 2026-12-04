/**
 * The one copy of the deploy profile list in the browser.
 *
 * Every page that names deploy profiles (Models, Infrastructure, APIs, the playground)
 * reads this store instead of fetching the list itself. The list is read once per
 * sign-in, the first time a page asks for it (`useDeployProfiles`), and then:
 *
 * - read again in the background on every message of the `model_catalog_inventory`
 *   live channel (a catalog added, removed, enabled, disabled or built), a burst
 *   coalesced into one read in flight and one after it;
 * - read again every 3 seconds while any catalog's status is `updating`, so the rows of
 *   a finished build arrive without a reload; never while every catalog is current or
 *   failed.
 *
 * A read in the background never blanks rows already shown: `rows` keeps the last
 * answer until the next one lands, and a failed read keeps them too and sets `failure`.
 * The states are distinct: `loading` (no answer yet), `rows` (the answer), `failure`
 * (the reason the last read failed, with its error report id).
 */

import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
import { useAuthStore } from '@/stores/auth'
import { useLiveStatsStore } from '@/stores/liveStats'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  deployProfileKey,
  fetchModelCatalogDeployProfiles,
  type DeployProfileFilterOptions,
  type DeployProfileListRow,
  type ModelCatalogBuildStatus,
  type ModelCatalogLoadError,
} from '@/utils/modelCatalogDeployProfiles'

/** How often the list is read again while a catalog's rows are being built. */
export const DEPLOY_PROFILES_UPDATING_POLL_MILLISECONDS = 3000

export const useDeployProfilesStore = defineStore('deployProfiles', () => {
  const auth = useAuthStore()
  const liveStats = useLiveStatsStore()

  /** Every listed profile; null until the control plane answered the first read. */
  const rows = ref<DeployProfileListRow[] | null>(null)
  /** Every profile that could not be read, with its reason; from the last answer. */
  const errors = ref<ModelCatalogLoadError[]>([])
  /** Per listed catalog, whether its rows are current; null until the first answer. */
  const catalogs = ref<ModelCatalogBuildStatus[] | null>(null)
  /** What the list can be filtered by; null until the first answer. */
  const filterOptions = ref<DeployProfileFilterOptions | null>(null)
  /** Why the last read failed; null when it answered. Rows already shown stay. */
  const failure = ref<ApiFailure | null>(null)

  /** No answer yet and no failure: a page shows its spinner. */
  const loading = computed(() => rows.value === null && failure.value === null)

  const rowsByKey = computed(
    () =>
      new Map(
        (rows.value ?? []).map((row) => [deployProfileKey(row.model_catalog_id, row.deploy_profile_path), row]),
      ),
  )

  /** One profile's row, by its catalog and its path; null when the list holds none. */
  function rowOf(modelCatalogId: string, deployProfilePath: string): DeployProfileListRow | null {
    return rowsByKey.value.get(deployProfileKey(modelCatalogId, deployProfilePath)) ?? null
  }

  /** One catalog's status; null until the first answer, or when the list names none. */
  function catalogStatusOf(modelCatalogId: string): ModelCatalogBuildStatus | null {
    return catalogs.value?.find((status) => status.model_catalog_id === modelCatalogId) ?? null
  }

  const anyCatalogUpdating = computed(
    () => catalogs.value?.some((status) => status.status === 'updating') ?? false,
  )

  // A page asked for the list since the last sign-in.
  let started = false
  // A page asked for the list at all: a new sign-in reads it again.
  let wanted = false
  let inFlight: Promise<void> | null = null
  let readAgain = false
  // Bumped on sign-out, so an answer for the previous session is dropped.
  let session = 0
  let pollTimer: ReturnType<typeof setTimeout> | null = null
  let subscribedToCatalogChanges = false

  async function readOnce(): Promise<void> {
    const readSession = session
    try {
      const listed = await fetchModelCatalogDeployProfiles()
      if (readSession !== session) return
      rows.value = listed.deployProfiles
      errors.value = listed.errors
      catalogs.value = listed.catalogs
      filterOptions.value = listed.filterOptions
      failure.value = null
    } catch (error: unknown) {
      if (readSession !== session) return
      failure.value = apiFailureOf(error, 'The model catalog could not be loaded')
      console.error('The deploy profile list could not be read:', error)
    }
  }

  function stopPolling(): void {
    if (pollTimer !== null) clearTimeout(pollTimer)
    pollTimer = null
  }

  function schedulePoll(): void {
    stopPolling()
    if (!started || !anyCatalogUpdating.value) return
    pollTimer = setTimeout(() => {
      pollTimer = null
      void refresh()
    }, DEPLOY_PROFILES_UPDATING_POLL_MILLISECONDS)
  }

  /** Read the list again. A read already running is joined: one more read follows it,
   * so a change announced while it ran is never missed, and never two at once. */
  function refresh(): Promise<void> {
    if (inFlight !== null) {
      readAgain = true
      return inFlight
    }
    stopPolling()
    inFlight = (async () => {
      try {
        do {
          readAgain = false
          await readOnce()
        } while (readAgain)
      } finally {
        inFlight = null
        schedulePoll()
      }
    })()
    return inFlight
  }

  function subscribeToCatalogChanges(): void {
    if (subscribedToCatalogChanges || auth.isAuthenticated !== true) return
    liveStats.subscribe('model_catalog_inventory')
    subscribedToCatalogChanges = true
  }

  function unsubscribeFromCatalogChanges(): void {
    if (!subscribedToCatalogChanges) return
    liveStats.unsubscribe('model_catalog_inventory')
    subscribedToCatalogChanges = false
  }

  /** Read the list unless this sign-in already did. Every page calls it on setup. */
  function ensureLoaded(): void {
    wanted = true
    if (started) return
    started = true
    subscribeToCatalogChanges()
    void refresh()
  }

  function reset(): void {
    session += 1
    started = false
    stopPolling()
    unsubscribeFromCatalogChanges()
    readAgain = false
    rows.value = null
    errors.value = []
    catalogs.value = null
    filterOptions.value = null
    failure.value = null
  }

  // Every message on the catalogs' channel reads the list again in the background. The
  // control plane sends one after every finished build, also when a catalog is rebuilt
  // from the same revision (a new control plane version, a failed build retried), so no
  // field of the message tells whether the rows changed. A burst reads at most twice:
  // one read in flight and one after it (`refresh`).
  watch(
    () => liveStats.modelCatalogInventory,
    (inventory) => {
      if (inventory === null || inventory === undefined || !started) return
      void refresh()
    },
  )

  // Signing out drops the list; signing in again reads it again for the pages that
  // asked for it.
  watch(
    () => auth.isAuthenticated,
    (authenticated, before) => {
      if (before === true && authenticated !== true) reset()
      else if (authenticated === true && before !== true && wanted && !started) ensureLoaded()
    },
  )

  return {
    rows,
    errors,
    catalogs,
    filterOptions,
    failure,
    loading,
    anyCatalogUpdating,
    rowOf,
    catalogStatusOf,
    ensureLoaded,
    refresh,
  }
})

/** The shared deploy profile list, read on the first call of this sign-in. */
export function useDeployProfiles() {
  const store = useDeployProfilesStore()
  store.ensureLoaded()
  return store
}
