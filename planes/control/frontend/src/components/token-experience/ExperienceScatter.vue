<script setup lang="ts">
import { computed, ref } from 'vue'
import { useElementSize } from '@vueuse/core'
import { bandFor, focusedSeries, inFocus, type DeploymentFocus, position, scales, type Metric, type TokenExperience } from './measurements'
import RequestDetails from './RequestDetails.vue'

const props = defineProps<{ metric: Metric; data: TokenExperience; focus?: DeploymentFocus | null }>()
const host = ref<HTMLElement>()
const { width } = useElementSize(host)
const scale = computed(() => scales[props.metric])
const now = computed(() => Date.parse(props.data.as_of))
const minutes = computed(() => props.data.summary_seconds / 60)
const ticks = computed(() => Array.from({ length: 6 }, (_, i) => minutes.value * (5 - i) / 5))
const height = 214
const top = 10
const bottom = height - 25
const left = 42
const right = computed(() => Math.max(left + 30, width.value - (width.value > 500 ? 136 : 13)))
const x = (ms: number) => left + (right.value - left) * (1 - (now.value - ms) / (props.data.summary_seconds * 1000))
const samples = computed(() => props.data.requests.filter(row => row.ended_at !== null &&
  row.decode_tokens_per_second !== null && row.time_to_first_token_seconds !== null)
  .sort((a, b) => Date.parse(a.ended_at!) - Date.parse(b.ended_at!)))
const max = computed(() => Math.max(scale.value.max, ...samples.value.map(row => row[props.metric]! * 1.1)))
const y = (value: number) => bottom - (bottom - top) * position(scale.value, value, max.value)
const bands = computed(() => scale.value.bands.map((band, i) => {
  const a = y(band.from)
  const b = y(scale.value.bands[i + 1]?.from ?? max.value)
  return { ...band, y: Math.min(a, b), height: Math.abs(a - b) }
}))
const points = computed(() => samples.value.map(row => ({
  row, focused: inFocus(row, props.focus), x: x(Date.parse(row.ended_at!)), y: y(row[props.metric]!),
  radius: Math.min(7, 2.5 + Math.sqrt(row.output_tokens!) / 7),
  tone: bandFor(scale.value, row[props.metric]!).tone,
})))
// Paint the focused points last, keeping chronological order for keyboard navigation.
const painted = computed(() => props.focus
  ? [...points.value.filter(p => !p.focused), ...points.value.filter(p => p.focused)]
  : points.value)
const median = computed(() => {
  let last = 0
  return (focusedSeries(props.data, props.focus)?.medians ?? []).map(sample => {
    const at = Date.parse(sample.at)
    const command = at - last > 5000 ? 'M' : 'L'
    last = at
    return `${command}${x(at)},${y(sample[props.metric])}`
  }).join(' ')
})
const hovered = ref<string | null>(null)
const active = computed(() => points.value.find(p => p.row.request_id === hovered.value))
function leave(event: PointerEvent) {
  if (event.pointerType === 'mouse') hovered.value = null
}
function move(step: number) {
  const all = points.value
  const current = active.value ? all.indexOf(active.value) : all.length
  hovered.value = all[Math.max(0, Math.min(all.length - 1, current + step))]?.row.request_id ?? null
}
</script>

<template>
  <div ref="host" class="relative min-w-0 self-center focus-visible:outline-2"
    role="group" tabindex="0" :aria-label="`${scale.heading}, ${points.length} calls in ${minutes} minutes. Use left and right arrows to inspect.`"
    @keydown.left.prevent="move(-1)" @keydown.right.prevent="move(1)" @keydown.esc="hovered = null"
    @blur="hovered = null" @pointerleave="hovered = null">
    <svg :height="height" width="100%" class="font-mono text-[10px]" aria-hidden="true">
      <g v-for="band in bands" :key="band.from" :class="band.tone" fill="currentColor">
        <rect :x="left" :width="right - left" :y="band.y" :height="band.height" opacity=".095" />
        <rect :x="right + 5" width="3" :y="band.y + 1" :height="Math.max(0, band.height - 2)" />
        <text v-if="width > 500 && band.height > 11" class="font-sans text-[11px] font-medium"
          :x="right + 14" :y="band.y + band.height / 2" dy="3.5">{{ band.label }}</text>
      </g>
      <g v-for="tick in scale.ticks" :key="tick">
        <line :x1="left" :x2="right" :y1="y(tick)" :y2="y(tick)" stroke="currentColor" opacity=".13" />
        <text :x="left - 7" :y="y(tick)" text-anchor="end" dy="3" fill="currentColor" opacity=".8">{{ tick }}</text>
      </g>
      <g v-for="minute in ticks" :key="minute" :transform="`translate(${x(now - minute * 60000)},0)`">
        <line :y1="top" :y2="bottom" stroke="currentColor" stroke-dasharray="2 3" opacity=".18" />
        <text :y="height - 6" fill="currentColor" opacity=".8" text-anchor="middle">{{ minute ? '−' + minute + 'm' : 'now' }}</text>
      </g>
      <circle v-for="p in painted" :key="p.row.request_id" :cx="p.x" :cy="p.y" :r="p.radius"
        :class="p.tone" fill="currentColor" :fill-opacity="p.focused || p === active ? .76 : .12" stroke="transparent" stroke-width="5"
        @pointerleave="leave"
        @pointerenter="hovered = p.row.request_id" @click="hovered = p.row.request_id" />
      <g pointer-events="none">
        <path :d="median" fill="none" stroke="var(--card)" stroke-width="4" />
        <path :d="median" fill="none" stroke="currentColor" stroke-width="1.8" />
        <circle v-if="active" :cx="active.x" :cy="active.y" :r="active.radius + 2" fill="none" stroke="currentColor" stroke-width="2" />
        <text v-if="!points.length" :x="(left + right) / 2" :y="height / 2" text-anchor="middle" class="fill-current font-sans text-xs">No measured calls in {{ minutes }} minutes</text>
      </g>
    </svg>
    <div aria-live="polite">
      <RequestDetails v-if="active" class="top-2" :row="active.row" :now="now"
        :class="active.x > width / 2 ? 'left-0' : 'right-0'" />
    </div>
  </div>
</template>
