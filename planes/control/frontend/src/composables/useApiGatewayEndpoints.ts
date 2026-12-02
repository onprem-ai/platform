/**
 * The one frontend view of the API gateway's client-facing endpoints.
 *
 * Four pages once each carried their own copy of the `/api/gateway/endpoints`
 * fetch and their own local spelling of its response. This composable is the
 * single reader now: it fetches once per browser page load (all pages share
 * the result), and it shows the LAN URL the way the mode says -- the
 * operator's stored statement in 'manual' mode; in 'automatic' mode the URL the
 * control plane detected from this machine's network address, once it
 * checked that the API gateway answers, or its reason why there is none. The
 * browser checks nothing itself: a browser that does not trust the inference
 * port's certificate could not, and the detection must work on every computer.
 */

import { computed, ref, type ComputedRef, type Ref } from 'vue'
import axios from 'axios'

import { formatApiErrorWithReport } from '@/utils/error'

export type ApiGatewayLanBaseUrlMode = 'automatic' | 'manual'

/** 'automatic' mode's verdict, as the control plane answered it. */
export type ApiGatewayLanUrlDetection =
  | { status: 'detected'; base_url: string }
  | { status: 'unavailable'; reason: string }

/** The response of GET /api/gateway/endpoints, field names exactly as sent. */
export interface ApiGatewayEndpoints {
  /** The operator's manual statement; null in automatic mode. */
  api_gateway_lan_base_url: string | null
  api_gateway_lan_base_url_mode: ApiGatewayLanBaseUrlMode
  api_gateway_public_base_url: string | null
  /** 'automatic' mode's LAN URL: the inference API on this machine's network
   * address, once the API gateway answered the control plane; null otherwise. */
  api_gateway_lan_base_url_detected: string | null
  /** Why 'automatic' mode detected none, in operator terms; null when it did. */
  api_gateway_lan_base_url_detection_unavailable_reason: string | null
}

export function isApiGatewayEndpoints(value: unknown): value is ApiGatewayEndpoints {
  if (typeof value !== 'object' || value === null) return false
  const endpoints = value as Partial<ApiGatewayEndpoints>
  return (
    (endpoints.api_gateway_lan_base_url === null
      || typeof endpoints.api_gateway_lan_base_url === 'string')
    && (endpoints.api_gateway_lan_base_url_mode === 'automatic'
      || endpoints.api_gateway_lan_base_url_mode === 'manual')
    && (endpoints.api_gateway_public_base_url === null
      || typeof endpoints.api_gateway_public_base_url === 'string')
    && (endpoints.api_gateway_lan_base_url_detected === null
      || typeof endpoints.api_gateway_lan_base_url_detected === 'string')
    && (endpoints.api_gateway_lan_base_url_detection_unavailable_reason === null
      || typeof endpoints.api_gateway_lan_base_url_detection_unavailable_reason === 'string')
  )
}

// Shared module state: one endpoints fetch and one detection verdict per
// browser page load, no matter how many pages mount this composable.
const endpoints: Ref<ApiGatewayEndpoints | null> = ref(null)
const lanUrlDetection: Ref<ApiGatewayLanUrlDetection | null> = ref(null)
const loading = ref(false)
const error: Ref<string | null> = ref(null)
let inFlight: Promise<void> | null = null
let loadedForThisPageLoad = false

/** 'automatic' mode's verdict from the response; the control plane always says why
 * when it detected nothing. */
function detectionOf(response: ApiGatewayEndpoints): ApiGatewayLanUrlDetection {
  if (response.api_gateway_lan_base_url_detected !== null) {
    return { status: 'detected', base_url: response.api_gateway_lan_base_url_detected }
  }
  return {
    status: 'unavailable',
    reason:
      response.api_gateway_lan_base_url_detection_unavailable_reason
      ?? 'The control plane detected no LAN URL and gave no reason. Reload this page, or '
        + "clear 'Detect the LAN URL automatically' and enter the LAN URL manually.",
  }
}

async function load(force: boolean): Promise<void> {
  if (!force && (loadedForThisPageLoad || inFlight !== null)) {
    return inFlight ?? Promise.resolve()
  }
  loading.value = true
  inFlight = (async () => {
    error.value = null
    try {
      const response = await axios.get<unknown>('/api/gateway/endpoints')
      if (!isApiGatewayEndpoints(response.data)) {
        throw new TypeError('The API gateway endpoints response is invalid')
      }
      endpoints.value = response.data
      lanUrlDetection.value =
        response.data.api_gateway_lan_base_url_mode === 'automatic'
          ? detectionOf(response.data)
          : null
      loadedForThisPageLoad = true
    } catch (err: unknown) {
      // Prefix the context so the message names what the system was doing even
      // when the underlying error carries only its own detail.
      error.value = `Failed to load the API gateway endpoints: ${formatApiErrorWithReport(err)}`
    } finally {
      loading.value = false
      inFlight = null
    }
  })()
  return inFlight
}

/** The effective LAN base URL: the manual statement, or the detected one. */
const lanBaseUrl: ComputedRef<string | null> = computed(() => {
  const value = endpoints.value
  if (value === null) return null
  if (value.api_gateway_lan_base_url_mode === 'manual') {
    return value.api_gateway_lan_base_url
  }
  const detection = lanUrlDetection.value
  return detection !== null && detection.status === 'detected'
    ? detection.base_url
    : null
})

const publicBaseUrl: ComputedRef<string | null> = computed(
  () => endpoints.value?.api_gateway_public_base_url ?? null,
)

const lanBaseUrlMode: ComputedRef<ApiGatewayLanBaseUrlMode | null> = computed(
  () => endpoints.value?.api_gateway_lan_base_url_mode ?? null,
)

export function useApiGatewayEndpoints() {
  /** Load once per browser page load; concurrent callers share one request. */
  const refresh = (): Promise<void> => load(false)
  /** Load again, after the Configuration page saved a mode or URL change. */
  const reload = (): Promise<void> => load(true)

  return {
    /** The raw response as sent, for pages that need the mode or port itself. */
    endpoints,
    lanBaseUrl,
    publicBaseUrl,
    lanBaseUrlMode,
    /** Detection's own verdict: the reason is operator-facing and actionable. */
    lanUrlDetection,
    loading,
    error,
    refresh,
    reload,
  }
}

/** Test seam: the shared state is real module state and must reset between tests. */
export function resetApiGatewayEndpointsForTests(): void {
  endpoints.value = null
  lanUrlDetection.value = null
  loading.value = false
  error.value = null
  inFlight = null
  loadedForThisPageLoad = false
}
