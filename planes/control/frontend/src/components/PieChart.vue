<template>
  <div class="relative inline-flex items-center justify-center" :style="{ width: `${size}px`, height: `${size}px` }">
    <svg :width="size" :height="size" class="transform -rotate-90">
      <circle
        :cx="center"
        :cy="center"
        :r="radius"
        fill="none"
        :stroke="backgroundColor"
        :stroke-width="strokeWidth"
        :stroke-opacity="backgroundOpacity"
        :class="animated ? 'transition-all' : ''"
      />
      <circle
        :cx="center"
        :cy="center"
        :r="radius"
        fill="none"
        :stroke="foregroundColor"
        :stroke-width="strokeWidth"
        :stroke-opacity="foregroundOpacity"
        :stroke-dasharray="circumference"
        :stroke-dashoffset="dashOffset"
        :stroke-linecap="strokeLinecap"
        :class="animated ? 'transition-all duration-300' : ''"
      />
      <!-- Optional second fill segment stacked on the SAME ring track (same
           radius/stroke-width) immediately after the primary fill -- e.g.
           "additional VRAM this deploy will add" continuing on from "current
           usage". Distinct from secondaryValue, which draws a separate,
           smaller-radius inner ring always starting at angle 0. Hidden
           unless stackedValue is provided. The per-element `transform`
           attribute (not a CSS class) rotates this circle's own dasharray
           start point forward by the primary fill's angle, so it picks up
           exactly where the primary ring's fill ends. -->
      <circle
        v-if="stackedValue !== undefined"
        :cx="center"
        :cy="center"
        :r="radius"
        fill="none"
        :stroke="stackedColor"
        :stroke-width="strokeWidth"
        :stroke-opacity="stackedOpacity"
        :stroke-dasharray="circumference"
        :stroke-dashoffset="stackedDashOffset"
        :stroke-linecap="strokeLinecap"
        :transform="`rotate(${stackedRotationDegrees}, ${center}, ${center})`"
        :class="animated ? 'transition-all duration-300' : ''"
      />
      <!-- Optional thinner secondary ring attached to the inner side of the
           main ring (e.g. power draw alongside VRAM usage). Hidden unless
           secondaryValue is provided. -->
      <template v-if="secondaryValue !== undefined">
        <circle
          :cx="center"
          :cy="center"
          :r="secondaryRadius"
          fill="none"
          :stroke="secondaryBackgroundColor"
          :stroke-width="secondaryStrokeWidth"
          :stroke-opacity="secondaryBackgroundOpacity"
        />
        <circle
          :cx="center"
          :cy="center"
          :r="secondaryRadius"
          fill="none"
          :stroke="secondaryColor"
          :stroke-width="secondaryStrokeWidth"
          :stroke-opacity="secondaryOpacity"
          :stroke-dasharray="secondaryCircumference"
          :stroke-dashoffset="secondaryDashOffset"
          :stroke-linecap="secondaryStrokeLinecap"
          :class="animated ? 'transition-all duration-300' : ''"
        />
        <!-- Single thicker radial line at the end of the secondary fill,
             marking where the secondary value ends on the ring. -->
        <line
          v-if="secondaryClampedValue > 0"
          :x1="secondaryEndMarkerInnerX"
          :y1="secondaryEndMarkerInnerY"
          :x2="secondaryEndMarkerOuterX"
          :y2="secondaryEndMarkerOuterY"
          :stroke="secondaryEndMarkerColor"
          :stroke-width="secondaryEndMarkerWidth"
        />
      </template>
      <!-- Evenly spaced ticks sit against the ring's inner edge. -->
      <line
        v-for="marker in innerMarkers"
        :key="marker.index"
        :x1="marker.innerX"
        :y1="marker.innerY"
        :x2="marker.outerX"
        :y2="marker.outerY"
        :stroke="innerMarkerColor"
        :stroke-width="innerMarkerWidth"
        :stroke-opacity="innerMarkerOpacity"
      />
      <!-- Peak is a radial marker across the ring, derived from the same
           series as the current fill rather than persisted separately. -->
      <line
        v-if="peakValue !== undefined"
        :x1="peakMarkerInnerX"
        :y1="peakMarkerInnerY"
        :x2="peakMarkerOuterX"
        :y2="peakMarkerOuterY"
        :stroke="peakMarkerColor"
        :stroke-width="peakMarkerWidth"
      >
        <title>Peak {{ Math.round(clampedPeakValue * 100) }}%</title>
      </line>
    </svg>
    <div class="absolute inset-0 flex items-center justify-center text-xs font-medium">
      <slot />
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'

