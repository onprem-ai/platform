/**
 * The one frontend view of the URLs API clients reach the inference API at.
 *
 * It fetches once per browser page load; every page shares the result. Each
 * control-plane machine answers with the URL on the address an administrator chose
 * (API_ADDRESS in its config file) and the URLs on the network addresses it detected.
 * The control plane also names the one URL to put into an example, so every page and
 * the code examples show the same one. The browser derives and checks nothing.
 */

import { computed, ref, type ComputedRef, type Ref } from 'vue'
import axios from 'axios'

import { formatApiErrorWithReport } from '@/utils/error'

/** One control-plane machine's URLs, field names exactly as sent. */
export interface ControlPlaneMachineApiUrls {
  control_plane_node_id: string
  hostname: string
  /** On the machine's API_ADDRESS; null when none is set. */
  api_url: string | null
  /** On the machine's detected network addresses, the default route's first. */
  lan_api_urls: string[]
  /** Why none was detected, in operator terms; null when there are some. */
  lan_api_urls_unavailable_reason: string | null
  /** The same API without encryption; empty while plain HTTP is off on the machine. */
  plain_http_api_urls: string[]
}

/** The name of the plain HTTP addresses wherever they are shown: it says the risk. */
export const PLAIN_HTTP_ADDRESSES_LABEL = 'Plain HTTP (not encrypted)'

/** Why a machine shows no plain HTTP address. */
export const NO_PLAIN_HTTP_REASON =
  'Plain HTTP is off on this machine. It is for API clients that cannot use HTTPS: API keys, prompts and answers cross the network without encryption. An administrator switches it on under Configuration → Network → Network settings.'

/** Why a machine shows no API address. */
export const NO_API_ADDRESS_REASON =
  'No API address is set on this machine: API clients use its LAN addresses. An administrator sets one under Configuration → Network → Network settings.'

/** What an example shows in place of the URL while there is none: visibly not an
 * address, never a guessed one. */
export const API_URL_PLACEHOLDER = 'https://<API_ADDRESS>'

/** The response of GET /api/gateway/endpoints, field names exactly as sent. */
export interface ApiGatewayEndpoints {
  /** Every control-plane machine, by hostname. */
  control_plane_machines: ControlPlaneMachineApiUrls[]
  /** The URL for an example or a client's settings; null when there is none. */
  api_url_for_examples: string | null
  /** Why requests to these URLs fail now; null while the API gateway runs. */
  api_gateway_not_running_reason: string | null
}

/** One URL a person can choose: which address it is on, and the URL. */
export interface ApiUrlChoice {
  label: string
  url: string
}

function isTextOrNull(value: unknown): boolean {
  return value === null || typeof value === 'string'
}

function isMachineApiUrls(value: unknown): value is ControlPlaneMachineApiUrls {
  if (typeof value !== 'object' || value === null) return false
  const machine = value as Partial<ControlPlaneMachineApiUrls>
  return (
    typeof machine.control_plane_node_id === 'string'
    && typeof machine.hostname === 'string'
    && isTextOrNull(machine.api_url)
    && Array.isArray(machine.lan_api_urls)
    && machine.lan_api_urls.every((url) => typeof url === 'string')
    && isTextOrNull(machine.lan_api_urls_unavailable_reason)
    && Array.isArray(machine.plain_http_api_urls)
    && machine.plain_http_api_urls.every((url) => typeof url === 'string')
  )
}

export function isApiGatewayEndpoints(value: unknown): value is ApiGatewayEndpoints {
  if (typeof value !== 'object' || value === null) return false
  const endpoints = value as Partial<ApiGatewayEndpoints>
  return (
    Array.isArray(endpoints.control_plane_machines)
    && endpoints.control_plane_machines.every(isMachineApiUrls)
    && isTextOrNull(endpoints.api_url_for_examples)
    && isTextOrNull(endpoints.api_gateway_not_running_reason)
  )
}

// Shared module state: one fetch per browser page load, no matter how many pages
// mount this composable.
const endpoints: Ref<ApiGatewayEndpoints | null> = ref(null)
const loading = ref(false)
const error: Ref<string | null> = ref(null)
let inFlight: Promise<void> | null = null

/** Load once per browser page load; concurrent callers share one request. */
function refresh(): Promise<void> {
  return endpoints.value !== null && inFlight === null ? Promise.resolve() : load()
}

function load(): Promise<void> {
  if (inFlight !== null) return inFlight
  loading.value = true
  inFlight = (async () => {
    error.value = null
    try {
      const response = await axios.get<unknown>('/api/gateway/endpoints')
      if (!isApiGatewayEndpoints(response.data)) {
        throw new TypeError('The API gateway endpoints response is invalid')
      }
      endpoints.value = response.data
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

/** Ask again after a machine's addresses or ports changed. The last answer stays until the
 * new one is there. */
async function reload(): Promise<void> {
  await inFlight
  await load()
}

/** Every machine's URLs; null until the control plane answered. */
const machines: ComputedRef<ControlPlaneMachineApiUrls[] | null> = computed(
  () => endpoints.value?.control_plane_machines ?? null,
)

const apiUrlForExamples: ComputedRef<string | null> = computed(
  () => endpoints.value?.api_url_for_examples ?? null,
)

/** Every HTTPS URL once, the one for examples first. With several machines the label names
 * the machine; a name that several machines share is one choice. */
const apiUrlChoices: ComputedRef<ApiUrlChoice[]> = computed(() => {
  const answered = machines.value ?? []
  const labels = new Map<string, string>()
  const add = (url: string, label: string): void => {
    if (!labels.has(url)) labels.set(url, label)
  }
  for (const machine of answered) {
    const ofMachine = answered.length > 1 ? ` of ${machine.hostname}` : ''
    if (machine.api_url !== null) add(machine.api_url, `API address${ofMachine}`)
    for (const url of machine.lan_api_urls) add(url, `LAN address${ofMachine}`)
  }
  const choices = [...labels].map(([url, label]) => ({ label, url }))
  return [
    ...choices.filter((choice) => choice.url === apiUrlForExamples.value),
    ...choices.filter((choice) => choice.url !== apiUrlForExamples.value),
  ]
})

/** Why there is no URL at all, the control plane's own reasons; null when there is
 * one, and until the control plane answered. */
const noApiUrlReason: ComputedRef<string | null> = computed(() => {
  if (machines.value === null || apiUrlForExamples.value !== null) return null
  const reasons = machines.value.flatMap(
    (machine) => machine.lan_api_urls_unavailable_reason ?? [],
  )
  return reasons.length > 0 ? reasons.join(' ') : 'No control-plane machine has registered yet.'
})

export function useApiGatewayEndpoints() {
  return {
    machines,
    apiUrlForExamples,
    apiUrlChoices,
    noApiUrlReason,
    /** The raw response as sent. */
    endpoints,
    loading,
    error,
    refresh,
    reload,
  }
}

/** Test seam: the shared state is real module state and must reset between tests. */
export function resetApiGatewayEndpointsForTests(): void {
  endpoints.value = null
  loading.value = false
  error.value = null
  inFlight = null
}
