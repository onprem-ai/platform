/**
 * The catalog updates the Models page offers: whether any model catalog has a newer
 * revision, and the action that applies them.
 *
 * Every time the page opens it asks the control plane to check (check-all-updates,
 * without `force`): the control plane skips a catalog checked within the last two
 * minutes, so opening the page often never asks a catalog's source more than that. The
 * check runs in the background; the page never waits for it. Its answer, and every
 * later change on the model catalog channel, replaces the catalogs whole.
 *
 * "Check for updates" asks the same question on the operator's request, with `force`:
 * every source is asked, however recent its last check, and the answer is told in a
 * notice.
 *
 * Checking and applying change catalog state, so both need model-catalog:write. An
 * account without it is not sent to the control plane to be refused; the menu item
 * stays drawn and says why it is disabled.
 */

import { computed, onActivated, onDeactivated, onUnmounted, ref, watch } from 'vue'
import { toast } from 'vue-sonner'

import { useAuthStore } from '@/stores/auth'
import { useLiveStream } from '@/stores/liveStats'
import { apiFailureOf, showFailureToast, type ApiFailure } from '@/utils/error'
import {
  catalogLabel,
  checkAllModelCatalogUpdates,
  fetchModelCatalogUpdates,
  type ModelCatalogView,
} from '@/utils/modelCatalogSources'

export const MODEL_CATALOG_WRITE_PERMISSION = 'model-catalog:write'

