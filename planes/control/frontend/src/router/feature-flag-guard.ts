import type { NavigationGuard } from 'vue-router'
import { useControlPlaneFacts, type FeatureFlagName } from '@/composables/useControlPlaneFacts'
import { RouteNames } from '@/router/route-names'

declare module 'vue-router' {
  interface RouteMeta {
    /** The feature flag a page belongs to; the page opens only when the control plane
     * says the flag is on (control_plane/feature_flags.py). */
    featureFlag?: FeatureFlagName
  }
}

/** A page behind a feature flag the control plane has off is not reachable by its
 * URL either: the browser goes to the home page instead of a page the menu hides. */
export const featureFlagGuard: NavigationGuard = async (to) => {
  const flag = to.meta.featureFlag
  if (flag === undefined) return true
  const facts = useControlPlaneFacts()
  await facts.ready()
  return facts.featureEnabled(flag) ? true : { name: RouteNames.Home }
}
