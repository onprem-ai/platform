import type { NavigationGuard, RouteLocationNormalized } from 'vue-router'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import { loadPage } from '@/utils/loadPage'

function pageOf(route: RouteLocationNormalized): unknown {
  return route.meta.pageKey ?? route.name
}

/** After a control plane update this browser tab still holds the previous release's UI,
 * whose files the control plane no longer serves. The next page a person opens is
 * therefore loaded from the control plane, which brings the new UI. Not sooner: a page
 * somebody works on is never reloaded under what they typed. The Updates page reloads by
 * itself when the update ends (ControlPlaneSoftwareUpdateCard). */
export const newReleaseGuard: NavigationGuard = (to, from) => {
  if (!useControlPlaneFacts().newReleaseRuns.value || pageOf(to) === pageOf(from)) return true
  loadPage(to.fullPath)
  return false
}
