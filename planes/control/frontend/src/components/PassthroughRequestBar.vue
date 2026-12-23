<template>
  <div class="space-y-1">
    <div class="flex items-center gap-2">
      <span class="text-base font-semibold text-foreground">
        {{ label }}
      </span>
      <span class="ml-auto flex items-center gap-2 text-xs font-mono text-muted-foreground">
        <span v-if="status2xx > 0" class="flex items-center gap-1">
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5 bg-indigo-500/80" />
          {{ formatTokenCount(status2xx) }} 2xx
        </span>
        <span v-if="status4xx > 0" class="flex items-center gap-1">
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5 bg-amber-500/80" />
          {{ formatTokenCount(status4xx) }} 4xx
        </span>
        <span v-if="status5xx > 0" class="flex items-center gap-1">
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5 bg-red-500/80" />
          {{ formatTokenCount(status5xx) }} 5xx
        </span>
        <span>requests</span>
      </span>
    </div>

    <div class="relative" :style="{ height: height + 'px' }">
      <div class="h-full relative">
        <!-- Horizontal grid lines -->
        <div class="absolute inset-0 flex flex-col justify-between pointer-events-none">
          <div class="border-t border-muted-foreground/10" />
          <div class="border-t border-muted-foreground/10" />
          <div class="border-t border-muted-foreground/10" />
        </div>

        <!-- Bars -->
        <div class="flex items-end h-full rounded-sm overflow-hidden">
          <div
            v-for="(fs, idx) in flatSegments"
            :key="idx"
            class="flex-1 h-full flex items-end cursor-default relative"
            :class="[fs.isGroupStart ? 'ml-[3px]' : (idx > 0 ? 'ml-px' : '')]"
            @mouseenter="hoveredIdx = idx; isLocalHover = true"
            @mouseleave="hoveredIdx = null; isLocalHover = false"
          >
            <!-- Gray track: always rendered so filled and empty segments share
                 the same background; the bar paints on top of it. -->
            <div class="absolute bottom-0 left-0 right-0 bg-muted-foreground/10" style="height: 100%" />
            <div
              v-if="fs.requestCount > 0"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-indigo-500/80' : 'bg-indigo-500/50'"
              :style="{ height: barHeight(fs.requestCount) }"
            />
          </div>
        </div>

        <!-- Tooltip -->
        <SegmentTooltip
          v-if="isLocalHover && hoveredIdx != null && flatSegments[hoveredIdx]"
          :position="tooltipPosition"
        >
          <div class="font-medium text-foreground mb-1">{{ formatDate(flatSegments[hoveredIdx].date) }}</div>
          <div class="text-muted-foreground mb-1">{{ segmentTimeLabel(flatSegments[hoveredIdx].segIdx) }}</div>
          <SegmentRequestFigures
            :total-requests="flatSegments[hoveredIdx].requestCount"
            :median-in-flight="flatSegments[hoveredIdx].medianInFlight"
            :show-in-flight="showInFlight"
          />
          <div v-if="showInFlight" class="mt-1 border-t border-border pt-1 text-[10px] text-muted-foreground">
            median in flight = only while busy
          </div>
        </SegmentTooltip>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import type { PassthroughRequestDayData } from '@/composables/useMonitoring'
import SegmentRequestFigures from '@/components/SegmentRequestFigures.vue'
import SegmentTooltip from '@/components/SegmentTooltip.vue'
import { useHoverSync } from '@/composables/useHoverSync'
import {
  useSegmentBar,
  segmentBarHeight,
  segmentTimeLabel as sharedSegmentTimeLabel,
} from '@/composables/useSegmentBar'
import { formatTokenCount } from '@/utils/formatTokenCount'
import { formatDate } from '@/utils/formatDate'

interface FlatRequestSegment {
  date: string
  segIdx: number
  requestCount: number
  medianInFlight: number | null
  isGroupStart: boolean
}

const props = withDefaults(defineProps<{
  label?: string
  days: PassthroughRequestDayData[]
  segmentMinutes: number
  height?: number
  logScale?: boolean
  status2xx?: number
  status4xx?: number
  status5xx?: number
  /** Only for all models together: the API gateway does not record the requests in
   * flight per model or API gateway key. */
  showInFlight?: boolean
}>(), {
  label: 'Requests',
  height: 48,
  logScale: false,
  status2xx: 0,
  status4xx: 0,
  status5xx: 0,
  showInFlight: false,
})

const hoveredIdx = useHoverSync()
const isLocalHover = ref(false)

// flatSegments is declared below; the getter only runs lazily inside a
// computed, after setup has finished, so this forward reference is safe.
const { segmentsPerGroup, tooltipPosition } = useSegmentBar({
  segmentMinutes: () => props.segmentMinutes,
  segmentCount: () => flatSegments.value.length,
  hoveredIdx,
})

const flatSegments = computed<FlatRequestSegment[]>(() => {
  const result: FlatRequestSegment[] = []
  const groupSize = segmentsPerGroup.value
  for (const day of props.days) {
    const offset = day.start_segment ?? 0
    for (let i = 0; i < day.segments.length; i++) {
      const seg = day.segments[i]
      const actualIdx = offset + i
      const isGroupStart = result.length > 0 && (actualIdx % groupSize === 0)
      result.push({
        date: day.date,
        segIdx: actualIdx,
        requestCount: seg.total_requests,
        medianInFlight: seg.median_requests_in_flight_while_busy,
        isGroupStart,
      })
    }
  }
  return result
})

// Fixed 1.1x headroom above the highest visible value, rather than
// rounding up to the next clean magnitude -- keeps the tallest bar from
// ever touching the top of the chart.
const maxValue = computed(() => {
  let max = 0
  for (const fs of flatSegments.value) {
    if (fs.requestCount > max) max = fs.requestCount
  }
  return max > 0 ? max * 1.1 : 100
})

function barHeight(value: number): string {
  return segmentBarHeight(value, {
    maxValue: maxValue.value,
    scaleMode: props.logScale ? 'log' : 'linear',
  })
}

// Separator unified to the shared en-dash (was a plain hyphen; issue #416).
function segmentTimeLabel(segIdx: number): string {
  return sharedSegmentTimeLabel(segIdx, props.segmentMinutes)
}
</script>
