import { ref, type Ref } from 'vue'
import axios from 'axios'
import { formatApiErrorWithReport } from '@/utils/error'

const API_BASE = '/api/v1/usage'

export interface TokenSegment {
  /** Every request, the refused ones included. */
  total_requests: number
  /** Over the moments with a request in flight; null without one, and for one model or key. */
  median_requests_in_flight_while_busy: number | null
  input_tokens: number
  output_tokens: number
  /** Over the whole segment, idle time included. */
  average_input_tokens_per_second: number
  average_output_tokens_per_second: number
  /** The segment's busiest minute. */
  maximum_input_tokens_per_second: number
  maximum_output_tokens_per_second: number
}

export interface TokenDayData {
  date: string
  start_segment: number
  segments: TokenSegment[]
}

export interface RoutingModelTokenSeries {
  routing_model_id: string
  days: TokenDayData[]
}

export interface AggregateTokenSeries {
  days: TokenDayData[]
}

export interface ApiGatewayKeyTokenSeries {
  api_gateway_key_name: string
  days: TokenDayData[]
}

export interface TokenUsageResponse {
  by_model: RoutingModelTokenSeries[]
  by_api_gateway_key_name: ApiGatewayKeyTokenSeries[]
  by_type: AggregateTokenSeries
  segment_minutes: number
  timezone: string
}

export interface PassthroughRequestSegment {
  /** The answered requests. */
  answered_requests: number
  /** Every request, the refused ones included. */
  total_requests: number
  median_requests_in_flight_while_busy: number | null
}

export interface PassthroughRequestDayData {
  date: string
  start_segment: number
  segments: PassthroughRequestSegment[]
}

export interface RoutingModelPassthroughRequestSeries {
  routing_model_id: string
  days: PassthroughRequestDayData[]
  status_2xx: number
  status_4xx: number
  status_5xx: number
}

export interface ApiGatewayKeyPassthroughRequestSeries {
  api_gateway_key_name: string
  days: PassthroughRequestDayData[]
  status_2xx: number
  status_4xx: number
  status_5xx: number
}

export interface AggregatePassthroughRequestSeries {
  days: PassthroughRequestDayData[]
  status_2xx: number
  status_4xx: number
  status_5xx: number
}

export interface PassthroughRequestUsageResponse {
  by_routing_model_id: RoutingModelPassthroughRequestSeries[]
  by_api_gateway_key_name: ApiGatewayKeyPassthroughRequestSeries[]
  by_status: AggregatePassthroughRequestSeries
  segment_minutes: number
  timezone: string
}

export interface GpuPowerSegment {
  watt_hours: number
  /** Null when no inference node reported its draw in the segment. */
  average_watts: number | null
  maximum_watts: number | null
  /** Of `gpu_power_limit_watts`; null without it. */
  average_percent_of_power_limit: number | null
  maximum_percent_of_power_limit: number | null
}

export interface GpuPowerDayData {
  date: string
  start_segment: number
  segments: GpuPowerSegment[]
}

export interface GpuPowerUsageResponse {
  days: GpuPowerDayData[]
  gpu_power_limit_watts: number | null
  segment_minutes: number
  timezone: string
}

export interface KvCacheSegment {
  /** null: no engine's KV cache was read in this segment. */
  utilization: number | null
}

export interface KvCacheDayData {
  date: string
  start_segment: number
  segments: KvCacheSegment[]
}

export interface RoutingModelKvCacheSeries {
  routing_model_id: string
  days: KvCacheDayData[]
}

export interface KvCacheUtilizationResponse {
  days: KvCacheDayData[]
  by_model: RoutingModelKvCacheSeries[]
  segment_minutes: number
  timezone: string
}

export interface PrefixCacheFigures {
  prompt_tokens: number
  cached_prompt_tokens: number
  /** 0 to 1; null when the window has no prompt. */
  hit_rate: number | null
}

export interface RoutingModelPrefixCacheFigures extends PrefixCacheFigures {
  routing_model_id: string
  by_replica: (PrefixCacheFigures & { inference_service_replica_id: string })[]
}

export interface PrefixCacheHitRateResponse {
  by_model: RoutingModelPrefixCacheFigures[]
}

export interface UnsuccessfulRequestsSegment {
  /** All requests of the segment, the successful ones included. */
  total_requests: number
  unsuccessful_requests: number
  /** Null when the segment has no requests. */
  unsuccessful_percent: number | null
  unsuccessful_requests_by_reason: Record<string, number>
}

export interface UnsuccessfulRequestsDayData {
  date: string
  start_segment: number
  segments: UnsuccessfulRequestsSegment[]
}

export interface UnsuccessfulRequestsSeries {
  total_requests: number
  unsuccessful_requests: number
  unsuccessful_percent: number | null
  /** The most frequent reason first. */
  unsuccessful_requests_by_reason: { reason: string; total: number }[]
  days: UnsuccessfulRequestsDayData[]
}

export interface TrafficFamilyUnsuccessfulRequests {
  total: UnsuccessfulRequestsSeries
  by_routing_model_id: (UnsuccessfulRequestsSeries & { routing_model_id: string })[]
  by_api_gateway_key_name: (UnsuccessfulRequestsSeries & { api_gateway_key_name: string })[]
}

export interface UnsuccessfulRequestsTimelineResponse {
  llm: TrafficFamilyUnsuccessfulRequests
  passthrough: TrafficFamilyUnsuccessfulRequests
  segment_minutes: number
  timezone: string
}

