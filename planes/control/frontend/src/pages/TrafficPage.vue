<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import { Gauge, Info, Loader2 } from 'lucide-vue-next'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { useLiveChartWindow } from '@/composables/useLiveChartWindow'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import DeploymentPicker from '@/components/token-experience/DeploymentPicker.vue'
import ExperienceGauge from '@/components/token-experience/ExperienceGauge.vue'
import { scatterWindow } from '@/components/token-experience/experience-scatter'
import ExperienceScatter from '@/components/token-experience/ExperienceScatter.vue'
import RequestTimeline from '@/components/token-experience/RequestTimeline.vue'
import { clock, focusedSeries, type DeploymentFocus, type Metric } from '@/components/token-experience/measurements'
import { useLiveStream, type ApiGatewaySparklinesSnapshot } from '@/stores/liveStats'

const metrics: Metric[] = ['decode_tokens_per_second', 'time_to_first_token_seconds']
const store = useLiveStream('api_gateway_sparklines')
const received = shallowRef<ApiGatewaySparklinesSnapshot | null>(null)
const data = computed(() => received.value?.token_experience)
const scatter = computed(() => data.value && scatterWindow(data.value))
const selection = shallowRef<DeploymentFocus | null>(null)
// null previews all deployments. undefined restores the committed selection.
const preview = shallowRef<DeploymentFocus | null>()
const focus = computed(() => preview.value === undefined ? selection.value : preview.value)
const summary = computed(() => data.value && focusedSeries(data.value, focus.value))
const { windowMinutes, windowMinutesChoices, selectWindowMinutes } = useLiveChartWindow(
  'api_gateway_sparklines', () => received.value,
)
const now = ref(Date.now())
const lastUpdate = ref(now.value)
const waiting = ref(true)
let timer: number
onMounted(() => {
  timer = window.setInterval(() => { now.value = Date.now() }, 1000)
})
onUnmounted(() => {
  window.clearInterval(timer)
  store.setTokenExperience(false)
})
store.setTokenExperience(true)
watch(() => store.apiGatewaySparklines, snapshot => {
  if (!snapshot) return
  waiting.value = false
  const next = snapshot.token_experience
  if (next && Date.parse(snapshot.generated_at) - Date.parse(next.as_of) < 8000) {
    lastUpdate.value = Date.now()
    received.value = snapshot
  }
})
const issue = computed(() => {
  const refusal = store.subscriptionRefusals.api_gateway_sparklines
  if (refusal) return refusal
  if (store.error) return store.error
  if (now.value - lastUpdate.value > 8000 || (!waiting.value && !data.value)) {
    return 'No recent request measurements. Check the API gateway on the APIs page.'
  }
  if (data.value && !store.connected) return 'Connection lost. Waiting to reconnect.'
  return null
})
const status = computed(() => {
  if (issue.value) return data.value ? 'Stale' : 'Unavailable'
  return 'Live'
})
</script>

<template>
  <div class="experience space-y-5">
    <header class="flex flex-wrap items-center gap-2">
      <Gauge class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Traffic</h1>
      <Popover>
        <PopoverTrigger as-child>
          <button class="inline-flex size-7 items-center justify-center" aria-label="How to read these charts"><Info class="size-4" /></button>
        </PopoverTrigger>
        <PopoverContent align="start" class="w-80 max-w-[90vw] space-y-2 text-sm">
          <strong>How to read the traffic charts</strong>
          <p>The timeline includes waiting, failed and non-streamed calls. A pink end marks a failure or cancellation, even after HTTP 200. Events can contain several tokens.</p>
          <p>The marker on each gauge shows the median over the selected time window. The bright arc spans the 10th to 90th percentiles. Better results sit on the right.</p>
          <p>Each dot is a successful call. Larger dots mean more output tokens. The line shows a 30-second median when at least three calls qualify.</p>
          <p>The wait ends when the gateway sees the first text, reasoning or tool event. Clients that request one JSON response still wait for the full answer. Speed uses the reported output tokens divided by the remaining time. Both plots require more than 0.2 seconds of generation and a token count.</p>
          <p>Hover over a service or replica, or use the arrow keys, to preview its traffic. Click or press Enter to keep the selection. Other requests stay visible at lower contrast.</p>
          <p>Point to a request or focus a chart and use the arrow keys.</p>
        </PopoverContent>
      </Popover>
      <div class="ml-auto flex flex-wrap items-center justify-end gap-3">
        <span v-if="data || issue" class="flex items-center gap-1.5 text-xs font-medium">
          <i class="size-2 rounded-full" :class="status === 'Live' ? 'bg-primary' : 'bg-muted-foreground'" />{{ status }}
          <span v-if="data" class="ml-1 font-mono text-foreground/75">{{ clock(Date.parse(data.as_of)) }} UTC</span>
        </span>
        <DeploymentPicker v-model="selection" :requests="data?.requests ?? []" @preview="preview = $event" />
        <Tabs v-if="windowMinutes !== null" :model-value="windowMinutes"
          @update:model-value="selectWindowMinutes(Number($event))">
          <TabsList aria-label="Traffic time window">
            <TabsTrigger v-for="minutes in windowMinutesChoices" :key="minutes" :value="minutes">
              {{ minutes }} min
            </TabsTrigger>
          </TabsList>
        </Tabs>
      </div>
    </header>
    <p v-if="issue" role="alert" class="rounded-md border bg-card p-3 text-sm">{{ issue }}</p>
    <p v-if="data?.truncated" role="status" class="text-sm">Partial window. Some request samples were missing or exceeded the reporting limit.</p>
    <template v-if="data && scatter">
      <RequestTimeline :data="data" :focus="focus" />
      <section class="overflow-hidden rounded-lg border bg-card shadow-card">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b px-4 py-3">
          <h2 class="font-semibold">User experience</h2>
          <div class="flex flex-wrap items-center gap-x-5 gap-y-1 text-xs text-foreground/80">
            <span>Gauges · {{ windowMinutes }} min median ({{ summary?.measured_requests ?? 0 }} measured)</span>
            <span class="flex items-center gap-1.5"><i class="size-2 rounded-full bg-current" />Request · last {{ windowMinutes }} min</span>
            <span class="flex items-center gap-1.5"><i class="w-5 border-t-2 border-current" />30 s median</span>
          </div>
        </div>
        <div v-for="metric in metrics" :key="metric" class="grid min-w-0 border-b last:border-b-0 lg:grid-cols-[228px_minmax(0,1fr)]">
          <ExperienceGauge :metric="metric" :spread="summary?.[metric] ?? null" class="lg:border-r" />
          <ExperienceScatter :focus="focus" :metric="metric" :window="scatter" :medians="summary?.medians" class="mx-3 my-3" />
        </div>
      </section>
    </template>
    <div v-else-if="!issue" class="flex justify-center py-20" role="status">
      <Loader2 class="size-5 animate-spin text-muted-foreground" aria-label="Loading traffic" />
    </div>
  </div>
</template>

<style>
.experience {
  --experience-slow: #b22343;
  --experience-low: #ab4607;
  --experience-mid: #855c02;
  --experience-high: #47721d;
  --experience-fast: #007655;
}
.dark .experience {
  --experience-slow: #ff818c;
  --experience-low: #ffac62;
  --experience-mid: #f6cd62;
  --experience-high: #a5e688;
  --experience-fast: #4ad8ad;
}
.experience .slow { color: var(--experience-slow); }
.experience .low { color: var(--experience-low); }
.experience .mid { color: var(--experience-mid); }
.experience .high { color: var(--experience-high); }
.experience .fast { color: var(--experience-fast); }
</style>
