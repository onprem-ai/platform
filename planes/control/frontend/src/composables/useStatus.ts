import { ref, type Ref } from 'vue'
import axios from 'axios'
import { formatApiErrorWithReport } from '@/utils/error'

const API_BASE = '/api/v1/service-uptime'

export type UptimeStatus =
  | 'operational'
  | 'disrupted'
  | 'outage'
  | 'deploying'
  | 'saturated'
  | 'maintenance'
  | 'not_deployed'

/** A model's state now: a segment status, or deployed with no check in the last five minutes. */
export type ModelCurrentStatus = UptimeStatus | 'unchecked'

export interface UptimeSegment {
  status: UptimeStatus
  uptime_percent: number | null
  average_latency_ms: number | null
  checks: number
  passed: number
  maintenance_checks: number
  message: string | null
}

export interface UptimeDay {
  date: string
  start_segment: number
  segments: UptimeSegment[]
}

export interface SurfaceUptime {
  request_target: string
  label: string
  sublabel: string
  uptime_percent: number | null
  days: UptimeDay[]
}

export interface LatencySegment {
  p50_ms: number | null
  p80_ms: number | null
  p95_ms: number | null
  samples: number
}

export interface LatencyDay {
  date: string
  start_segment: number
  segments: LatencySegment[]
}

export interface ModelUptime {
  routing_model_id: string
  inference_service_ids: string[]
  current_status: ModelCurrentStatus
  current_status_label: string
  uptime_percent: number | null
  average_latency_ms: number | null
  max_context_tokens: number | null
  kv_cache_capacity_tokens: number | null
  surfaces: SurfaceUptime[]
  latency_days: LatencyDay[]
}

export interface StatusUptimeResponse {
  segment_minutes: number
  timezone: string
  kv_cache_capacity_unavailable_reason: string | null
  maintenance_unavailable_reason: string | null
  models: ModelUptime[]
}

export interface StatusEvent {
  occurred_at: string
  last_occurred_at: string
  occurrence_count: number
  routing_model_id: string
  inference_service_id: string
  request_target: string
  status_code: number | null
  reason: string
  error_message: string
}

export interface StatusEventsResponse {
  events: StatusEvent[]
}

export type TimelineSeverity = 'critical' | 'warning' | 'recovered' | 'action' | 'info'

export interface TimelineSegmentEntry {
  title: string
  severity: TimelineSeverity
  count: number
}

export interface TimelineSegment {
  count: number
  entries: TimelineSegmentEntry[]
}

export interface TimelineDay {
  date: string
  start_segment: number
  segments: TimelineSegment[]
}

export interface TimelineLane {
  lane_id: string
  label: string
  unavailable_reason: string | null
  partial_reason: string | null
  days: TimelineDay[]
}

export interface TimelineEvent {
  event_id: string
  occurred_at: string
  lane_ids: string[]
  date: string
  segment_index: number
  title: string
  severity: TimelineSeverity
  message: string
  routing_model_id: string | null
  inference_node_id: string | null
  inference_node_display_name: string | null
  gpu_uuid: string | null
  error_report_id: string | null
  /** The audit record of an operator action; `null` for every other kind of event. */
  audit: TimelineAuditDetails | null
  /** The replica a "Model failed" event is about; `null` for every other event. */
  failed_replica: TimelineFailedReplica | null
}

/** Mirrors `TimelineFailedReplica`: the replica and the deploy profile it ran; `null`
 * fields when no audit record names its deploy. */
export interface TimelineFailedReplica {
  inference_service_replica_id: string
  model_catalog_id: string | null
  deploy_profile_path: string | null
  model_catalog_revision_id: string | null
}

/** Where one replica an operator action touched runs. */
export interface TimelineReplicaPlacement {
  inference_service_replica_id: string
  inference_node_id: string | null
  inference_node_display_name: string | null
  gpu_uuids: string[]
}

/** The audit record behind a deploy, restart, or undeploy, as the audit trail holds it. */
export interface TimelineAuditDetails {
  audit_log_id: string
  actor_kind: string
  /** The user's name when they acted; `null` when the control plane acted on its own. */
  actor_username: string | null
  client_ip: string | null
  outcome: string
  outcome_reason: string | null
  deploy_profile_path: string | null
  model_catalog_id: string | null
  model_catalog_revision_id: string | null
  /** The kept files the action deployed; `null` when its record names none. */
  deployed_profile_snapshot_digest: string | null
  inference_service_id: string | null
  replicas: TimelineReplicaPlacement[]
}

