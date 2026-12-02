<template>
  <!-- A share per group as a radar: one axis per group, from the centre (0 %) to the
       edge (100 %). The table below says the same for screen readers and for anyone who
       reads numbers rather than shapes. Each axis label carries its count, so a group of
       5 does not read like a group of 500. -->
  <figure class="m-0" :data-testid="testId">
    <svg
      :viewBox="`${-LABEL_MARGIN} 0 ${RADAR_SIZE + 2 * LABEL_MARGIN} ${RADAR_SIZE}`"
      class="h-auto w-full text-primary"
      role="img"
      :aria-labelledby="`${testId}-caption`"
    >
      <g fill="none" class="text-border" stroke="currentColor" stroke-width="1">
        <polygon v-for="ring in RINGS" :key="ring" :points="ringPoints(ring)" />
        <line
          v-for="(_axis, index) in axes"
          :key="index"
          :x1="CENTER"
          :y1="CENTER"
          :x2="point(index, 1).x"
          :y2="point(index, 1).y"
        />
      </g>
      <polygon :points="valuePoints" fill="currentColor" fill-opacity="0.18" stroke="currentColor" stroke-width="2" />
      <g fill="currentColor">
        <circle v-for="(axis, index) in axes" :key="axis.key" :cx="point(index, axis.share).x" :cy="point(index, axis.share).y" r="3">
          <title>{{ axis.label }}: {{ percent(axis.share) }} ({{ axis.count }})</title>
        </circle>
      </g>
      <g class="fill-muted-foreground text-[9px]" aria-hidden="true">
        <text
          v-for="(axis, index) in axes"
          :key="axis.key"
          :x="point(index, 1.12).x"
          :y="point(index, 1.12).y"
          :text-anchor="anchor(index)"
          dominant-baseline="middle"
        >{{ axis.shortLabel }} {{ axis.count }}</text>
      </g>
    </svg>
    <figcaption :id="`${testId}-caption`" class="mt-1 text-[10px] text-muted-foreground">
      {{ caption }}, from 0 % at the centre to 100 % at the edge; rings at 25, 50 and 75 %.
    </figcaption>
    <table class="sr-only">
      <caption>{{ caption }}</caption>
      <thead><tr><th scope="col">{{ groupHeader }}</th><th scope="col">{{ countHeader }}</th><th scope="col">{{ shareHeader }}</th></tr></thead>
      <tbody>
        <tr v-for="axis in axes" :key="axis.key">
          <th scope="row">{{ axis.label }}</th>
          <td>{{ axis.count }}</td>
          <td>{{ percent(axis.share) }}</td>
        </tr>
      </tbody>
    </table>
  </figure>
</template>

<script setup lang="ts">
import { computed } from 'vue'

/** One axis of the radar: a group and its share, as the control plane or the benchmark
 * file states them. */
export interface RadarAxis {
  key: string
  /** The full name, in the point's title and the table. */
  label: string
  /** The name on the chart, short enough to fit. */
  shortLabel: string
  /** From 0 to 1. */
  share: number
  /** What the share is taken over, as written next to the label: "3/5", "500 cases". */
  count: string
}

const props = defineProps<{
  axes: RadarAxis[]
  /** What the radar shows, such as "Pass rate by task group". */
  caption: string
  groupHeader: string
  countHeader: string
  shareHeader: string
  testId: string
}>()

const RADAR_SIZE = 320
const CENTER = RADAR_SIZE / 2
const RADIUS = 105
const RINGS = [0.25, 0.5, 0.75, 1]
/** Room on the left and the right for the axis labels, which stand outside the rings. */
const LABEL_MARGIN = 130

function point(index: number, share: number, count = props.axes.length): { x: number; y: number } {
  const angle = (2 * Math.PI * index) / Math.max(count, 1) - Math.PI / 2
  return { x: CENTER + Math.cos(angle) * RADIUS * share, y: CENTER + Math.sin(angle) * RADIUS * share }
}

/** A ring has at least three corners, so a radar of one or two groups still has rings. */
function ringPoints(share: number): string {
  const corners = Math.max(props.axes.length, 3)
  return Array.from({ length: corners }, (_value, index) => {
    const at = point(index, share, corners)
    return `${at.x},${at.y}`
  }).join(' ')
}

const valuePoints = computed(() =>
  props.axes.map((axis, index) => {
    const at = point(index, axis.share)
    return `${at.x},${at.y}`
  }).join(' '),
)

function anchor(index: number): 'start' | 'middle' | 'end' {
  const x = point(index, 1).x - CENTER
  if (Math.abs(x) < 4) return 'middle'
  return x > 0 ? 'start' : 'end'
}

function percent(share: number): string {
  return `${Math.round(share * 100)} %`
}
</script>
