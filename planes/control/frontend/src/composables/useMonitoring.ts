import { ref, type Ref } from 'vue'
import axios from 'axios'
import { formatApiErrorWithReport } from '@/utils/error'

const API_BASE = '/api/v1/usage'

export interface TokenSegment {
  input_tokens: number
  output_tokens: number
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
  request_count: number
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
}

export interface GpuPowerDayData {
  date: string
  start_segment: number
  segments: GpuPowerSegment[]
}

export interface GpuPowerUsageResponse {
  days: GpuPowerDayData[]
  segment_minutes: number
  timezone: string
}

export interface KvCacheSegment {
  utilization: number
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

export interface RejectionSegment {
  gate_rejections: number
  deadline_rejections: number
  kv_guard_rejections: number
  total_requests: number
}

export interface RejectionDayData {
  date: string
  start_segment: number
  segments: RejectionSegment[]
}

export interface RoutingModelRejectionSeries {
  routing_model_id: string
  days: RejectionDayData[]
  gate_total: number
  deadline_total: number
  kv_guard_total: number
}

export interface ApiGatewayKeyRejectionSeries {
  api_gateway_key_name: string
  days: RejectionDayData[]
  gate_total: number
  deadline_total: number
  kv_guard_total: number
}

// No deadline_total: the first-token deadline exists only in the translated-Messages
// path, so the non-/v1 ingresses structurally never record one.
export interface RoutingModelPassthroughRejectionSeries {
  routing_model_id: string
  days: RejectionDayData[]
  gate_total: number
  kv_guard_total: number
}

export interface AggregateRejectionSeries {
  days: RejectionDayData[]
  gate_total: number
  deadline_total: number
  kv_guard_total: number
}

export interface RejectionsTimelineResponse {
  /** Every refusal in the window by its reason, the most refused first. */
  rejections_by_reason: { reason: string; total: number }[]
  by_model: RoutingModelRejectionSeries[]
  by_api_gateway_key_name: ApiGatewayKeyRejectionSeries[]
  by_routing_model_id: RoutingModelPassthroughRejectionSeries[]
  passthrough_by_api_gateway_key_name: ApiGatewayKeyRejectionSeries[]
  llm_total: AggregateRejectionSeries
  passthrough_total: AggregateRejectionSeries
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

  // Rejections timeline (per-segment gate/deadline bars). Same independent
  // error convention as passthrough-request-usage above: a failure here must not
  // clobber the token-usage card's error state.
  const rejectionsTimeline: Ref<RejectionsTimelineResponse | null> = ref(null)
  const rejectionsTimelineError: Ref<string | null> = ref(null)

  const fetchRejectionsTimeline = async (days: number = 3): Promise<void> => {
    rejectionsTimelineError.value = null
    try {
      const response = await axios.get<RejectionsTimelineResponse>(
        `${API_BASE}/gateway/rejections-timeline`,
        { params: { days, include_segments: true } },
      )
      rejectionsTimeline.value = response.data
    } catch (err: unknown) {
      rejectionsTimelineError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch rejections timeline:', err)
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
    rejectionsTimeline,
    rejectionsTimelineError,
    fetchRejectionsTimeline,
    kvCacheUtilization,
    kvCacheUtilizationError,
    fetchKvCacheUtilization,
  }
}
