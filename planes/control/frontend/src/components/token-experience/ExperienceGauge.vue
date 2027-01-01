<script setup lang="ts">
import { computed } from 'vue'
import { bandFor, format, position, scales, type Metric, type Spread } from './measurements'

const props = defineProps<{ metric: Metric; spread: Spread | null }>()
const scale = computed(() => scales[props.metric])
const band = computed(() => props.spread && bandFor(scale.value, props.spread.p50))

function point(value: number, radius = 74) {
  const angle = Math.PI * (1 - position(scale.value, value))
  return { x: 105 + radius * Math.cos(angle), y: 100 - radius * Math.sin(angle) }
}

function arc(from: number, to: number) {
  const [a, b] = [point(from), point(to)].sort((p, q) => p.x - q.x)
  return `M ${a.x} ${a.y} A 74 74 0 0 1 ${b.x} ${b.y}`
}
</script>

<template>
  <div class="flex flex-col items-center justify-center gap-1 py-3 text-center">
    <h2 class="text-sm font-semibold">{{ scale.heading }}</h2>
    <svg viewBox="0 0 210 110" class="w-48 max-w-full" aria-hidden="true">
      <path v-for="(range, index) in scale.bands" :key="range.from"
        :d="arc(range.from, scale.bands[index + 1]?.from ?? scale.max)"
        :class="range.tone" fill="none" stroke="currentColor" stroke-width="13" opacity=".32" />
      <text v-for="tick in scale.ticks" :key="tick" v-bind="point(tick, 92)"
        class="fill-current font-mono text-[10px]" text-anchor="middle" dy="3">{{ tick }}</text>
      <g v-if="spread && band">
        <path :d="arc(spread.p10, spread.p90)" :class="band.tone" fill="none" stroke="currentColor" stroke-width="13" />
        <line x1="105" y1="100" :x2="point(spread.p50, 82).x" :y2="point(spread.p50, 82).y"
          stroke="currentColor" stroke-width="3" stroke-linecap="round" />
        <circle cx="105" cy="100" r="5" fill="currentColor" />
      </g>
    </svg>
    <div class="font-mono leading-none">
      <strong class="text-2xl font-medium">{{ spread ? format(spread.p50) : 'N/A' }}</strong>
      <span class="ml-1 text-xs">{{ scale.unit }}</span>
    </div>
    <div class="text-xs font-semibold" :class="band?.tone">{{ band?.label ?? 'No measured calls' }}</div>
    <div class="text-[11px] text-foreground/75">
      <span class="font-mono">p10 {{ format(spread?.p10 ?? null) }} · p90 {{ format(spread?.p90 ?? null) }}</span>
    </div>
  </div>
</template>
