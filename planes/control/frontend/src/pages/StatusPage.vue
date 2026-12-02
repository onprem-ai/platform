<template>
  <div class="space-y-6">
    <div class="flex items-center gap-2">
      <Activity class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Status</h1>
      <!-- What the page's uptime bars measure, one click away. -->
      <InfoHint :text="STATUS_INFO" data-testid="status-info" />
      <div class="ml-auto flex items-center gap-2">
        <span class="text-[10px] text-muted-foreground font-mono">{{ timezone ?? 'N/A' }}</span>
        <ToggleGroup v-model="viewDays" type="single" variant="outline" size="sm">
          <ToggleGroupItem :value="1">24h</ToggleGroupItem>
          <ToggleGroupItem :value="3">3d</ToggleGroupItem>
          <ToggleGroupItem :value="30">30d</ToggleGroupItem>
        </ToggleGroup>
        <button
          class="control inline-flex items-center justify-center px-2.5 h-8 disabled:pointer-events-none disabled:opacity-50"
          :disabled="loading"
          @click="refresh(viewDays)"
        >
          <RefreshCw class="h-4 w-4" :class="{ 'animate-spin': loading }" />
        </button>
      </div>
    </div>

    <Card>
      <CardHeader class="pb-2">
        <CardTitle class="text-base">Events</CardTitle>
      </CardHeader>
      <CardContent>
        <div v-if="timelineError" class="mb-3 select-text text-sm text-destructive" data-testid="timeline-error">
          {{ timelineError }}
        </div>
        <div class="space-y-3">
          <EventsDots
            v-for="lane in eventLanes"
            :key="lane.laneId"
            :label="lane.label"
            :days="lane.days"
            :segment-minutes="barSegmentMinutes"
            :unavailable-reason="lane.unavailableReason"
            :partial-reason="lane.partialReason"
            @segment-click="openSegment(lane.laneId, lane.label, $event)"
          />
        </div>
      </CardContent>
    </Card>

    <div v-if="loading && models.length === 0" class="text-center py-8 text-muted-foreground">
      <RefreshCw class="h-8 w-8 mx-auto mb-2 animate-spin" />
      Loading smoke test data...
    </div>

    <div v-else-if="error" class="flex items-start gap-3 p-4 rounded-lg border border-destructive/50 bg-destructive/10">
      <AlertCircle class="h-6 w-6 text-destructive flex-shrink-0" />
      <div>
        <div class="font-medium text-destructive">Failed to load status</div>
        <div class="select-text text-sm text-muted-foreground">{{ error }}</div>
      </div>
    </div>

    <div v-else-if="models.length === 0" class="text-center py-8 text-muted-foreground">
      No smoke test data yet. The smoke test runs once a deployed model's verification
      request has been checked through the API gateway.
    </div>

    <div v-else class="space-y-4">
      <h2 class="pt-2 text-2xl font-semibold">Breakdown by Model</h2>
      <!-- Drawn only when planned maintenance cannot be shown: then failed checks right
           after a deploy, restart, or undeploy count as outages, and the operator reads
           why. While it is shown, as expected, the line says nothing new: a conditional
           element the human directing the UI asked for (2026-10-26). -->
      <p
        v-if="maintenanceUnavailableReason"
        class="flex items-center gap-1.5 text-xs text-muted-foreground"
        data-testid="status-maintenance-availability"
      >
        <AlertTriangle class="h-3.5 w-3.5 text-amber-500" />
        Planned maintenance is not shown, so failed checks right after a deploy count as outages.
        <InfoHint tone="alert" title="Planned maintenance is not shown" :text="maintenanceUnavailableReason" />
      </p>

      <Card v-for="model in models" :key="model.routing_model_id" data-testid="status-model-card">
        <CardHeader class="pb-2">
          <CardTitle class="flex flex-wrap items-center gap-2 text-base">
            <span class="font-mono" data-testid="status-model-id">{{ model.routing_model_id }}</span>
            <Badge
              :variant="currentStatusVariant(model)"
              :class="currentStatusClass(model)"
              data-testid="status-model-current-status"
            >
              {{ model.current_status_label }}
            </Badge>
            <Badge variant="outline" :class="uptimeBadgeClass(model.uptime_percent)" data-testid="status-model-uptime">
              {{ model.uptime_percent !== null ? `${model.uptime_percent.toFixed(1)}% up` : 'N/A' }}
            </Badge>
            <Badge variant="outline" data-testid="status-model-latency">
              {{ model.average_latency_ms !== null ? `avg ${Math.round(model.average_latency_ms)} ms` : 'N/A' }}
            </Badge>
          </CardTitle>
          <div class="flex flex-wrap items-center gap-4 text-xs font-mono text-muted-foreground">
            <span :title="MAX_CONTEXT_TITLE" data-testid="status-model-max-context">
              Max context: {{ capacityText(model.max_context_tokens) }}
            </span>
            <span :title="kvCacheTitle(model)" data-testid="status-model-kv-cache">
              KV cache: {{ capacityText(model.kv_cache_capacity_tokens) }} tokens
            </span>
          </div>
        </CardHeader>
        <CardContent>
          <div class="space-y-4">
            <UptimeBar
              v-for="surface in model.surfaces"
              :key="surface.request_target"
              :label="surface.label"
              :sublabel="surface.sublabel"
              :available="true"
              :days="barDays(surface.days)"
              :segment-minutes="barSegmentMinutes"
              :timezone="timezone ?? 'UTC'"
              :uptime-percent="surface.uptime_percent"
            />
            <LatencyBar
              :days="latencyDays(model.latency_days)"
              :segment-minutes="barSegmentMinutes"
            />
            <EventsDots
              label="Events"
              :days="modelLane(model).days"
              :segment-minutes="barSegmentMinutes"
              :unavailable-reason="modelLane(model).unavailableReason"
              :partial-reason="modelLane(model).partialReason"
              @segment-click="openSegment(modelLane(model).laneId, model.routing_model_id, $event)"
            />
          </div>
        </CardContent>
      </Card>

      <Card>
        <CardHeader class="pb-2">
          <CardTitle class="text-base">
            <button
              type="button"
              class="flex items-center gap-1.5 hover:text-foreground/80 transition-colors"
              :aria-expanded="failedChecksExpanded"
              @click="failedChecksExpanded = !failedChecksExpanded"
            >
              <ChevronRight class="h-4 w-4 flex-shrink-0 transition-transform" :class="{ 'rotate-90': failedChecksExpanded }" />
              Failed checks
            </button>
          </CardTitle>
        </CardHeader>
        <CardContent v-show="failedChecksExpanded">
          <div v-if="eventsLoading" class="text-sm text-muted-foreground">Loading events...</div>
          <div v-else-if="eventsError" class="text-sm text-destructive">{{ eventsError }}</div>
          <div v-else-if="events.length === 0" class="text-sm text-muted-foreground">
            No failed checks in the window.
          </div>
          <div v-else class="flex flex-col gap-2">
            <div
              v-for="event in events"
              :key="`${event.occurred_at}/${event.inference_service_id}/${event.request_target}/${event.reason}`"
              class="flex flex-col gap-0.5 rounded-md border p-3 text-xs"
            >
              <div class="flex items-center gap-2">
                <span class="font-mono font-medium">{{ event.routing_model_id }}</span>
                <Badge v-if="event.status_code !== null" variant="destructive">HTTP {{ event.status_code }}</Badge>
                <Badge v-else variant="destructive">no response</Badge>
                <Badge variant="outline" class="font-mono">{{ event.reason }}</Badge>
                <!-- The check's complete failure text, one click away (DEVELOPMENT.md,
                     UI: compact inline, depth in a dialog). -->
                <InfoHint
                  tone="alert"
                  :title="`${event.routing_model_id}: ${event.reason}`"
                  :text="event.error_message"
                  data-testid="failed-check-error-open"
                />
                <span class="ml-auto text-muted-foreground font-mono">{{ formatCheckedAt(event.last_occurred_at) }}</span>
              </div>
              <div class="text-muted-foreground" data-testid="failed-check-occurrences">
                {{ event.occurrence_count }} {{ event.occurrence_count === 1 ? 'time' : 'times' }},
                first at <span class="font-mono">{{ formatCheckedAt(event.occurred_at) }}</span>
              </div>
              <div class="text-muted-foreground">
                {{ event.request_target }} on service
                <span class="font-mono">{{ event.inference_service_id }}</span>
              </div>
            </div>
          </div>
        </CardContent>
      </Card>
    </div>

    <EventSegmentDetailDialog
      v-model:open="dialogOpen"
      :title="dialogTitle"
      :description="dialogDescription"
      :events="dialogEvents"
    />
  </div>
