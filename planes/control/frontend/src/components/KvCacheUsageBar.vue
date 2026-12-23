<template>
  <div class="space-y-2">
    <div class="flex items-center gap-2 mt-2">
      <div class="flex items-center gap-2">
        <slot name="meta" />
        <span v-if="label" class="text-base font-semibold text-foreground">{{ label }}</span>
      </div>
      <span class="ml-auto flex items-center gap-2 text-xs font-mono text-muted-foreground">
        <span>KV cache:</span>
        <span class="flex items-center gap-1" data-testid="kv-cache-average">
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5 bg-teal-500/80" />
          {{ formatKvCache(avgUtilization) }}
        </span>
        <span v-if="maxUtilization > 0" class="text-muted-foreground">
          | peak {{ formatKvCache(maxUtilization) }}
        </span>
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
            <!-- Gray track -->
            <div class="absolute bottom-0 left-0 right-0 bg-muted-foreground/10" style="height: 100%" />
            <!-- KV cache utilization bar (teal) -->
            <div
              v-if="fs.utilization !== null && fs.utilization > 0"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-teal-500/70' : 'bg-teal-500/50'"
              :style="{ height: barHeight(fs.utilization) }"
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
          <div class="flex items-center gap-1.5" data-testid="segment-kv-cache">
            <span class="inline-block w-1.5 h-1.5 rounded-sm bg-teal-500/80" />
            <span class="text-muted-foreground">KV cache:</span>
            <span class="text-foreground font-medium">{{ formatKvCache(flatSegments[hoveredIdx].utilization) }}</span>
          </div>
        </SegmentTooltip>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import type { KvCacheDayData } from '@/composables/useMonitoring'
import SegmentTooltip from '@/components/SegmentTooltip.vue'
import { useHoverSync } from '@/composables/useHoverSync'
import {
  useSegmentBar,
  segmentBarHeight,
  segmentTimeLabel as sharedSegmentTimeLabel,
} from '@/composables/useSegmentBar'
import { formatDate } from '@/utils/formatDate'

interface FlatKvCacheSegment {
  date: string
  segIdx: number
  utilization: number | null
  isGroupStart: boolean
}

const props = withDefaults(defineProps<{
  days: KvCacheDayData[]
  segmentMinutes: number
  height?: number
  label?: string
}>(), {
  height: 28,
})

const hoveredIdx = useHoverSync()
const isLocalHover = ref(false)

const { segmentsPerGroup, tooltipPosition } = useSegmentBar({
  segmentMinutes: () => props.segmentMinutes,
  segmentCount: () => flatSegments.value.length,
  hoveredIdx,
})

const flatSegments = computed<FlatKvCacheSegment[]>(() => {
  const result: FlatKvCacheSegment[] = []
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
        utilization: seg.utilization,
        isGroupStart,
      })
    }
  }
  return result
})

const readings = computed(() =>
  flatSegments.value.map(fs => fs.utilization).filter(value => value !== null),
)

const avgUtilization = computed(() => {
  if (readings.value.length === 0) return null
  const vals = readings.value.filter(v => v > 0)
  return vals.length > 0 ? vals.reduce((a, b) => a + b, 0) / vals.length : 0
})

const maxUtilization = computed(() => Math.max(0, ...readings.value))

function barHeight(value: number): string {
  return segmentBarHeight(value, {
    maxValue: 1.0,
    scaleMode: 'linear',
  })
}

function formatKvCache(value: number | null): string {
  if (value === null) return 'N/A'
  return `${(value * 100).toFixed(0)}%`
}

function segmentTimeLabel(segIdx: number): string {
  return sharedSegmentTimeLabel(segIdx, props.segmentMinutes)
}
</script>
