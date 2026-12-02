<script setup lang="ts">
import { computed } from 'vue'

// Custom SVG radar chart: unovis (our charting library) has no radar/spider
// component and the maintainers declined to add one (f5/unovis discussion
// #427), so this small hand-rolled polygon renderer fills the gap. One axis
// per metric series, one value polygon, scaled to the largest axis value.

export interface RadarAxis {
  label: string
  value: number
}

const props = defineProps<{
  axes: RadarAxis[]
  color: string
  formatValue: (value: number) => string
  unit?: string
}>()

const CENTER_X = 130
const CENTER_Y = 97
const RADIUS = 62
const LABEL_OFFSET = 10
const LABEL_MAX_CHARS = 18
const GRID_RING_FRACTIONS = [0.25, 0.5, 0.75, 1]

const maxAxisValue = computed(() => {
  const largestValue = Math.max(...props.axes.map((axis) => axis.value))
  // Guard against an all-zero result set: keep the polygon collapsed at the
  // center instead of dividing by zero.
  return largestValue > 0 ? largestValue : 1
})

// Axis 0 points at 12 o'clock, then clockwise
function axisAngleRadians(axisIndex: number): number {
  return (Math.PI * 2 * axisIndex) / props.axes.length - Math.PI / 2
}

function pointOnAxis(axisIndex: number, radius: number): { x: number; y: number } {
  const angle = axisAngleRadians(axisIndex)
  return {
    x: CENTER_X + Math.cos(angle) * radius,
    y: CENTER_Y + Math.sin(angle) * radius,
  }
}

function polygonPointsAtRadius(radiusPerAxis: (axisIndex: number) => number): string {
  return props.axes
    .map((_axis, axisIndex) => {
      const point = pointOnAxis(axisIndex, radiusPerAxis(axisIndex))
      return `${point.x.toFixed(1)},${point.y.toFixed(1)}`
    })
    .join(' ')
}

const gridRingPoints = computed(() =>
  GRID_RING_FRACTIONS.map((fraction) => polygonPointsAtRadius(() => RADIUS * fraction))
)

const spokeEndpoints = computed(() =>
  props.axes.map((_axis, axisIndex) => pointOnAxis(axisIndex, RADIUS))
)

const valuePolygonPoints = computed(() =>
  polygonPointsAtRadius(
    (axisIndex) => (Math.max(props.axes[axisIndex].value, 0) / maxAxisValue.value) * RADIUS
  )
)

const valueVertices = computed(() =>
  props.axes.map((axis, axisIndex) => ({
    ...pointOnAxis(axisIndex, (Math.max(axis.value, 0) / maxAxisValue.value) * RADIUS),
    title: `${axis.label}: ${props.formatValue(axis.value)}${props.unit ?? ''}`,
  }))
)

interface RadarAxisLabel {
  x: number
  y: number
  anchor: 'start' | 'middle' | 'end'
  text: string
  title: string
}

const axisLabels = computed<RadarAxisLabel[]>(() =>
  props.axes.map((axis, axisIndex) => {
    const angle = axisAngleRadians(axisIndex)
    const point = pointOnAxis(axisIndex, RADIUS + LABEL_OFFSET)
    const cosine = Math.cos(angle)
    const sine = Math.sin(angle)
    const truncatedText =
      axis.label.length > LABEL_MAX_CHARS
        ? `${axis.label.slice(0, LABEL_MAX_CHARS - 2)}...`
        : axis.label
    return {
      x: point.x,
      // Nudge labels below/above the chart clear of the outer ring
      y: point.y + (sine > 0.3 ? 8 : sine < -0.3 ? -2 : 3),
      anchor: cosine > 0.3 ? 'start' : cosine < -0.3 ? 'end' : 'middle',
      text: truncatedText,
      title: `${axis.label}: ${props.formatValue(axis.value)}${props.unit ?? ''}`,
    }
  })
)
</script>

<template>
  <svg viewBox="0 0 260 194" class="w-full" role="img" aria-label="Radar chart">
    <polygon
      v-for="(ringPoints, ringIndex) in gridRingPoints"
      :key="`ring-${ringIndex}`"
      :points="ringPoints"
      class="radar-grid"
    />
    <line
      v-for="(spokeEnd, axisIndex) in spokeEndpoints"
      :key="`spoke-${axisIndex}`"
      :x1="CENTER_X"
      :y1="CENTER_Y"
      :x2="spokeEnd.x"
      :y2="spokeEnd.y"
      class="radar-grid"
    />
    <polygon
      :points="valuePolygonPoints"
      :fill="color"
      fill-opacity="0.25"
      :stroke="color"
      stroke-width="1.5"
      stroke-linejoin="round"
    />
    <circle
      v-for="(vertex, axisIndex) in valueVertices"
      :key="`vertex-${axisIndex}`"
      :cx="vertex.x"
      :cy="vertex.y"
      r="2.5"
      :fill="color"
    >
      <title>{{ vertex.title }}</title>
    </circle>
    <text
      v-for="(label, axisIndex) in axisLabels"
      :key="`label-${axisIndex}`"
      :x="label.x"
      :y="label.y"
      :text-anchor="label.anchor"
      class="radar-label"
    >
      {{ label.text }}
      <title>{{ label.title }}</title>
    </text>
  </svg>
</template>

<style scoped>
.radar-grid {
  fill: none;
  stroke: color-mix(in oklab, currentColor 15%, transparent);
  stroke-width: 1;
}
.radar-label {
  font-size: 9px;
  fill: var(--muted-foreground);
}
</style>
