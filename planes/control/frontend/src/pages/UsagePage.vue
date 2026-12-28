<template>
  <div class="space-y-6">
    <div class="flex items-center gap-2">
      <BarChart3 class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Usage</h1>
      <div class="ml-auto flex items-center gap-2">
        <span v-if="tokenUsage?.timezone" class="text-[10px] text-muted-foreground font-mono">{{ tokenUsage.timezone }}</span>
        <ViewDaysTabs v-model="viewDays" />
        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <button
              class="control inline-flex items-center justify-center px-2 h-8"
              title="More options"
            >
              <Menu class="h-4 w-4" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="min-w-[160px]">
            <DropdownMenuSub v-model:open="showSubOpen">
              <DropdownMenuSubTrigger class="text-xs cursor-pointer">
                Show
              </DropdownMenuSubTrigger>
              <DropdownMenuPortal>
                <DropdownMenuSubContent class="min-w-[160px]">
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="showKvCache = !showKvCache"
                  >
                    <Check v-if="showKvCache" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    KV Cache
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="showUnsuccessfulRequests = !showUnsuccessfulRequests"
                  >
                    <Check v-if="showUnsuccessfulRequests" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    Unsuccessful requests
                  </DropdownMenuItem>
                  <DropdownMenuSeparator class="my-1" />
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="showSystemKeys = !showSystemKeys"
                  >
                    <Check v-if="showSystemKeys" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    System Keys
                  </DropdownMenuItem>
                </DropdownMenuSubContent>
              </DropdownMenuPortal>
            </DropdownMenuSub>
            <DropdownMenuSeparator class="my-1" />
            <DropdownMenuSub v-model:open="unitsSubOpen">
              <DropdownMenuSubTrigger class="text-xs cursor-pointer">
                Units
              </DropdownMenuSubTrigger>
              <DropdownMenuPortal>
                <DropdownMenuSubContent class="min-w-[140px]">
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="computeUnits = false"
                  >
                    <Check v-if="!computeUnits" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    Tokens
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="computeUnits = true"
                  >
                    <Check v-if="computeUnits" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    Compute Units
                  </DropdownMenuItem>
                </DropdownMenuSubContent>
              </DropdownMenuPortal>
            </DropdownMenuSub>
            <DropdownMenuSeparator class="my-1" />
            <DropdownMenuSub v-model:open="yAxisSubOpen">
              <DropdownMenuSubTrigger class="text-xs cursor-pointer">
                Y Axis
              </DropdownMenuSubTrigger>
              <DropdownMenuPortal>
                <DropdownMenuSubContent class="min-w-[140px]">
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="logScale = false"
                  >
                    <Check v-if="!logScale" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    Linear
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="logScale = true"
                  >
                    <Check v-if="logScale" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    Log
                  </DropdownMenuItem>
                </DropdownMenuSubContent>
              </DropdownMenuPortal>
            </DropdownMenuSub>
          </DropdownMenuContent>
        </DropdownMenu>
        <button
          class="control inline-flex items-center justify-center px-2.5 h-8 disabled:pointer-events-none disabled:opacity-50"
          :disabled="loading"
          @click="refresh"
        >
          <RefreshCw class="h-4 w-4" :class="{ 'animate-spin': loading }" />
        </button>
      </div>
    </div>

    <div v-if="loading && !tokenUsage" class="text-center py-8 text-muted-foreground">
      <RefreshCw class="h-8 w-8 mx-auto mb-2 animate-spin" />
      Loading monitoring data...
    </div>

    <div v-else-if="error" class="flex items-start gap-3 p-4 rounded-lg border border-destructive/50 bg-destructive/10">
      <AlertCircle class="h-6 w-6 text-destructive flex-shrink-0" />
      <div>
        <div class="font-medium text-destructive">Failed to load monitoring data</div>
        <div class="text-sm text-muted-foreground">{{ error }}</div>
      </div>
    </div>

    <div class="space-y-6" :class="{ 'opacity-40 pointer-events-none transition-opacity duration-200': loading && tokenUsage }">
      <!-- The unsuccessful requests feed the breakdown rows of both sections, so the
           fetch error is reported once here, above them. -->
      <div v-if="unsuccessfulRequestsTimelineError" class="text-xs text-destructive">
        Failed to load unsuccessful requests: {{ unsuccessfulRequestsTimelineError }}
      </div>

      <div v-if="tokenUsage || passthroughRequestUsage || gpuPowerUsage" class="space-y-4">
          <div v-if="tokenUsage" class="surface space-y-1 p-4">
            <TokenUsageBar
              label="LLMs"
              :days="tokenUsage.by_type.days"
              :segment-minutes="tokenUsage.segment_minutes"
              :log-scale="logScale"
              :compute-units="computeUnits"
              show-in-flight
            />
            <KvCacheUsageBar
              v-if="showKvCache && kvCacheUtilization"
              :days="kvCacheUtilization.days"
              :segment-minutes="kvCacheUtilization.segment_minutes"
            />
            <div v-else-if="kvCacheUtilizationError" class="text-xs text-destructive">
              Failed to load KV cache data: {{ kvCacheUtilizationError }}
            </div>
            <UnsuccessfulRequestsBar
              v-if="showUnsuccessfulRequests"
              :series="unsuccessfulRequestsTimeline?.llm.total ?? buildEmptySeries(tokenUsage.by_type.days)"
              :segment-minutes="unsuccessfulRequestsTimeline?.segment_minutes ?? tokenUsage.segment_minutes"
              :state="unsuccessfulRequestsState"
              :log-scale="logScale"
            />
          </div>

          <div v-if="passthroughRequestUsage" class="surface space-y-1 p-4">
            <PassthroughRequestBar
              label="Non-LLMs"
              :days="passthroughRequestUsage.by_status.days"
              :segment-minutes="passthroughRequestUsage.segment_minutes"
              :log-scale="logScale"
              :status2xx="passthroughRequestUsage.by_status.status_2xx"
              :status4xx="passthroughRequestUsage.by_status.status_4xx"
              :status5xx="passthroughRequestUsage.by_status.status_5xx"
              show-in-flight
            />
            <UnsuccessfulRequestsBar
              v-if="showUnsuccessfulRequests"
              :series="unsuccessfulRequestsTimeline?.passthrough.total ?? buildEmptySeries(passthroughRequestUsage.by_status.days)"
              :segment-minutes="unsuccessfulRequestsTimeline?.segment_minutes ?? passthroughRequestUsage.segment_minutes"
              :state="unsuccessfulRequestsState"
              :log-scale="logScale"
            />
          </div>

          <div v-if="gpuPowerUsage" class="surface space-y-1 p-4">
            <GpuPowerBar
              label="Energy"
              :days="gpuPowerUsage.days"
              :segment-minutes="gpuPowerUsage.segment_minutes"
              :log-scale="logScale"
              :gpu-count="gpuCount"
            />
          </div>

          <div class="pt-6">
            <div class="flex items-center justify-between mb-6">
              <h2 class="text-2xl font-semibold">{{ breakdownView === 'model' ? 'Breakdown by Model' : 'Breakdown by API gateway key' }}</h2>
              <!-- Global breakdown toggle: drives the row grouping of BOTH
                   the LLM and passthrough rows below (passthrough "models" are paths). -->
              <Tabs
                :model-value="breakdownView"
                @update:model-value="(value) => (breakdownView = value as UsageBreakdownView)"
              >
                <TabsList data-testid="usage-breakdown-tabs">
                  <TabsTrigger value="model">Model</TabsTrigger>
                  <TabsTrigger value="api_key">API gateway key</TabsTrigger>
                </TabsList>
              </Tabs>
            </div>

            <div class="space-y-4">
              <template v-if="tokenUsage">
                <template v-if="breakdownView === 'model'">
                  <div v-for="model in sortedLlmModelRows" :key="`llm-model-${model.routing_model_id}`" class="surface space-y-1 p-4">
                    <TokenUsageBar
                      :label="`LLM: ${model.routing_model_id}`"
                      :days="model.days"
                      :segment-minutes="tokenUsage.segment_minutes"
                      :log-scale="logScale"
                      :compute-units="computeUnits"
                    />
                    <KvCacheUsageBar
                      v-if="showKvCache && kvCacheUtilization && kvCacheUtilizationByModel[model.routing_model_id]"
                      :days="kvCacheUtilizationByModel[model.routing_model_id].days"
                      :segment-minutes="kvCacheUtilization.segment_minutes"
                    />
                    <PrefixCacheHitRateLine
                      v-if="showKvCache"
                      :figures="prefixCacheHitRateByModel[model.routing_model_id]"
                      :answered="prefixCacheHitRate !== null"
                      :error="prefixCacheHitRateError"
                    />
                    <UnsuccessfulRequestsBar
                      v-if="showUnsuccessfulRequests"
                      :series="unsuccessfulByLlmModel[model.routing_model_id] ?? buildEmptySeries(model.days)"
                      :segment-minutes="unsuccessfulRequestsTimeline?.segment_minutes ?? tokenUsage.segment_minutes"
                      :state="unsuccessfulRequestsState"
                      :log-scale="logScale"
                    />
                  </div>
                </template>
                <template v-else-if="breakdownView === 'api_key'">
                  <div v-for="entry in sortedLlmApiKeyRows" :key="`llm-key-${entry.api_gateway_key_name}`" class="surface space-y-1 p-4">
                    <TokenUsageBar
                      :label="`LLM: ${entry.api_gateway_key_name}`"
                      :days="entry.days"
                      :segment-minutes="tokenUsage.segment_minutes"
                      :log-scale="logScale"
                      :compute-units="computeUnits"
                    />
                    <UnsuccessfulRequestsBar
                      v-if="showUnsuccessfulRequests"
                      :series="unsuccessfulByLlmKey[entry.api_gateway_key_name] ?? buildEmptySeries(entry.days)"
                      :segment-minutes="unsuccessfulRequestsTimeline?.segment_minutes ?? tokenUsage.segment_minutes"
                      :state="unsuccessfulRequestsState"
                      :log-scale="logScale"
                    />
                  </div>
                </template>
              </template>

              <!-- The global toggle's 'model' view maps to routing-model rows here:
                   non-LLM traffic is addressed by the model name at the head of the
                   path, so the routing model is also the path prefix a client typed. -->
              <template v-if="passthroughRequestUsage">
                <template v-if="breakdownView === 'model'">
                  <div v-for="entry in sortedPassthroughModelRows" :key="`passthrough-model-${entry.routing_model_id}`" class="surface space-y-1 p-4">
                    <PassthroughRequestBar
                      :label="`Non-LLM: ${entry.routing_model_id}`"
                      :days="entry.days"
                      :segment-minutes="passthroughRequestUsage.segment_minutes"
                      :log-scale="logScale"
                      :status2xx="entry.status_2xx"
                      :status4xx="entry.status_4xx"
                      :status5xx="entry.status_5xx"
                    />
                    <UnsuccessfulRequestsBar
                      v-if="showUnsuccessfulRequests"
                      :series="unsuccessfulByPassthroughModel[entry.routing_model_id] ?? buildEmptySeries(entry.days)"
                      :segment-minutes="unsuccessfulRequestsTimeline?.segment_minutes ?? passthroughRequestUsage.segment_minutes"
                      :state="unsuccessfulRequestsState"
                      :log-scale="logScale"
                    />
                  </div>
                </template>
                <template v-else-if="breakdownView === 'api_key'">
                  <div v-for="entry in sortedPassthroughApiKeyRows" :key="`passthrough-key-${entry.api_gateway_key_name}`" class="surface space-y-1 p-4">
                    <PassthroughRequestBar
                      :label="`Non-LLM: ${entry.api_gateway_key_name}`"
                      :days="entry.days"
                      :segment-minutes="passthroughRequestUsage.segment_minutes"
                      :log-scale="logScale"
                      :status2xx="entry.status_2xx"
                      :status4xx="entry.status_4xx"
                      :status5xx="entry.status_5xx"
                    />
                    <UnsuccessfulRequestsBar
                      v-if="showUnsuccessfulRequests"
                      :series="unsuccessfulByPassthroughKey[entry.api_gateway_key_name] ?? buildEmptySeries(entry.days)"
                      :segment-minutes="unsuccessfulRequestsTimeline?.segment_minutes ?? passthroughRequestUsage.segment_minutes"
                      :state="unsuccessfulRequestsState"
                      :log-scale="logScale"
                    />
                  </div>
                </template>
              </template>
            </div>
          </div>
      </div>

      <div v-if="passthroughRequestUsageError" class="flex items-start gap-3 p-4 rounded-lg border border-destructive/50 bg-destructive/10">
        <AlertCircle class="h-6 w-6 text-destructive flex-shrink-0" />
        <div>
          <div class="font-medium text-destructive">Failed to load non-LLM API request data</div>
          <div class="text-sm text-muted-foreground">{{ passthroughRequestUsageError }}</div>
        </div>
      </div>

      <div v-if="gpuPowerUsageError" class="flex items-start gap-3 p-4 rounded-lg border border-destructive/50 bg-destructive/10">
        <AlertCircle class="h-6 w-6 text-destructive flex-shrink-0" />
        <div>
          <div class="font-medium text-destructive">Failed to load GPU power data</div>
          <div class="text-sm text-muted-foreground">{{ gpuPowerUsageError }}</div>
        </div>
      </div>
    </div>

  </div>