export function useMonitoring() {
  const tokenUsage: Ref<TokenUsageResponse | null> = ref(null)
  const loading = ref(false)
  const error: Ref<string | null> = ref(null)

  const fetchTokenUsage = async (days: number = 3): Promise<void> => {
    loading.value = true
    error.value = null
    try {
      const response = await axios.get<TokenUsageResponse>(
        `${API_BASE}/gateway/token-usage`,
        { params: { days } },
      )
      tokenUsage.value = response.data
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch token usage:', err)
    } finally {
      loading.value = false
    }
  }

  // Kept as a separate loading/error pair from the token-usage fetch above so
  // a passthrough-request-usage failure never clobbers (or is clobbered by) the
  // token-usage card's own error state -- the two cards fail independently.
  const passthroughRequestUsage: Ref<PassthroughRequestUsageResponse | null> = ref(null)
  const passthroughRequestUsageLoading = ref(false)
  const passthroughRequestUsageError: Ref<string | null> = ref(null)

  const fetchPassthroughRequestUsage = async (days: number = 3): Promise<void> => {
    passthroughRequestUsageLoading.value = true
    passthroughRequestUsageError.value = null
    try {
      const response = await axios.get<PassthroughRequestUsageResponse>(
        `${API_BASE}/gateway/passthrough-request-usage`,
        { params: { days } },
      )
      passthroughRequestUsage.value = response.data
    } catch (err: unknown) {
      passthroughRequestUsageError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch passthrough request usage:', err)
    } finally {
      passthroughRequestUsageLoading.value = false
    }
  }

  // GPU power usage (Watt-hours per bucket, summed across the inference plane). Own
  // error ref so a GPU-power fetch failure never clobbers other usage rows'
  // error banners.
  const gpuPowerUsage: Ref<GpuPowerUsageResponse | null> = ref(null)
  const gpuPowerUsageError: Ref<string | null> = ref(null)

  const fetchGpuPowerUsage = async (days: number = 3): Promise<void> => {
    gpuPowerUsageError.value = null
    try {
      const response = await axios.get<GpuPowerUsageResponse>(
        `${API_BASE}/gpu/power-usage`,
        { params: { days } },
      )
      gpuPowerUsage.value = response.data
    } catch (err: unknown) {
      gpuPowerUsageError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch GPU power usage:', err)
    }
  }

  // Unsuccessful requests timeline (per segment, by reason). Same independent
  // error convention as passthrough-request-usage above: a failure here must not
  // clobber the token-usage card's error state.
  const unsuccessfulRequestsTimeline: Ref<UnsuccessfulRequestsTimelineResponse | null> = ref(null)
  const unsuccessfulRequestsTimelineError: Ref<string | null> = ref(null)

  const fetchUnsuccessfulRequestsTimeline = async (days: number = 3): Promise<void> => {
    unsuccessfulRequestsTimelineError.value = null
    try {
      const response = await axios.get<UnsuccessfulRequestsTimelineResponse>(
        `${API_BASE}/gateway/unsuccessful-requests-timeline`,
        { params: { days, include_segments: true } },
      )
      unsuccessfulRequestsTimeline.value = response.data
    } catch (err: unknown) {
      unsuccessfulRequestsTimelineError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch unsuccessful requests timeline:', err)
    }
  }

  // KV cache utilization (per-segment, aggregate + per-model). The readings are
  // the API gateway's own polls of each replica's engine; a model absent from
  // the answer is a model whose caches are unknown, never empty.
  const kvCacheUtilization: Ref<KvCacheUtilizationResponse | null> = ref(null)
  const kvCacheUtilizationError: Ref<string | null> = ref(null)

  const fetchKvCacheUtilization = async (days: number = 3): Promise<void> => {
    kvCacheUtilizationError.value = null
    try {
      const response = await axios.get<KvCacheUtilizationResponse>(
        `${API_BASE}/gateway/kv-cache-utilization`,
        { params: { days } },
      )
      kvCacheUtilization.value = response.data
    } catch (err: unknown) {
      kvCacheUtilizationError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch KV cache utilization:', err)
    }
  }

  // Prefix cache hit rate per model and replica, from the engines' own counters. A
  // model absent from the answer has an engine that states none: unknown, never 0 %.
  const prefixCacheHitRate: Ref<PrefixCacheHitRateResponse | null> = ref(null)
  const prefixCacheHitRateError: Ref<string | null> = ref(null)

  const fetchPrefixCacheHitRate = async (days: number = 3): Promise<void> => {
    prefixCacheHitRateError.value = null
    try {
      const response = await axios.get<PrefixCacheHitRateResponse>(
        `${API_BASE}/prefix-cache-hit-rate`,
        { params: { days } },
      )
      prefixCacheHitRate.value = response.data
    } catch (err: unknown) {
      prefixCacheHitRateError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch the prefix cache hit rate:', err)
    }
  }

  return {
    prefixCacheHitRate,
    prefixCacheHitRateError,
    fetchPrefixCacheHitRate,
    tokenUsage,
    loading,
    error,
    fetchTokenUsage,
    passthroughRequestUsage,
    passthroughRequestUsageLoading,
    passthroughRequestUsageError,
    fetchPassthroughRequestUsage,
    gpuPowerUsage,
    gpuPowerUsageError,
    fetchGpuPowerUsage,
    unsuccessfulRequestsTimeline,
    unsuccessfulRequestsTimelineError,
    fetchUnsuccessfulRequestsTimeline,
    kvCacheUtilization,
    kvCacheUtilizationError,
    fetchKvCacheUtilization,
  }
}