</template>

<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { Activity, RefreshCw, AlertCircle, ChevronRight, AlertTriangle } from 'lucide-vue-next'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge, type BadgeVariants } from '@/components/ui/badge'
import { ToggleGroup, ToggleGroupItem } from '@/components/ui/toggle-group'
import UptimeBar from '@/components/UptimeBar.vue'
import type { UptimeDay as BarDay, UptimeSegment as BarSegment } from '@/components/UptimeBar.vue'
import LatencyBar from '@/components/LatencyBar.vue'
import type { LatencyDay as LatencyBarDay } from '@/components/LatencyBar.vue'
import EventsDots, { type EventsSegmentClick } from '@/components/EventsDots.vue'
import EventSegmentDetailDialog from '@/components/EventSegmentDetailDialog.vue'
import {
  useStatus,
  type LatencyDay,
  type ModelUptime,
  type TimelineDay,
  type TimelineEvent,
  type UptimeDay,
} from '@/composables/useStatus'
import { provideHoverSync } from '@/composables/useHoverSync'
import { useViewDays } from '@/composables/useViewDays'
import { formatModelCapacityTokens } from '@/utils/formatModelCapacity'
import { segmentTimeLabel } from '@/composables/useSegmentBar'
import { formatDate } from '@/utils/formatDate'
import InfoHint from '@/components/InfoHint.vue'