</template>

<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import { BarChart3, RefreshCw, AlertCircle, Check, Menu } from 'lucide-vue-next'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import ViewDaysTabs from '@/components/ViewDaysTabs.vue'
import {
  DropdownMenu,
  DropdownMenuPortal,
  DropdownMenuTrigger,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
} from '@/components/ui/dropdown-menu'
import DropdownMenuSub from '@/components/ui/dropdown-menu/DropdownMenuSub.vue'
import DropdownMenuSubContent from '@/components/ui/dropdown-menu/DropdownMenuSubContent.vue'
import DropdownMenuSubTrigger from '@/components/ui/dropdown-menu/DropdownMenuSubTrigger.vue'
import TokenUsageBar from '@/components/TokenUsageBar.vue'
import PassthroughRequestBar from '@/components/PassthroughRequestBar.vue'
import GpuPowerBar from '@/components/GpuPowerBar.vue'
import KvCacheUsageBar from '@/components/KvCacheUsageBar.vue'
import PrefixCacheHitRateLine from '@/components/PrefixCacheHitRateLine.vue'
import UnsuccessfulRequestsBar from '@/components/UnsuccessfulRequestsBar.vue'
import { provideHoverSync } from '@/composables/useHoverSync'
import { useMonitoring, type UnsuccessfulRequestsSeries } from '@/composables/useMonitoring'
import { useViewDays } from '@/composables/useViewDays'
import { useUsageBreakdownView, type UsageBreakdownView } from '@/composables/useUsageBreakdownView'
import { useLiveStream } from '@/stores/liveStats'