interface Props {
  value: number // 0 to 1 (percentage)
  size?: number
  strokeWidth?: number
  backgroundColor?: string
  foregroundColor?: string
  foregroundOpacity?: number
  backgroundOpacity?: number
  strokeLinecap?: 'round' | 'butt' | 'square'
  peakValue?: number
  peakMarkerColor?: string
  peakMarkerWidth?: number
  innerMarkerCount?: number
  innerMarkerLength?: number
  innerMarkerColor?: string
  innerMarkerWidth?: number
  innerMarkerOpacity?: number
  // Optional thinner secondary ring attached to the inner side of the main
  // ring. Provide secondaryValue (0 to 1) to render it; 0 renders an empty
  // (background-only) ring.
  secondaryValue?: number
  secondaryStrokeWidth?: number
  secondaryColor?: string
  secondaryOpacity?: number
  secondaryBackgroundColor?: string
  secondaryBackgroundOpacity?: number
  secondaryStrokeLinecap?: 'round' | 'butt' | 'square'
  secondaryEndMarkerColor?: string
  secondaryEndMarkerWidth?: number
  // Second fill segment stacked on the SAME ring track as the primary fill,
  // starting where the primary fill ends. Provide stackedValue (0 to 1) to
  // render it; undefined (default) renders nothing.
  stackedValue?: number
  stackedColor?: string
  stackedOpacity?: number
  // Controls the ring's CSS transition. Defaults to true (animated sweep) for
  // this component's live-metrics callers;
  // callers rendering a static preview can set this
  // to false instead of forcing every usage to animate.
  animated?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  size: 48,
  strokeWidth: 4,
  backgroundColor: 'var(--muted)',
  foregroundColor: 'var(--primary)',
  foregroundOpacity: 1,
  backgroundOpacity: 1,
  strokeLinecap: 'round',
  peakValue: undefined,
  peakMarkerColor: 'var(--foreground)',
  peakMarkerWidth: 2,
  innerMarkerCount: 0,
  innerMarkerLength: 8,
  innerMarkerColor: 'var(--foreground)',
  innerMarkerWidth: 1,
  innerMarkerOpacity: 0.35,
  secondaryValue: undefined,
  secondaryStrokeWidth: 5,
  secondaryColor: 'var(--foreground)',
  secondaryOpacity: 1,
  secondaryBackgroundColor: 'var(--muted)',
  secondaryBackgroundOpacity: 0.35,
  secondaryStrokeLinecap: 'round',
  secondaryEndMarkerColor: 'var(--foreground)',
  secondaryEndMarkerWidth: 3,
  stackedValue: undefined,
  stackedColor: 'var(--primary)',
  stackedOpacity: 1,
  animated: true,
})

const center = computed(() => props.size / 2)
const radius = computed(() => (props.size - props.strokeWidth) / 2)
const circumference = computed(() => 2 * Math.PI * radius.value)
const clampRatio = (value: number): number => Math.min(Math.max(value, 0), 1)
const clampedValue = computed(() => clampRatio(props.value))
const clampedPeakValue = computed(() => clampRatio(props.peakValue ?? 0))
const dashOffset = computed(() => circumference.value * (1 - clampedValue.value))

// Stacked fill segment: same radius/stroke-width as the primary ring, but
// rotated forward by the primary fill's angle so its arc continues
// seamlessly from where the primary ring's fill ends.
const clampedStackedValue = computed(() =>
  props.stackedValue === undefined ? 0 : clampRatio(props.stackedValue),
)
const stackedDashOffset = computed(() => circumference.value * (1 - clampedStackedValue.value))
const stackedRotationDegrees = computed(() => clampedValue.value * 360)

