<template>
  <div class="space-y-6">
    <h1 class="text-2xl font-semibold tracking-tight">Main Dashboard</h1>

    <!-- Status: four tiles, each filled by its own live channel. -->
    <section class="grid grid-cols-2 gap-4 lg:grid-cols-4" data-testid="home-status">
      <RouterLink
        v-for="tile in statusTiles"
        :key="tile.title"
        :to="{ name: tile.routeName }"
        class="surface group p-4 no-underline transition-colors hover:border-primary/40"
        :data-testid="`home-status-${tile.testId}`"
      >
        <div class="flex items-center gap-2 text-sm text-muted-foreground">
          <component :is="tile.icon" class="h-4 w-4" />
          {{ tile.title }}
          <ChevronRight class="ml-auto h-4 w-4 opacity-0 transition-opacity group-hover:opacity-100" />
        </div>
        <div class="mt-3 min-h-9">
          <Loader2 v-if="tile.state.kind === 'loading'" class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
          <p v-else-if="tile.state.kind === 'failed'" class="select-text text-xs text-destructive">{{ tile.state.reason }}</p>
          <template v-else>
            <div class="flex items-baseline gap-1.5">
              <span class="text-3xl font-semibold tabular-nums">{{ tile.state.value }}</span>
              <span v-if="tile.state.of !== null" class="text-sm text-muted-foreground tabular-nums">/ {{ tile.state.of }}</span>
            </div>
            <p class="mt-1 text-xs" :class="tile.state.toneClass">{{ tile.state.caption }}</p>
          </template>
        </div>
      </RouterLink>
    </section>

    <!-- Usage: the last 24 hours, the Usage page's own bars. -->
    <section class="surface p-4" data-testid="home-usage">
      <div class="mb-3 flex items-center gap-2">
        <h2 class="text-base font-semibold">Usage</h2>
        <span class="text-xs text-muted-foreground font-mono">last 24 hours</span>
        <RouterLink :to="{ name: RouteNames.Usage }" class="ml-auto flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground">
          Open usage <ChevronRight class="h-3 w-3" />
        </RouterLink>
      </div>
      <div class="space-y-4">
        <div>
          <p v-if="tokenUsageError" class="select-text text-xs text-destructive">Token usage: {{ tokenUsageError }}</p>
          <div v-else-if="tokenUsage === null" class="flex h-16 items-center justify-center">
            <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
          </div>
          <TokenUsageBar
            v-else
            label="Tokens"
            :days="tokenUsage.by_type.days"
            :segment-minutes="tokenUsage.segment_minutes"
            show-in-flight
          />
        </div>
        <div>
          <p v-if="gpuPowerUsageError" class="select-text text-xs text-destructive">GPU energy: {{ gpuPowerUsageError }}</p>
          <div v-else-if="gpuPowerUsage === null" class="flex h-16 items-center justify-center">
            <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
          </div>
          <GpuPowerBar
            v-else
            label="GPU energy"
            :days="gpuPowerUsage.days"
            :segment-minutes="gpuPowerUsage.segment_minutes"
            :gpu-count="gpuCount ?? 0"
          />
        </div>
      </div>
    </section>

    <div class="grid gap-6 lg:grid-cols-2">
      <!-- Deployed models: every model name with its availability. -->
      <section class="surface p-4" data-testid="home-models">
        <div class="mb-3 flex items-center gap-2">
          <h2 class="text-base font-semibold">Deployed models</h2>
          <RouterLink :to="{ name: RouteNames.Apis }" class="ml-auto flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground">
            Open APIs <ChevronRight class="h-3 w-3" />
          </RouterLink>
        </div>
        <p v-if="serviceRefusal" class="select-text text-xs text-destructive">{{ serviceRefusal }}</p>
        <div v-else-if="routingModels === null" class="flex h-16 items-center justify-center">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
        </div>
        <p v-else-if="routingModels.length === 0" class="py-4 text-sm text-muted-foreground">
          No model is deployed.
          <RouterLink :to="{ name: RouteNames.Models }" class="underline underline-offset-2">Deploy one from the models catalog</RouterLink>.
        </p>
        <div v-else class="overflow-x-auto">
          <table class="w-full text-sm">
            <thead>
              <tr class="text-left text-xs text-muted-foreground">
                <th class="py-1 font-normal">Model</th>
                <th class="py-1 font-normal">Status</th>
                <th class="py-1 text-right font-normal" title="Replicas serving / replicas">Replicas</th>
                <th class="py-1 text-right font-normal" title="VRAM in use, on all replicas">VRAM</th>
              </tr>
            </thead>
            <tbody class="divide-y">
              <tr
                v-for="model in routingModels"
                :key="model.routing_model_id"
                :title="model.availability_reason ?? undefined"
              >
                <td class="max-w-0 py-2 pr-2">
                  <div class="flex items-center gap-2">
                    <span class="h-2 w-2 shrink-0 rounded-full" :class="describeAvailability(model.availability).dotClass" />
                    <span class="min-w-0 truncate font-mono">{{ model.routing_model_id }}</span>
                  </div>
                </td>
                <td class="w-px py-2 pr-2">
                  <span class="whitespace-nowrap rounded-full px-2 py-0.5 text-xs font-medium" :class="describeAvailability(model.availability).pillClass">
                    {{ describeAvailability(model.availability).label }}
                  </span>
                </td>
                <td class="w-px whitespace-nowrap py-2 pr-2 text-right tabular-nums">
                  {{ model.serving_replica_count }}/{{ model.replica_count }}
                </td>
                <td class="w-px whitespace-nowrap py-2 text-right tabular-nums">
                  {{ model.vramUsedBytes === null ? 'N/A' : formatMemorySize(model.vramUsedBytes) }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>

      <!-- Servers: every inference node, its connection and its load now. -->
      <section class="surface p-4" data-testid="home-servers">
        <div class="mb-3 flex items-center gap-2">
          <h2 class="text-base font-semibold">Servers</h2>
          <RouterLink :to="{ name: RouteNames.Servers }" class="ml-auto flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground">
            Open servers <ChevronRight class="h-3 w-3" />
          </RouterLink>
        </div>
        <p v-if="nodeRefusal" class="select-text text-xs text-destructive">{{ nodeRefusal }}</p>
        <div v-else-if="nodes === null" class="flex h-16 items-center justify-center">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
        </div>
        <p v-else-if="nodes.length === 0" class="py-4 text-sm text-muted-foreground">
          No server is registered.
          <RouterLink :to="{ name: RouteNames.Servers }" class="underline underline-offset-2">Add one on the servers page</RouterLink>.
        </p>
        <div v-else class="overflow-x-auto">
          <table class="w-full text-sm">
            <thead>
              <tr class="text-left text-xs text-muted-foreground">
                <th class="py-1 font-normal">Server</th>
                <th class="py-1 font-normal">Status</th>
                <th class="py-1 text-right font-normal">GPUs</th>
                <th class="py-1 text-right font-normal">GPU</th>
                <th class="py-1 text-right font-normal">CPU</th>
                <th class="py-1 text-right font-normal" title="VRAM in use on all GPUs of the server">VRAM</th>
              </tr>
            </thead>
            <tbody class="divide-y">
              <tr v-for="node in nodes" :key="node.inference_node_id">
                <td class="max-w-40 truncate py-2 pr-2" :title="node.hostname">{{ node.displayName }}</td>
                <td class="py-2 pr-2">
                  <span
                    class="whitespace-nowrap rounded-full border px-2 py-0.5 text-xs"
                    :class="node.statusClass"
                    :title="node.statusTitle"
                  >{{ node.statusLabel }}</span>
                </td>
                <td class="py-2 text-right tabular-nums">{{ node.gpuCount }}</td>
                <td class="py-2 text-right tabular-nums" :title="node.load === null ? 'The server reports no usage now' : undefined">
                  {{ node.load === null || node.load.gpuPercent === null ? 'N/A' : `${node.load.gpuPercent}%` }}
                </td>
                <td class="py-2 text-right tabular-nums">{{ node.load === null ? 'N/A' : `${node.load.cpuPercent}%` }}</td>
                <td class="py-2 text-right tabular-nums">
                  {{ node.load === null || node.load.vramPercent === null ? 'N/A' : `${node.load.vramPercent}%` }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>
    </div>

    <!-- Recent events: the newest events of the Status page's timeline. -->
    <section class="surface p-4" data-testid="home-events">
      <div class="mb-3 flex items-center gap-2">
        <h2 class="text-base font-semibold">Recent events</h2>
        <span class="text-xs text-muted-foreground font-mono">last 24 hours</span>
        <RouterLink :to="{ name: RouteNames.Status }" class="ml-auto flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground">
          Open status <ChevronRight class="h-3 w-3" />
        </RouterLink>
      </div>
      <p v-if="timelineError" class="select-text text-xs text-destructive">{{ timelineError }}</p>
      <div v-else-if="timeline === null" class="flex h-16 items-center justify-center">
        <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
      </div>
      <p v-else-if="recentEvents.length === 0" class="py-4 text-sm text-muted-foreground">No events in the last 24 hours.</p>
      <ul v-else class="divide-y">
        <li v-for="event in recentEvents" :key="event.event_id">
          <button
            type="button"
            class="flex w-full items-start gap-3 py-2 text-left text-sm hover:bg-muted/40"
            @click="openEvent(event)"
          >
            <span class="mt-1.5 h-2 w-2 shrink-0 rounded-full" :class="SEVERITY_DOT_CLASSES[event.severity]" />
            <span class="min-w-0 flex-1">
              <span class="font-medium">{{ event.title }}</span>
              <span class="block truncate text-xs text-muted-foreground">{{ firstLine(event.message) }}</span>
            </span>
            <span
              v-if="event.inference_node_display_name !== null"
              class="hidden shrink-0 text-xs text-muted-foreground sm:inline"
            >{{ event.inference_node_display_name }}</span>
            <span class="shrink-0 font-mono text-xs text-muted-foreground" :title="new Date(event.occurred_at).toLocaleString()">
              {{ formatDistanceToNowStrict(new Date(event.occurred_at), { addSuffix: true }) }}
            </span>
          </button>
        </li>
      </ul>
    </section>

    <EventSegmentDetailDialog
      v-model:open="eventDialogOpen"
      title="Event"
      :description="selectedEvent === null ? '' : new Date(selectedEvent.occurred_at).toLocaleString()"
      :events="selectedEvent === null ? [] : [selectedEvent]"
    />
  </div>
</template>

<script setup lang="ts">
/**
 * The home screen: the state of the platform at a glance. Every region reads an
 * answer the other pages already read -- the live channels of the APIs and Servers
 * pages, the alert count of the navigation menu, the Usage page's metrics and the
 * Status page's timeline -- and each fills in on its own answer.
 */
import { computed, onMounted, onUnmounted, ref, type Component } from 'vue'
import { RouterLink } from 'vue-router'
import { formatDistanceToNowStrict } from 'date-fns'
import { Bell, Box, ChevronRight, Cpu, Loader2, Server } from 'lucide-vue-next'
import { RouteNames } from '@/router/route-names'
import { useLiveStatsStore, useLiveStream } from '@/stores/liveStats'
import { useMonitoring } from '@/composables/useMonitoring'
import { useStatus, type TimelineEvent, type TimelineSeverity } from '@/composables/useStatus'
import { provideHoverSync } from '@/composables/useHoverSync'
import { describeAvailability } from '@/utils/deployStages'
import { firstLine } from '@/utils/errorReports'
import { formatMemorySize } from '@/utils/formatSize'
import {
  inferenceNodeStatusClass,
  inferenceNodeStatusLabel,
  inferenceNodeStatusTitle,
  sortInferenceNodes,
} from '@/utils/inferenceNodeStatus'
import TokenUsageBar from '@/components/TokenUsageBar.vue'
import GpuPowerBar from '@/components/GpuPowerBar.vue'
import EventSegmentDetailDialog from '@/components/EventSegmentDetailDialog.vue'

type RouteName = (typeof RouteNames)[keyof typeof RouteNames]

type TileState =
  | { kind: 'loading' }
  | { kind: 'failed'; reason: string }
  | { kind: 'value'; value: number | string; of: number | null; caption: string; toneClass: string }

const USAGE_DAYS = 1
const RECENT_EVENT_COUNT = 8
const REFRESH_MILLISECONDS = 60_000

const TONE_GOOD = 'text-emerald-600 dark:text-emerald-400'
const TONE_WARN = 'text-amber-600 dark:text-amber-400'
const TONE_BAD = 'text-destructive'
const TONE_MUTED = 'text-muted-foreground'

const SEVERITY_DOT_CLASSES: Record<TimelineSeverity, string> = {
  critical: 'bg-red-500',
  warning: 'bg-amber-500',
  recovered: 'bg-emerald-500',
  action: 'bg-sky-500',
  info: 'bg-muted-foreground',
}

provideHoverSync()

// Live channels: the store is shared, so a channel another page holds open costs nothing more.
useLiveStream('inference_service_inventory')
useLiveStream('inference_node_inventory')
const liveStats = useLiveStatsStore()

const serviceRefusal = computed(() => liveStats.subscriptionRefusals.inference_service_inventory ?? null)
const nodeRefusal = computed(() => liveStats.subscriptionRefusals.inference_node_inventory ?? null)

// Deployed models: null until the first snapshot. Each model's VRAM is what its
// replicas are measured using on all their GPUs; null when no replica is measured.
const routingModels = computed(() => {
  const snapshot = liveStats.inferenceServiceInventory
  if (snapshot === null) return null
  const vramUsedByModel = new Map<string, number>()
  for (const node of Object.values(snapshot.inference_nodes_by_id)) {
    for (const replica of Object.values(node.inference_service_replicas_by_id)) {
      if (replica.routing_model_id === null) continue
      for (const allocation of replica.desired_gpu_allocations) {
        if (allocation.vram_used_bytes === null) continue
        vramUsedByModel.set(
          replica.routing_model_id,
          (vramUsedByModel.get(replica.routing_model_id) ?? 0) + allocation.vram_used_bytes,
        )
      }
    }
  }
  return Object.values(snapshot.routing_models_by_id)
    .sort((left, right) => left.routing_model_id.localeCompare(right.routing_model_id))
    .map((model) => ({ ...model, vramUsedBytes: vramUsedByModel.get(model.routing_model_id) ?? null }))
})

// The share of VRAM in use on all of a server's GPUs; null without a GPU or a total.
function vramPercentOf(gpus: { vram_total_bytes: number; vram_used_bytes: number }[]): number | null {
  const total = gpus.reduce((sum, gpu) => sum + gpu.vram_total_bytes, 0)
  if (total === 0) return null
  return Math.round((gpus.reduce((sum, gpu) => sum + gpu.vram_used_bytes, 0) / total) * 100)
}

// Servers: null until the first snapshot.
const nodes = computed(() => {
  const snapshot = liveStats.inferenceNodeInventory
  if (snapshot === null) return null
  const entries = snapshot.inference_nodes_by_id
  return sortInferenceNodes(Object.values(entries).map((entry) => entry.overview)).map((overview) => {
    const stats = entries[overview.inference_node_id]?.stats ?? null
    const gpus = Object.values(stats?.gpu_devices_by_id ?? {})
    const gpuCount = Object.values(overview.hardware_inventory?.compute_devices_by_id ?? {})
      .filter((device) => device.kind === 'gpu').length
    return {
      inference_node_id: overview.inference_node_id,
      displayName: overview.display_name,
      hostname: overview.hostname,
      connected: ['connected', 'degraded'].includes(overview.operator_connection_status.status),
      statusLabel: inferenceNodeStatusLabel(overview),
      statusClass: inferenceNodeStatusClass(overview),
      statusTitle: inferenceNodeStatusTitle(overview),
      gpuCount,
      load: stats === null ? null : {
        cpuPercent: Math.round(stats.host.cpu_utilization_percent),
        vramPercent: vramPercentOf(gpus),
        gpuPercent: gpus.length === 0
          ? null
          : Math.round(gpus.reduce((sum, gpu) => sum + gpu.gpu_utilization_percent, 0) / gpus.length),
      },
    }
  })
})

const gpuCount = computed(() => (nodes.value === null
  ? null
  : nodes.value.reduce((sum, node) => sum + node.gpuCount, 0)))

// Status tiles.
const modelsTile = computed<TileState>(() => {
  if (serviceRefusal.value) return { kind: 'failed', reason: serviceRefusal.value }
  const models = routingModels.value
  if (models === null) return { kind: 'loading' }
  const serving = models.filter((model) => model.availability === 'SERVING').length
  const notServing = models.filter((model) => model.availability === 'NOT_SERVING').length
  const attention = models.length - serving
  return {
    kind: 'value',
    value: serving,
    of: models.length,
    caption: models.length === 0
      ? 'No model is deployed'
      : notServing > 0 ? `${notServing} not serving` : attention > 0 ? `${attention} need attention` : 'All serving',
    toneClass: models.length === 0 ? TONE_MUTED : notServing > 0 ? TONE_BAD : attention > 0 ? TONE_WARN : TONE_GOOD,
  }
})

const serversTile = computed<TileState>(() => {
  if (nodeRefusal.value) return { kind: 'failed', reason: nodeRefusal.value }
  const list = nodes.value
  if (list === null) return { kind: 'loading' }
  const connected = list.filter((node) => node.connected).length
  return {
    kind: 'value',
    value: connected,
    of: list.length,
    caption: list.length === 0
      ? 'No server is registered'
      : connected === list.length ? 'All connected' : `${list.length - connected} not connected`,
    toneClass: list.length === 0 ? TONE_MUTED : connected === list.length ? TONE_GOOD : TONE_WARN,
  }
})

const gpusTile = computed<TileState>(() => {
  if (nodeRefusal.value) return { kind: 'failed', reason: nodeRefusal.value }
  const list = nodes.value
  if (list === null || gpuCount.value === null) return { kind: 'loading' }
  const measured = list.filter((node) => node.load?.gpuPercent != null)
  const average = measured.length === 0
    ? null
    : Math.round(measured.reduce((sum, node) => sum + (node.load?.gpuPercent ?? 0) * node.gpuCount, 0)
      / Math.max(1, measured.reduce((sum, node) => sum + node.gpuCount, 0)))
  return {
    kind: 'value',
    value: gpuCount.value,
    of: null,
    caption: average === null ? 'Utilization N/A' : `${average}% average utilization`,
    toneClass: TONE_MUTED,
  }
})

// The navigation menu already holds the alerts channel open for the whole session.
const alertsTile = computed<TileState>(() => {
  const refusal = liveStats.subscriptionRefusals.alerts_summary
  if (refusal) return { kind: 'failed', reason: refusal }
  const summary = liveStats.alertsSummary
  if (summary === null) return { kind: 'loading' }
  if (!summary.evaluation_reachable) {
    return { kind: 'value', value: summary.total, of: null, caption: 'Alert service unreachable: last known count', toneClass: TONE_WARN }
  }
  return {
    kind: 'value',
    value: summary.total,
    of: null,
    caption: summary.total === 0
      ? 'No active alerts'
      : `${summary.critical} critical, ${summary.warning} warning`,
    toneClass: summary.critical > 0 ? TONE_BAD : summary.total > 0 ? TONE_WARN : TONE_GOOD,
  }
})

const statusTiles = computed<{ title: string; testId: string; icon: Component; routeName: RouteName; state: TileState }[]>(() => [
  { title: 'Models serving', testId: 'models', icon: Box, routeName: RouteNames.Apis, state: modelsTile.value },
  { title: 'Servers connected', testId: 'servers', icon: Server, routeName: RouteNames.Servers, state: serversTile.value },
  { title: 'GPUs', testId: 'gpus', icon: Cpu, routeName: RouteNames.Servers, state: gpusTile.value },
  { title: 'Active alerts', testId: 'alerts', icon: Bell, routeName: RouteNames.Alerts, state: alertsTile.value },
])

// Usage: the Usage page's reads, for the last day. A refresh keeps the last answer shown.
const {
  tokenUsage,
  error: tokenUsageError,
  fetchTokenUsage,
  gpuPowerUsage,
  gpuPowerUsageError,
  fetchGpuPowerUsage,
} = useMonitoring()

// Recent events: the Status page's timeline, newest first as the control plane orders it.
const { timeline, timelineError, fetchTimeline } = useStatus()
const recentEvents = computed(() => (timeline.value?.events ?? []).slice(0, RECENT_EVENT_COUNT))

const selectedEvent = ref<TimelineEvent | null>(null)
const eventDialogOpen = ref(false)
function openEvent(event: TimelineEvent): void {
  selectedEvent.value = event
  eventDialogOpen.value = true
}

// Each read fills its own region; none waits for another.
function refresh(): void {
  void fetchTokenUsage(USAGE_DAYS)
  void fetchGpuPowerUsage(USAGE_DAYS)
  void fetchTimeline(USAGE_DAYS)
}

let refreshTimer: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  refresh()
  refreshTimer = setInterval(refresh, REFRESH_MILLISECONDS)
})
onUnmounted(() => {
  if (refreshTimer !== null) clearInterval(refreshTimer)
})
</script>