provideHoverSync()

// The Energy chart sums every GPU in the inference plane, so its y-axis floor
// is the fleet's GPU count -- every compute device the inference nodes reported,
// not one machine's. The inventory the control plane pushes carries it; GPU
// hardware is static, so this is read, not polled.
const liveStats = useLiveStream('inference_node_inventory')
const gpuCount = computed(() =>
  Object.values(liveStats.inferenceNodeInventory?.inference_nodes_by_id ?? {}).reduce(
    (total, entry) =>
      total + Object.values(entry.overview.hardware_inventory?.compute_devices_by_id ?? {})
        .filter(device => device.kind === 'gpu').length,
    0,
  ),
)

const viewDays = useViewDays()
const breakdownView = useUsageBreakdownView()
const logScale = ref(false)
// CU on by default: compute units (decode x5) approximate real GPU effort
// better than raw token counts, so it is the more honest default view.
const computeUnits = ref(false)
const unitsSubOpen = ref(false)
const yAxisSubOpen = ref(false)
const showSubOpen = ref(false)
const showKvCache = ref(true)
const showUnsuccessfulRequests = ref(true)
// System keys (the 'service-' names the control plane gives the keys it creates
// for its own smoke test and playground) are hidden by default; the Show >
// System Keys menu item reveals them, mirroring the /apis page behavior.
const showSystemKeys = ref(false)
const {
  tokenUsage,
  loading,
  error,
  fetchTokenUsage,
  passthroughRequestUsage,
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
  prefixCacheHitRate,
  prefixCacheHitRateError,
  fetchPrefixCacheHitRate,
} = useMonitoring()