export interface TimelineResponse {
  segment_minutes: number
  timezone: string
  lanes: TimelineLane[]
  events: TimelineEvent[]
}

export type GpuSensorVerdict = 'normal' | 'warning' | 'critical'

export interface GpuSensorReading {
  label: string
  value: number | boolean | null
  /** "°C", "%" or "W"; null for a count, a code and a yes or no. */
  unit: string | null
  verdict: GpuSensorVerdict | null
}

export interface GpuSensorsResponse {
  at: string
  inference_node_id: string
  gpu_uuid: string
  readings: GpuSensorReading[]
}

/**
 * The GPU readings at the moment of one timeline event. Throws on failure: the caller
 * catches it and shows the control plane's own sentence through `formatApiErrorWithReport`.
 */
export async function fetchGpuSensors(
  inferenceNodeId: string,
  gpuUuid: string,
  at: string,
): Promise<GpuSensorsResponse> {
  const response = await axios.get<GpuSensorsResponse>(
    `${API_BASE}/timeline/gpu-sensors`,
    { params: { inference_node_id: inferenceNodeId, gpu_uuid: gpuUuid, at } },
  )
  return response.data
}

export function useStatus() {
  const models: Ref<ModelUptime[]> = ref([])
  const segmentMinutes: Ref<number | null> = ref(null)
  const timezone: Ref<string | null> = ref(null)
  const kvCacheCapacityUnavailableReason: Ref<string | null> = ref(null)
  const maintenanceUnavailableReason: Ref<string | null> = ref(null)
  const events: Ref<StatusEvent[]> = ref([])
  const timeline: Ref<TimelineResponse | null> = ref(null)
  const loading = ref(false)
  const eventsLoading = ref(false)
  const timelineLoading = ref(false)
  const eventsError: Ref<string | null> = ref(null)
  const timelineError: Ref<string | null> = ref(null)
  const error: Ref<string | null> = ref(null)

  const fetchUptime = async (days: number): Promise<void> => {
    loading.value = true
    error.value = null
    try {
      const response = await axios.get<StatusUptimeResponse>(
        `${API_BASE}/daily-uptime`,
        { params: { days } }
      )
      models.value = response.data.models
      segmentMinutes.value = response.data.segment_minutes
      timezone.value = response.data.timezone
      kvCacheCapacityUnavailableReason.value = response.data.kv_cache_capacity_unavailable_reason
      maintenanceUnavailableReason.value = response.data.maintenance_unavailable_reason
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch status uptime:', err)
    } finally {
      loading.value = false
    }
  }

  const fetchEvents = async (days: number): Promise<void> => {
    eventsLoading.value = true
    eventsError.value = null
    try {
      const response = await axios.get<StatusEventsResponse>(
        `${API_BASE}/events`,
        { params: { days } }
      )
      events.value = response.data.events
    } catch (err: unknown) {
      eventsError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch status events:', err)
    } finally {
      eventsLoading.value = false
    }
  }

  const fetchTimeline = async (days: number): Promise<void> => {
    timelineLoading.value = true
    timelineError.value = null
    try {
      const response = await axios.get<TimelineResponse>(
        `${API_BASE}/timeline`,
        { params: { days } }
      )
      timeline.value = response.data
    } catch (err: unknown) {
      timelineError.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch status timeline:', err)
    } finally {
      timelineLoading.value = false
    }
  }

  const refresh = async (days: number): Promise<void> => {
    await Promise.all([fetchUptime(days), fetchEvents(days), fetchTimeline(days)])
  }

  return {
    models,
    segmentMinutes,
    timezone,
    kvCacheCapacityUnavailableReason,
    maintenanceUnavailableReason,
    events,
    timeline,
    loading,
    eventsLoading,
    timelineLoading,
    eventsError,
    timelineError,
    error,
    fetchUptime,
    fetchEvents,
    fetchTimeline,
    fetchGpuSensors,
    refresh,
  }
}
