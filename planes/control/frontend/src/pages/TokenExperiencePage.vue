<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import { Gauge, Info, Loader2, Pause, Play } from 'lucide-vue-next'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import ExperienceGauge from '@/components/token-experience/ExperienceGauge.vue'
import ExperienceScatter from '@/components/token-experience/ExperienceScatter.vue'
import RequestTimeline from '@/components/token-experience/RequestTimeline.vue'
import { clock, type TokenExperience, type Metric } from '@/components/token-experience/measurements'
import { useLiveStream } from '@/stores/liveStats'

const metrics: Metric[] = ['decode_tokens_per_second', 'time_to_first_token_seconds']
const store = useLiveStream('api_gateway_sparklines')
const received = shallowRef<TokenExperience | null>(null)
const paused = shallowRef<TokenExperience | null>(null)
const data = computed(() => paused.value ?? received.value)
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
    received.value = next
  }
})
const issue = computed(() => {
  const refusal = store.subscriptionRefusals.api_gateway_sparklines
  if (refusal) return refusal
  if (store.error) return store.error
  if (now.value - lastUpdate.value > 8000 || (!waiting.value && !received.value)) {
    return 'No recent request measurements. Check the API gateway on the APIs page.'
  }
  if (received.value && !store.connected) return 'Connection lost. Waiting to reconnect.'
  return null
})
const status = computed(() => {
  if (paused.value) return 'Paused'
  if (issue.value) return received.value ? 'Stale' : 'Unavailable'
  return 'Live'
})
</script>

<template>
  <div class="experience space-y-5">
    <header class="flex flex-wrap items-center gap-2">
      <Gauge class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Token experience</h1>
      <Popover>
        <PopoverTrigger as-child>
          <button class="inline-flex size-7 items-center justify-center" aria-label="How to read these charts"><Info class="size-4" /></button>
        </PopoverTrigger>
        <PopoverContent align="start" class="w-80 max-w-[90vw] space-y-2 text-sm">
          <strong>What one request experiences</strong>
          <p>The marker on each gauge shows the median over one minute. The bright arc spans the 10th to 90th percentiles. Better results sit on the right.</p>
          <p>Each dot is a successful call. Larger dots mean more output tokens. The line shows a 30-second median when at least three calls qualify.</p>
          <p>The wait ends when the gateway sees the first text, reasoning or tool event. With engine streaming enabled, a non-streaming client still waits for the full answer. Speed uses the reported output tokens divided by the remaining time. Both plots require more than 0.2 seconds of generation and a token count.</p>
          <p>The timeline includes waiting, failed and non-streamed calls. A pink end marks a failure or cancellation, even after HTTP 200. Events can contain several tokens.</p>
          <p>Point to a request or focus a chart and use the arrow keys. Pause to inspect a time range. Use Ctrl or Command with the wheel to zoom.</p>
        </PopoverContent>
      </Popover>
      <div class="ml-auto flex items-center gap-3">
        <span v-if="data || issue" class="flex items-center gap-1.5 text-xs font-medium">
          <i class="size-2 rounded-full" :class="status === 'Live' ? 'bg-primary' : 'bg-muted-foreground'" />{{ status }}
          <span v-if="data" class="ml-1 font-mono text-foreground/75">{{ clock(Date.parse(data.as_of)) }} UTC</span>
        </span>
        <button class="control inline-flex h-8 items-center gap-2 px-3 text-xs font-medium"
          :disabled="!data" :title="!data ? 'Requires a live measurement' : undefined" @click="paused = paused ? null : received">
          <component :is="paused ? Play : Pause" class="size-3.5" />{{ paused ? 'Resume' : 'Pause' }}
        </button>
      </div>
    </header>
    <p v-if="issue" role="alert" class="rounded-md border bg-card p-3 text-sm">{{ issue }}</p>
    <p v-if="data?.truncated" role="status" class="text-sm">Partial window. Some request samples were missing or exceeded the reporting limit.</p>
    <template v-if="data">
      <section class="overflow-hidden rounded-lg border bg-card shadow-card">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b px-4 py-3">
          <h2 class="font-semibold">Per request</h2>
          <div class="flex flex-wrap items-center gap-x-5 gap-y-1 text-xs text-foreground/80">
            <span>Gauges · 1 min median ({{ data.measured_requests }} measured)</span>
            <span class="flex items-center gap-1.5"><i class="size-2 rounded-full bg-current" />Request · last 5 min</span>
            <span class="flex items-center gap-1.5"><i class="w-5 border-t-2 border-current" />30 s median</span>
          </div>
        </div>
        <div v-for="metric in metrics" :key="metric" class="grid min-w-0 border-b last:border-b-0 lg:grid-cols-[228px_minmax(0,1fr)]">
          <ExperienceGauge :metric="metric" :spread="data[metric]" class="lg:border-r" />
          <ExperienceScatter :metric="metric" :data="data" class="mx-3 my-3" />
        </div>
      </section>
      <RequestTimeline :data="data" />
    </template>
    <div v-else-if="!issue" class="flex justify-center py-20" role="status">
      <Loader2 class="size-5 animate-spin text-muted-foreground" aria-label="Loading token experience" />
    </div>
  </div>
</template>

<style>
.experience .slow { color: #b22343; }
.experience .low { color: #ab4607; }
.experience .mid { color: #855c02; }
.experience .high { color: #47721d; }
.experience .fast { color: #007655; }
.dark .experience .slow { color: #ff818c; }
.dark .experience .low { color: #ffac62; }
.dark .experience .mid { color: #f6cd62; }
.dark .experience .high { color: #a5e688; }
.dark .experience .fast { color: #4ad8ad; }
</style>