const unsuccessfulByLlmModel = computed(() =>
  Object.fromEntries((unsuccessfulRequestsTimeline.value?.llm.by_routing_model_id ?? []).map(e => [e.routing_model_id, e])),
)
const unsuccessfulByLlmKey = computed(() =>
  Object.fromEntries((unsuccessfulRequestsTimeline.value?.llm.by_api_gateway_key_name ?? []).map(e => [e.api_gateway_key_name, e])),
)
const unsuccessfulByPassthroughModel = computed(() =>
  Object.fromEntries((unsuccessfulRequestsTimeline.value?.passthrough.by_routing_model_id ?? []).map(e => [e.routing_model_id, e])),
)
const unsuccessfulByPassthroughKey = computed(() =>
  Object.fromEntries((unsuccessfulRequestsTimeline.value?.passthrough.by_api_gateway_key_name ?? []).map(e => [e.api_gateway_key_name, e])),
)

const unsuccessfulRequestsState = computed<'loading' | 'failed' | 'ready'>(() => {
  if (unsuccessfulRequestsTimeline.value) return 'ready'
  return unsuccessfulRequestsTimelineError.value ? 'failed' : 'loading'
})

const kvCacheUtilizationByModel = computed(() =>
  Object.fromEntries((kvCacheUtilization.value?.by_model ?? []).map(e => [e.routing_model_id, e])),
)