/** What the page's uptime bars measure, behind the info icon beside the title. */
const STATUS_INFO =
  'Each bar is one deployed model: the control plane sends one real request through the '
  + "API gateway every minute, on the model's main API, and records whether it answered."

// The time range is shared with the Usage page and survives a reload.
const viewDays = useViewDays()
// Every bar on the page gets the same segment grid, so one hovered index is one time slot.
provideHoverSync()
// The failed-checks list opens collapsed on every visit; the bars above carry the summary.
const failedChecksExpanded = ref(false)

const MAX_CONTEXT_TITLE = 'The longest prompt plus answer the model accepts, from its deploy profile'
const KV_CACHE_TITLE =
  "How many tokens the engine's KV cache holds across all running requests, as the API gateway last read it from the engine"

// The three lanes the Events card always draws, in this order, whatever the timeline says.
const FIXED_LANE_IDS = ['inference', 'gpu', 'inference-nodes'] as const

const {
  models,
  segmentMinutes,
  timezone,
  kvCacheCapacityUnavailableReason,
  maintenanceUnavailableReason,
  events,
  timeline,
  loading,
  eventsLoading,
  eventsError,
  timelineError,
  error,
  refresh,
} = useStatus()

watch(viewDays, (days) => {
  refresh(days)
}, { immediate: true })

// The smoke test records a new result every minute, and a page that loads once shows
// one moment's truth forever -- a deploy's weight-loading window read as a permanent
// "0.0% up" for a model that has been serving since. Refresh on the checks' own order
// so the page catches up with reality on its own.
const REFRESH_INTERVAL_MS = 30_000
const refreshTimer = setInterval(() => {
  refresh(viewDays.value)
}, REFRESH_INTERVAL_MS)
onUnmounted(() => clearInterval(refreshTimer))

const barSegmentMinutes = computed(() => segmentMinutes.value ?? timeline.value?.segment_minutes ?? 10)

interface EventLane {
  laneId: string
  label: string
  days: TimelineDay[]
  unavailableReason: string | null
  partialReason: string | null
}

/** The timeline lane with this id; absent, the lane is drawn with every segment empty. */
function laneById(laneId: string, fallbackLabel: string): EventLane {
  const lane = timeline.value?.lanes.find((candidate) => candidate.lane_id === laneId)
  if (lane) {
    return {
      laneId,
      label: lane.label,
      days: lane.days,
      unavailableReason: lane.unavailable_reason,
      partialReason: lane.partial_reason,
    }
  }
  return { laneId, label: fallbackLabel, days: emptyLaneDays.value, unavailableReason: null, partialReason: null }
}

/**
 * Empty segments on the grid the backend already sent: the same dates and segment
 * counts as the first model's first bar, so an absent lane lines up with every other bar.
 */
const emptyLaneDays = computed<TimelineDay[]>(() => {
  const gridDays = timeline.value?.lanes[0]?.days ?? models.value[0]?.surfaces[0]?.days ?? []
  return gridDays.map((day) => ({
    date: day.date,
    start_segment: day.start_segment,
    segments: day.segments.map(() => ({ count: 0, entries: [] })),
  }))
})

const FIXED_LANE_LABELS: Record<(typeof FIXED_LANE_IDS)[number], string> = {
  inference: 'Inference',
  gpu: 'GPU',
  'inference-nodes': 'Inference nodes',
}

