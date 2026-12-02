<template>
  <div class="relative inline-flex items-center justify-center" :style="{ width: `${size}px`, height: `${size}px` }">
    <svg :width="size" :height="size" class="transform -rotate-90">
      <!-- Background circle -->
      <circle
        :cx="center"
        :cy="center"
        :r="radius"
        fill="none"
        :stroke="backgroundColor"
        :stroke-width="strokeWidth"
      />

      <!-- Segments -->
      <g v-for="(segment, index) in computedSegments" :key="index">
        <circle
          :cx="center"
          :cy="center"
          :r="radius"
          fill="none"
          :stroke="segment.color"
          :stroke-width="strokeWidth"
          :stroke-dasharray="segment.dashArray"
          :stroke-dashoffset="segment.dashOffset"
          :stroke-linecap="strokeLinecap"
          class="transition-all duration-300"
        />
      </g>
    </svg>
    <div class="absolute inset-0 flex items-center justify-center">
      <slot />
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'

interface Segment {
  value: number
  color: string
  label: string
}

interface Props {
  segments: Segment[]
  size?: number
  strokeWidth?: number
  backgroundColor?: string
  strokeLinecap?: 'round' | 'butt' | 'square'
}

const props = withDefaults(defineProps<Props>(), {
  size: 120,
  strokeWidth: 12,
  backgroundColor: 'var(--muted)',
  strokeLinecap: 'butt'
})

const center = computed(() => props.size / 2)
const radius = computed(() => (props.size - props.strokeWidth) / 2)
const circumference = computed(() => 2 * Math.PI * radius.value)

const totalValue = computed(() => {
  return props.segments.reduce((sum, seg) => sum + seg.value, 0)
})

const segmentsWithOffsets = computed(() => {
  if (totalValue.value === 0 || props.segments.length === 0) return []

  // NOTES FOR FUTURE SELF - Donut Chart Segment Calculation:
  // 1. SVG stroke-dasharray format: "dash gap" where:
  //    - dash = length of visible stroke (the segment)
  //    - gap = length of invisible gap before next dash repeats
  // 2. stroke-dashoffset = where to start drawing (0 = top, circumference = full rotation)
  // 3. We rotate SVG -90deg so segments start from top (12 o'clock)
  // 4. Each segment's dashLength = (segment.value / totalValue) * circumference
  // 5. Gap = circumference - dashLength ensures segments fill the circle without overlap
  // 6. CRITICAL: Available segment wraps around - it's the last segment and will visually
  //    appear to "continue" from where it starts, wrapping to the beginning
  // 7. Segment order matters! Available should be last so it wraps correctly
  // 8. If a segment doesn't show: check that value > 0, color is visible, and
  //    dashArray calculation is correct (gap should be circumference - dashLength)

  let currentOffset = circumference.value // Start at top (12 o'clock after -90deg rotation)
  const result: Array<Segment & { dashOffset: number; dashArray: string }> = []

  for (const segment of props.segments) {
    if (segment.value > 0) {
      const percentage = segment.value / totalValue.value
      const dashLength = circumference.value * percentage

      // CRITICAL: gap = circumference - dashLength
      // This ensures each segment takes exactly its percentage of the circle
      // and segments don't overlap. Using a larger gap (like circumference * 2)
      // will cause segments to not render correctly or overlap.
      const gap = circumference.value - dashLength

      result.push({
        ...segment,
        dashOffset: currentOffset,
        dashArray: `${dashLength} ${gap}`
      })

      // Move offset for next segment (subtract dashLength to position next segment)
      currentOffset -= dashLength
      // Normalize to [0, circumference] range (handles wrap-around)
      if (currentOffset < 0) {
        currentOffset = currentOffset + circumference.value
      }
    }
  }

  return result
})

// Computed segments with calculated dash offsets for SVG rendering.
// Named differently from the `segments` prop to avoid vue/no-dupe-keys.
const computedSegments = segmentsWithOffsets
</script>