// Secondary (inner) ring sits just inside the main ring so its outer edge
// touches the main ring's inner edge -- i.e. attached to the inner side.
const secondaryRadius = computed(() =>
  props.secondaryValue === undefined
    ? 0
    : radius.value - props.strokeWidth / 2 - props.secondaryStrokeWidth / 2,
)
const secondaryCircumference = computed(() =>
  props.secondaryValue === undefined ? 0 : 2 * Math.PI * secondaryRadius.value,
)
const secondaryClampedValue = computed(() =>
  props.secondaryValue === undefined ? 0 : clampRatio(props.secondaryValue),
)
const secondaryDashOffset = computed(() =>
  secondaryCircumference.value * (1 - secondaryClampedValue.value),
)

// Radial end marker for the secondary ring: a single line across the ring
// stroke at the angle where the secondary fill ends.
const secondaryEndMarkerAngle = computed(() => secondaryClampedValue.value * Math.PI * 2)
const secondaryEndMarkerInnerRadius = computed(() =>
  secondaryRadius.value - props.secondaryStrokeWidth / 2,
)
// Extend the marker outward 6px beyond the ring so it reads as a clear
// pointer at the end of the temperature fill.
const secondaryEndMarkerOuterRadius = computed(() =>
  secondaryRadius.value + props.secondaryStrokeWidth / 2 + 6,
)
const secondaryEndMarkerInnerX = computed(() =>
  center.value + Math.cos(secondaryEndMarkerAngle.value) * secondaryEndMarkerInnerRadius.value,
)
const secondaryEndMarkerInnerY = computed(() =>
  center.value + Math.sin(secondaryEndMarkerAngle.value) * secondaryEndMarkerInnerRadius.value,
)
const secondaryEndMarkerOuterX = computed(() =>
  center.value + Math.cos(secondaryEndMarkerAngle.value) * secondaryEndMarkerOuterRadius.value,
)
const secondaryEndMarkerOuterY = computed(() =>
  center.value + Math.sin(secondaryEndMarkerAngle.value) * secondaryEndMarkerOuterRadius.value,
)
const peakMarkerAngle = computed(() => clampedPeakValue.value * Math.PI * 2)
const peakMarkerInnerRadius = computed(() => radius.value - props.strokeWidth / 2 - 3)
const peakMarkerOuterRadius = computed(() => radius.value + props.strokeWidth / 2 + 3)
const peakMarkerInnerX = computed(() => center.value + Math.cos(peakMarkerAngle.value) * peakMarkerInnerRadius.value)
const peakMarkerInnerY = computed(() => center.value + Math.sin(peakMarkerAngle.value) * peakMarkerInnerRadius.value)
const peakMarkerOuterX = computed(() => center.value + Math.cos(peakMarkerAngle.value) * peakMarkerOuterRadius.value)
const peakMarkerOuterY = computed(() => center.value + Math.sin(peakMarkerAngle.value) * peakMarkerOuterRadius.value)

interface InnerMarker {
  index: number
  innerX: number
  innerY: number
  outerX: number
  outerY: number
}

const innerMarkers = computed<InnerMarker[]>(() => {
  if (props.innerMarkerCount <= 0) return []
  // Start at the ring's inner edge and extend outward, keeping every tick
  // inside the donut stroke instead of protruding into the center hole.
  const innerRadius = radius.value - props.strokeWidth / 2
  const outerRadius = Math.min(
    innerRadius + props.innerMarkerLength,
    radius.value + props.strokeWidth / 2,
  )
  return Array.from({ length: props.innerMarkerCount }, (_, index) => {
    const angle = (index / props.innerMarkerCount) * Math.PI * 2
    return {
      index,
      innerX: center.value + Math.cos(angle) * innerRadius,
      innerY: center.value + Math.sin(angle) * innerRadius,
      outerX: center.value + Math.cos(angle) * outerRadius,
      outerY: center.value + Math.sin(angle) * outerRadius,
    }
  })
})
</script>