const prefixCacheHitRateByModel = computed(() =>
  Object.fromEntries((prefixCacheHitRate.value?.by_model ?? []).map(e => [e.routing_model_id, e])),
)

// Minimal structural shape shared by TokenDayData and PassthroughRequestDayData;
// only the grid dimensions matter here, not the segment payload.
interface SegmentDayGrid {
  date: string
  start_segment: number
  segments: unknown[]
}

// The grid without counts: drawn while the lane loads, and for a model or key the two
// reads do not both know (each covers its own moment).
function buildEmptySeries(sourceDays: SegmentDayGrid[]): UnsuccessfulRequestsSeries {
  return {
    total_requests: 0,
    unsuccessful_requests: 0,
    unsuccessful_percent: null,
    unsuccessful_requests_by_reason: [],
    days: sourceDays.map(day => ({
      date: day.date,
      start_segment: day.start_segment,
      segments: day.segments.map(() => ({
        total_requests: 0,
        unsuccessful_requests: 0,
        unsuccessful_percent: null,
        unsuccessful_requests_by_reason: {},
      })),
    })),
  }
}

// Row ordering: model view lists LLMs alphabetically, then non-LLM models
// alphabetically. API-key view lists operator keys first (alphabetical), then the
// platform's own service keys (the 'service-' names the control plane gives them) at
// the bottom, alphabetical.
function compareApiGatewayKeyNames(a: string, b: string): number {
  const aService = a.startsWith('service-')
  const bService = b.startsWith('service-')
  if (aService !== bService) return aService ? 1 : -1
  return a.localeCompare(b)
}

const sortedLlmModelRows = computed(() =>
  [...(tokenUsage.value?.by_model ?? [])].sort((a, b) => a.routing_model_id.localeCompare(b.routing_model_id)),
)
const sortedPassthroughModelRows = computed(() =>
  [...(passthroughRequestUsage.value?.by_routing_model_id ?? [])].sort((a, b) => a.routing_model_id.localeCompare(b.routing_model_id)),
)
const sortedLlmApiKeyRows = computed(() =>
  [...(tokenUsage.value?.by_api_gateway_key_name ?? [])]
    .filter(entry => showSystemKeys.value || !entry.api_gateway_key_name.startsWith('service-'))
    .sort((a, b) => compareApiGatewayKeyNames(a.api_gateway_key_name, b.api_gateway_key_name)),
)
// Non-LLM traffic shows the platform's service keys similarly: hidden-by-default,
// revealed via the Show > System Keys menu item.
const sortedPassthroughApiKeyRows = computed(() =>
  [...(passthroughRequestUsage.value?.by_api_gateway_key_name ?? [])]
    .filter(entry => showSystemKeys.value || !entry.api_gateway_key_name.startsWith('service-'))
    .sort((a, b) => compareApiGatewayKeyNames(a.api_gateway_key_name, b.api_gateway_key_name)),
)

watch(viewDays, (v) => {
  void fetchTokenUsage(v)
  void fetchPassthroughRequestUsage(v)
  void fetchGpuPowerUsage(v)
  void fetchUnsuccessfulRequestsTimeline(v)
  void fetchKvCacheUtilization(v)
  void fetchPrefixCacheHitRate(v)
}, { immediate: true })

function refresh() {
  void fetchTokenUsage(viewDays.value)
  void fetchPassthroughRequestUsage(viewDays.value)
  void fetchGpuPowerUsage(viewDays.value)
  void fetchUnsuccessfulRequestsTimeline(viewDays.value)
  void fetchKvCacheUtilization(viewDays.value)
  void fetchPrefixCacheHitRate(viewDays.value)
}
</script>
