<script setup lang="ts">
import { computed, useId } from 'vue'
import { smartRound } from '@/utils/formatTokenCount'
import { bandFor, format, position, scales, type Metric, type Spread } from './measurements'

const props = defineProps<{ metric: Metric; spread: Spread | null }>()
const scale = computed(() => scales[props.metric])
const band = computed(() => props.spread && bandFor(scale.value, props.spread.p50))
const gradient = useId()
const label = useId()
const radius = 74
const sweep = 220
const angle = (fraction: number) => (fraction - 0.5) * sweep
function point(fraction: number, r = radius) {
  const radians = angle(fraction) * Math.PI / 180
  return { x: 108 + r * Math.sin(radians), y: 98 - r * Math.cos(radians) }
}
const start = point(0)
const end = point(1)
const arc = `M ${start.x} ${start.y} A ${radius} ${radius} 0 1 1 ${end.x} ${end.y}`

// Place each colour at the middle of its band on the logarithmic scale.
// The first-token scale runs from the longest wait to the shortest.
const stops = computed(() => scale.value.bands.map((range, i) => {
  const left = position(scale.value, range.from)
  const right = position(scale.value, scale.value.bands[i + 1]?.from ?? scale.value.max)
  return { tone: range.tone, offset: (point((left + right) / 2).x - 108 + radius) / (2 * radius) }
}).sort((a, b) => a.offset - b.offset))

// Subdivide the spaces between labelled values so the longer marks line up
// with those values, including on the reversed first-token dial.
const ticks = computed(() => scale.value.ticks.map(value => ({
  value, fraction: position(scale.value, value),
})))
const markings = computed(() => ticks.value.flatMap(({ fraction }, i) => {
  const step = (ticks.value[i + 1]?.fraction ?? fraction) - fraction
  const count = Math.max(1, Math.round(Math.abs(step) * 50))
  return Array.from({ length: count }, (_, j) => ({
    rotation: angle(fraction + step * j / count), major: j === 0,
  }))
}))

const range = computed(() => {
  if (!props.spread) return null
  const lower = position(scale.value, props.spread.p10)
  const upper = position(scale.value, props.spread.p90)
  return {
    start: Math.min(lower, upper) * 100,
    length: Math.abs(upper - lower) * 100,
    angle: angle(position(scale.value, props.spread.p50)),
  }
})

function gaugeValue(value: number | undefined): string {
  if (value === undefined) return '-'
  // Preserve hundredths for subsecond waits.
  return value < 1 ? format(value) : smartRound(value)
}
const value = computed(() => gaugeValue(props.spread?.p50))
</script>

<template>
  <div role="group" :aria-labelledby="label" class="flex flex-col items-center justify-center gap-2 py-3 text-center">
    <h2 :id="label" class="text-sm font-semibold">{{ scale.heading }}</h2>
    <div class="relative w-[216px] max-w-full">
      <svg viewBox="0 0 216 138" class="block w-full" aria-hidden="true">
        <defs>
          <linearGradient :id="gradient">
            <stop v-for="stop in stops" :key="stop.tone" :offset="stop.offset"
              :class="stop.tone" stop-color="currentColor" />
          </linearGradient>
        </defs>
        <g fill="none" stroke-width="12" stroke-linecap="round" :stroke="range ? 'url(#' + gradient + ')' : 'currentColor'">
          <path :d="arc" :opacity="range ? .3 : .1" />
          <path v-if="range" :d="arc" pathLength="100" class="spread"
            :stroke-dasharray="range.length + ' 100'" :stroke-dashoffset="-range.start" />
        </g>
        <g stroke="currentColor" stroke-width="1.2">
          <line v-for="mark in markings" :key="mark.rotation" x1="108" x2="108" y1="34"
            :opacity="mark.major ? .7 : .3" :y2="mark.major ? 40 : 37"
            :transform="`rotate(${mark.rotation} 108 98)`" />
        </g>
        <text v-for="tick in ticks" :key="tick.value" v-bind="point(tick.fraction, 93)"
          class="fill-current font-sans text-[11px] font-medium tabular-nums" opacity=".8"
          text-anchor="middle" :dx="(tick.fraction - 0.5) * 12" dy="3.5">{{ tick.value }}</text>
        <g v-if="range" class="marker" :style="{ transform: 'rotate(' + range.angle + 'deg)' }">
          <rect x="105.5" y="15" width="5" height="24" rx="2" fill="white"
            stroke="var(--foreground)" class="dark:stroke-card" stroke-width="3" paint-order="stroke" />
        </g>
      </svg>
      <div class="absolute inset-x-0 top-[45%] flex flex-col items-center gap-1 leading-none">
        <span class="sr-only">Median over the selected time window</span>
        <strong class="font-semibold leading-9 tracking-tight tabular-nums"
          :class="value.length > 5 ? 'text-2xl' : 'text-[36px]'">{{ value }}</strong>
        <span class="text-xs font-medium text-foreground/75">{{ scale.unit }}</span>
      </div>
    </div>
    <div class="text-xs font-semibold" :class="band?.tone">{{ band?.label ?? 'No measured calls' }}</div>
    <div class="flex items-center gap-3 text-xs tabular-nums">
      <span><span class="text-foreground/70">P10</span> {{ gaugeValue(spread?.p10) }}</span>
      <span class="h-3 border-l" aria-hidden="true" />
      <span><span class="text-foreground/70">P90</span> {{ gaugeValue(spread?.p90) }}</span>
    </div>
  </div>
</template>

<style scoped>
.marker { transform-origin: 108px 98px; }
@media (prefers-reduced-motion: no-preference) {
  .marker { transition: transform 350ms ease-out; }
  .spread { transition: stroke-dasharray 350ms ease-out, stroke-dashoffset 350ms ease-out; }
}
</style>
