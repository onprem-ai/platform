/**
 * What the control plane says about itself (`GET /api/version`), read once per page
 * load, and again when the live connection comes back, and shared: its version, whether it runs from a development checkout, and which
 * flagged features it offers. The header and footer version, and every place that
 * shows or hides a flagged feature, read this one answer.
 *
 * Feature flags are the control plane's decision (control_plane/feature_flags.py): a
 * flag is on or off in `features`, and the page only follows it. A feature that has
 * no flag is always on; a flagged feature is off until the control plane said it is
 * on, so a development-only feature never flashes on an installed control plane.
 */
import { computed, ref } from 'vue'
import axios from 'axios'
import type { ControlPlaneVersionResponse } from '@/types'
import { formatApiErrorWithReport } from '@/utils/error'

/** The flagged features the page shows or hides, by their name in `features`. */
export type FeatureFlagName = 'devops_agent' | 'locations'

const answer = ref<ControlPlaneVersionResponse | null>(null)
const failureDetail = ref<string | null>(null)
let inFlight: Promise<void> | null = null
/** The first version this page load was told: the release its UI came from. */
const loadedVersion = ref<string | null>(null)

function take(data: ControlPlaneVersionResponse): void {
  answer.value = data
  failureDetail.value = null
  loadedVersion.value ??= data.control_plane_version || null
}

async function load(): Promise<void> {
  try {
    const response = await axios.get<ControlPlaneVersionResponse>('/api/version')
    take(response.data)
  } catch (error) {
    answer.value = null
    failureDetail.value = formatApiErrorWithReport(error, 'the control plane did not answer')
  }
}

/** Reads the answer again after the live connection came back: an update restarts the
 * control plane, so another release may answer now. The last answer stays when this read
 * fails; the next reconnect asks again. */
async function readAgain(): Promise<void> {
  try {
    take((await axios.get<ControlPlaneVersionResponse>('/api/version')).data)
  } catch (error) {
    console.warn(`The control plane version could not be read again: ${formatApiErrorWithReport(error, 'the control plane did not answer')}`)
  }
}

export function useControlPlaneFacts() {
  if (inFlight === null) inFlight = load()

  /** Whether a flagged feature is on; off until the control plane answered. */
  function featureEnabled(name: FeatureFlagName): boolean {
    return answer.value?.features?.[name] === true
  }

  return {
    /** The version the control plane reported; null until it answered or when it
     * could not be reached. */
    reportedVersion: computed(() => answer.value?.control_plane_version || null),
    developmentCheckout: computed(() => answer.value?.development_checkout === true),
    /** True once the control plane runs another release than the one this page's UI was
     * loaded from. */
    newReleaseRuns: computed(() => {
      const version = answer.value?.control_plane_version || null
      return version !== null && loadedVersion.value !== null && version !== loadedVersion.value
    }),
    readAgain,
    failureDetail,
    featureEnabled,
    /** Resolves once the control plane answered (or failed to). */
    ready: () => inFlight ?? Promise.resolve(),
    /** Reads the answer again: after a beta feature was switched, so the menu and the
     * pages follow at once. The previous answer stays shown until the new one arrives. */
    reload: async (): Promise<void> => {
      inFlight = load()
      await inFlight
    },
  }
}

/** Test seam: the shared state is module state and must reset between tests. */
export function resetControlPlaneFactsForTests(): void {
  answer.value = null
  failureDetail.value = null
  loadedVersion.value = null
  inFlight = null
}
