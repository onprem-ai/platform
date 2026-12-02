<template>
  <svg :viewBox="`0 0 ${SIZE} ${svgHeight}`" class="w-full">
    <!-- Grid rings -->
    <polygon
      v-for="level in GRID_LEVELS"
      :key="level"
      :points="pentagonPoints(level)"
      fill="none"
      class="stroke-muted-foreground/35"
      stroke-width="1"
    />

    <!-- Axis lines -->
    <line
      v-for="(_, i) in categories"
      :key="'axis-' + i"
      :x1="CENTER"
      :y1="CENTER"
      :x2="vertexAt(i, 1.0).x"
      :y2="vertexAt(i, 1.0).y"
      class="stroke-muted-foreground/35"
      stroke-width="1"
    />

    <!-- Data polygons (one per series, back-to-front) -->
    <polygon
      v-for="(s, si) in series"
      :key="'poly-' + si"
      :points="seriesPoints(s.scores)"
      :fill="s.color"
      fill-opacity="0.10"
      :stroke="s.color"
      stroke-width="1.5"
    />

    <!-- Data dots -->
    <template v-for="(s, si) in series" :key="'dots-' + si">
      <circle
        v-for="(score, ci) in s.scores"
        :key="ci"
        :cx="vertexAt(ci, score / 100).x"
        :cy="vertexAt(ci, score / 100).y"
        r="5"
        :fill="s.color"
        fill-opacity="0.85"
        class="cursor-default"
      >
        <title>{{ s.label }}, {{ categories[ci] }}: {{ score.toFixed(1) }}%</title>
      </circle>
    </template>

    <!-- Axis labels (with spread indicator in comparison mode) -->
    <text
      v-for="(cat, i) in categories"
      :key="'label-' + i"
      :x="labelPosition(i).x"
      :y="labelPosition(i).y"
      :text-anchor="labelAnchor(i)"
      :dominant-baseline="labelBaseline(i)"
      class="text-[13px] font-mono font-medium"
      :class="[
        spreadHighlighted(i) ? 'fill-orange-500' : 'fill-muted-foreground',
        categoryDescriptions?.[cat] ? 'cursor-help' : '',
      ]"
    >
      {{ cat }}{{ spreadText(i) }}
      <title v-if="categoryDescriptions?.[cat]">{{ categoryDescriptions[cat] }}</title>
    </text>

    <!-- Legend (only when multiple series) -->
    <template v-if="series.length > 1">
      <g v-for="(s, si) in series" :key="'legend-' + si" :transform="`translate(${legendX(si)}, ${legendY})`">
        <rect width="12" height="12" rx="2" :fill="s.color" fill-opacity="0.7" />
        <text x="18" y="10" class="fill-muted-foreground text-[11px] font-mono">{{ s.label }}</text>
      </g>
    </template>
  </svg>
</template>

<script setup lang="ts">
import { computed } from 'vue'

interface RadarSeries {
  label: string
  scores: number[]
  color: string
}

const props = defineProps<{
  series: RadarSeries[]
  categories: string[]
  categoryDescriptions?: Record<string, string>
}>()

const SIZE = 320
const CENTER = SIZE / 2
const RADIUS = 120
const GRID_LEVELS = [0.25, 0.5, 0.75, 1.0]
const SPREAD_HIGHLIGHT_THRESHOLD = 15

const axisCount = computed(() => props.categories.length)

const svgHeight = computed(() =>
  props.series.length > 1 ? SIZE + 30 : SIZE
)

const legendY = SIZE + 8

function legendX(seriesIndex: number): number {
  const totalItems = props.series.length
  const itemWidth = 130
  const totalWidth = totalItems * itemWidth
  const startX = (SIZE - totalWidth) / 2
  return startX + seriesIndex * itemWidth
}

function vertexAt(index: number, scale: number): { x: number; y: number } {
  const angle = (2 * Math.PI * index) / axisCount.value - Math.PI / 2
  return {
    x: CENTER + RADIUS * scale * Math.cos(angle),
    y: CENTER + RADIUS * scale * Math.sin(angle),
  }
}

function pentagonPoints(scale: number): string {
  return Array.from({ length: axisCount.value }, (_, i) => {
    const p = vertexAt(i, scale)
    return `${p.x},${p.y}`
  }).join(' ')
}

function seriesPoints(scores: number[]): string {
  return scores.map((s, i) => {
    const p = vertexAt(i, s / 100)
    return `${p.x},${p.y}`
  }).join(' ')
}

function labelPosition(index: number): { x: number; y: number } {
  return vertexAt(index, 1.15)
}

function labelAnchor(index: number): string {
  const x = labelPosition(index).x
  if (Math.abs(x - CENTER) < 5) return 'middle'
  return x < CENTER ? 'end' : 'start'
}

function labelBaseline(index: number): string {
  const y = labelPosition(index).y
  if (y < CENTER - 10) return 'auto'
  if (y > CENTER + 10) return 'hanging'
  return 'middle'
}

const categorySpread = computed(() => {
  if (props.series.length < 2) return props.categories.map(() => 0)
  return props.categories.map((_, ci) => {
    const scores = props.series.map(s => s.scores[ci] ?? 0)
    return Math.max(...scores) - Math.min(...scores)
  })
})

function spreadText(categoryIndex: number): string {
  if (props.series.length < 2) return ''
  const spread = categorySpread.value[categoryIndex]
  if (spread < 1) return ''
  return ` Δ${spread.toFixed(0)}%`
}

function spreadHighlighted(categoryIndex: number): boolean {
  if (props.series.length < 2) return false
  return categorySpread.value[categoryIndex] >= SPREAD_HIGHLIGHT_THRESHOLD
}
</script>