const eventLanes = computed<EventLane[]>(() => FIXED_LANE_IDS.map((laneId) => laneById(laneId, FIXED_LANE_LABELS[laneId])))

function modelLane(model: ModelUptime): EventLane {
  return laneById(`model:${model.routing_model_id}`, 'Events')
}

// The segment detail dialog: the events whose lane, date and segment index equal the
// clicked segment's -- an equality filter over what the backend placed. The backend
// sends the events newest first; the filter keeps that order.
const dialogOpen = ref(false)
const dialogLaneId = ref<string | null>(null)
const dialogLaneLabel = ref('')
const dialogSegment = ref<EventsSegmentClick | null>(null)

function openSegment(laneId: string, laneLabel: string, segment: EventsSegmentClick): void {
  dialogLaneId.value = laneId
  dialogLaneLabel.value = laneLabel
  dialogSegment.value = segment
  dialogOpen.value = true
}

const dialogEvents = computed<TimelineEvent[]>(() => {
  const segment = dialogSegment.value
  const laneId = dialogLaneId.value
  if (segment === null || laneId === null) return []
  return (timeline.value?.events ?? [])
    .filter((event) => event.lane_ids.includes(laneId)
      && event.date === segment.date
      && event.segment_index === segment.segIdx)
})

const dialogTitle = computed(() => `Events: ${dialogLaneLabel.value}`)
const dialogDescription = computed(() => (
  dialogSegment.value === null ? '' : `${formatDate(dialogSegment.value.date)}, ${segmentTimeLabel(dialogSegment.value.segIdx, barSegmentMinutes.value, { spaced: true })}`
))

/** The API's snake_case day onto the bar component's own shape. */
function barDays(days: UptimeDay[]): BarDay[] {
  return days.map((day) => ({
    date: day.date,
    startSegment: day.start_segment,
    segments: day.segments.map((segment): BarSegment => ({
      status: segment.status,
      uptimePercent: segment.uptime_percent ?? undefined,
      averageLatencyMs: segment.average_latency_ms ?? undefined,
      message: segment.message ?? undefined,
    })),
  }))
}

/** The API's snake_case latency day onto the latency bar's own shape. */
function latencyDays(days: LatencyDay[]): LatencyBarDay[] {
  return days.map((day) => ({
    date: day.date,
    startSegment: day.start_segment,
    segments: day.segments.map((segment) => ({
      p50Ms: segment.p50_ms,
      p80Ms: segment.p80_ms,
      p95Ms: segment.p95_ms,
      samples: segment.samples,
    })),
  }))
}

function capacityText(tokens: number | null): string {
  return tokens === null ? 'N/A' : formatModelCapacityTokens(tokens)
}

function kvCacheTitle(model: ModelUptime): string {
  if (model.kv_cache_capacity_tokens === null && kvCacheCapacityUnavailableReason.value !== null) {
    return kvCacheCapacityUnavailableReason.value
  }
  return KV_CACHE_TITLE
}

function currentStatusVariant(model: ModelUptime): BadgeVariants['variant'] {
  if (model.current_status === 'outage') return 'destructive'
  if (model.current_status === 'deploying') return 'secondary'
  return 'outline'
}

function currentStatusClass(model: ModelUptime): string {
  if (model.current_status === 'disrupted') return 'bg-amber-500/15 text-amber-600 border-amber-500/30'
  if (model.current_status === 'maintenance') return 'bg-sky-500/15 text-sky-600 border-sky-500/30'
  if (model.current_status === 'saturated') return 'bg-amber-500/15 text-amber-600 border-amber-500/30'
  if (model.current_status === 'operational') return 'bg-emerald-500/15 text-emerald-600 border-emerald-500/30'
  if (model.current_status === 'not_deployed') return 'text-muted-foreground'
  if (model.current_status === 'unchecked') return 'text-amber-600'
  return ''
}

function uptimeBadgeClass(uptimePercent: number | null): string {
  if (uptimePercent === null) return 'text-muted-foreground'
  if (uptimePercent >= 99) return 'bg-emerald-500/15 text-emerald-600 border-emerald-500/30'
  if (uptimePercent >= 90) return 'bg-amber-500/15 text-amber-600 border-amber-500/30'
  return 'bg-destructive/15 text-destructive border-destructive/30'
}

function formatCheckedAt(checkedAt: string): string {
  return new Date(checkedAt).toLocaleString()
}
</script>