export function useModelCatalogUpdates(onCatalogsUpdated: () => Promise<void> | void) {
  const auth = useAuthStore()
  const liveStats = useLiveStream('model_catalog_inventory')

  /** Every registered catalog; null until the control plane answered. */
  const catalogs = ref<ModelCatalogView[] | null>(null)
  const checking = ref(false)
  const checkFailure = ref<ApiFailure | null>(null)
  const applying = ref(false)
  /** When every enabled catalog was last checked, as the control plane answered it;
   * null until it answered, or when it named no such time. */
  const everyCatalogCheckedAt = ref<string | null>(null)
  // The clock "Checked 2 min ago" counts from; ticks while the page is shown.
  const now = ref(Date.now())
  let clock: ReturnType<typeof setInterval> | null = null

  const canChange = computed(() => auth.can(MODEL_CATALOG_WRITE_PERMISSION))

  watch(
    () => liveStats.modelCatalogInventory,
    (inventory) => {
      if (inventory !== null) catalogs.value = inventory.model_catalogs
    },
  )

  /** The catalogs that offer a newer revision the operator can apply. */
  const catalogsWithUpdate = computed(() =>
    (catalogs.value ?? []).filter((catalog) => catalog.enabled && catalog.update_available),
  )

  /** Ask the control plane to check. A forced check asks every source, however recent
   * its last check. Answers whether the control plane answered, and the failure when
   * it did not. */
  async function checkForUpdates(
    options: { force?: boolean } = {},
  ): Promise<{ answered: true } | { answered: false; error: unknown }> {
    if (!canChange.value || checking.value) {
      return { answered: false, error: new Error('A check is already running') }
    }
    checking.value = true
    try {
      const result = options.force
        ? await checkAllModelCatalogUpdates({ force: true })
        : await checkAllModelCatalogUpdates()
      catalogs.value = result.model_catalogs
      everyCatalogCheckedAt.value = result.every_catalog_checked_at
      now.value = Date.now()
      checkFailure.value = null
      return { answered: true }
    } catch (error) {
      checkFailure.value = apiFailureOf(error, 'The model catalogs could not be checked for updates')
      return { answered: false, error }
    } finally {
      checking.value = false
    }
  }

  /** Why "Check for updates" is disabled, or null when it can run. */
  const checkUnavailableReason = computed<string | null>(() => {
    if (!canChange.value) {
      return 'Checking the model catalogs for updates needs the model-catalog:write permission; ask an administrator'
    }
    if (checking.value) return 'The model catalogs are being checked'
    if (applying.value) return 'The catalogs are being updated'
    return null
  })

  /** "Check for updates": the operator asked, so every source is asked, and the answer
   * is told in a notice. */
  async function checkNow(): Promise<void> {
    if (checkUnavailableReason.value !== null) return
    const outcome = await checkForUpdates({ force: true })
    if (!outcome.answered) {
      showFailureToast(
        'The model catalogs could not be checked for updates',
        outcome.error,
        'The model catalogs could not be checked for updates',
      )
      return
    }
    const count = catalogsWithUpdate.value.length
    if (count === 0) toast.success('Every model catalog is up to date')
    else toast.success(count === 1 ? '1 model catalog has an update' : `${count} model catalogs have an update`)
  }

  /** Why "Update catalogs" is disabled, or null when it can run. */
  const applyUnavailableReason = computed<string | null>(() => {
    if (!canChange.value) {
      return 'Updating the model catalogs needs the model-catalog:write permission; ask an administrator'
    }
    if (applying.value) return 'The catalogs are being updated'
    if (checkFailure.value !== null) return checkFailure.value.message
    if (catalogs.value === null) return null
    if (catalogsWithUpdate.value.length === 0) return 'Every model catalog is up to date'
    return null
  })

  /** "Checked 2 min ago": when every catalog was last checked, or null without that
   * time. Counted from the control plane's own timestamp. */
  const checkedAgo = computed<string | null>(() => {
    if (everyCatalogCheckedAt.value === null) return null
    return `Checked ${formatAgo(now.value - Date.parse(everyCatalogCheckedAt.value))}`
  })

  async function applyUpdates(): Promise<void> {
    const pending = catalogsWithUpdate.value
    if (pending.length === 0 || applying.value) return
    applying.value = true
    try {
      // Each catalog is updated on its own request, so one that fails neither stops
      // nor hides the others; every failure gets its own notice with its reason.
      const results = await Promise.allSettled(
        pending.map((catalog) => fetchModelCatalogUpdates(catalog.model_catalog_id)),
      )
      results.forEach((result, index) => {
        if (result.status === 'rejected') {
          showFailureToast(
            `Catalog ${catalogLabel(pending[index]!)} could not be updated`,
            result.reason,
            'The catalog could not be updated',
          )
        }
      })
      const updatedCount = results.filter((result) => result.status === 'fulfilled').length
      if (updatedCount > 0) {
        toast.success(
          updatedCount === 1 ? 'Updated 1 model catalog' : `Updated ${updatedCount} model catalogs`,
        )
      }
      await checkForUpdates()
      await onCatalogsUpdated()
    } finally {
      applying.value = false
    }
  }

  // The Models page is kept alive: it activates on its first mount and on every return.
  onActivated(() => {
    void checkForUpdates()
    if (clock === null) {
      clock = setInterval(() => {
        now.value = Date.now()
      }, 30_000)
    }
  })
  const stopClock = (): void => {
    if (clock !== null) clearInterval(clock)
    clock = null
  }
  onDeactivated(stopClock)
  onUnmounted(stopClock)

  return {
    catalogs,
    catalogsWithUpdate,
    checking,
    checkFailure,
    applying,
    canChange,
    applyUnavailableReason,
    checkUnavailableReason,
    checkedAgo,
    applyUpdates,
    checkNow,
  }
}

/** How long ago, in the words of the menu's hint: "just now", "5 min ago", "2 h ago",
 * "3 days ago". */
export function formatAgo(elapsedMilliseconds: number): string {
  const minutes = Math.floor(Math.max(0, elapsedMilliseconds) / 60_000)
  if (minutes < 1) return 'just now'
  if (minutes < 60) return `${minutes} min ago`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `${hours} h ago`
  const days = Math.floor(hours / 24)
  return days === 1 ? '1 day ago' : `${days} days ago`
}
