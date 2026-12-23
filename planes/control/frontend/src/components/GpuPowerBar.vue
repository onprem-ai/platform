<template>
  <div class="space-y-1">
    <div class="flex items-center gap-2">
      <span class="text-base font-semibold text-foreground">
        {{ label }}
      </span>
      <span class="ml-auto flex items-center gap-2 text-xs font-mono text-muted-foreground">
        <span>{{ formatKilowattHours(windowTotal) }}</span>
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
              v-if="fs.wattHours > 0"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-cyan-500/80' : 'bg-cyan-500/50'"
              :style="{ height: barHeight(fs.wattHours) }"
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
          <div class="flex items-center gap-1.5">
            <span class="inline-block w-1.5 h-1.5 rounded-sm bg-cyan-500/80" />
            <span class="text-foreground font-medium">{{ formatKilowattHours(flatSegments[hoveredIdx].wattHours) }}</span>
            <span class="text-muted-foreground">energy</span>
          </div>
          <div class="mt-1 grid grid-cols-[auto_auto_auto] justify-start gap-x-3 border-t border-border pt-1" data-testid="gpu-power-draw">
            <template v-for="draw in drawRows(flatSegments[hoveredIdx])" :key="draw.label">
              <span class="text-muted-foreground">{{ draw.label }}</span>
              <span class="text-right text-foreground">{{ draw.power }}</span>
              <span class="text-right text-foreground">{{ draw.percent }}</span>
            </template>
          </div>
          <div class="mt-1 text-[10px] text-muted-foreground">
            <div>max = highest minute</div>
            <div>% of current power limit</div>
          </div>
        </SegmentTooltip>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import type { GpuPowerDayData, GpuPowerSegment } from '@/composables/useMonitoring'
import SegmentTooltip from '@/components/SegmentTooltip.vue'
import { useHoverSync } from '@/composables/useHoverSync'
import {
  useSegmentBar,
  roundMaxToMagnitude,
  segmentBarHeight,
  segmentTimeLabel as sharedSegmentTimeLabel,
} from '@/composables/useSegmentBar'
import { formatKilowattHours, formatKilowatts } from '@/utils/formatPower'
import { formatDate } from '@/utils/formatDate'

interface FlatPowerSegment {
  date: string
  segIdx: number
  wattHours: number
  power: GpuPowerSegment
  isGroupStart: boolean
}

const props = withDefaults(defineProps<{
  label?: string
  days: GpuPowerDayData[]
  segmentMinutes: number
  height?: number
  logScale?: boolean
  /** GPUs in the inference plane. Sets the y-axis floor (gpuCount x 500W,
   * converted to Wh/bucket) so a quiet chart still reads as "near-idle"
   * rather than autoscaling a flat line to fill the chart. */
  gpuCount?: number
}>(), {
  label: 'GPU Power',
  height: 48,
  logScale: false,
  gpuCount: 0,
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

const flatSegments = computed<FlatPowerSegment[]>(() => {
  const result: FlatPowerSegment[] = []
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
        wattHours: seg.watt_hours,
        power: seg,
        isGroupStart,
      })
    }
  }
  return result
})

function drawRows({ power }: FlatPowerSegment) {
  return [
    { label: 'avg', watts: power.average_watts, percent: power.average_percent_of_power_limit },
    { label: 'max', watts: power.maximum_watts, percent: power.maximum_percent_of_power_limit },
  ].map(({ label, watts, percent }) => ({
    label,
    power: watts === null ? 'N/A' : formatKilowatts(watts),
    percent: percent === null ? 'N/A' : `${Math.round(percent)}%`,
  }))
}

const windowTotal = computed(() => {
  let total = 0
  for (const fs of flatSegments.value) {
    total += fs.wattHours
  }
  return total
})

// Assumed steady per-GPU draw used only to set the axis floor, not to
// judge individual GPUs -- keeps a near-idle chart from autoscaling a flat
// line to fill the chart height.
const ASSUMED_WATTS_PER_GPU = 500

// Floor in the chart's own unit (Wh/bucket), so it directly compares
// against fs.wattHours regardless of bucket size.
const floorWattHours = computed(() => {
  return props.gpuCount * ASSUMED_WATTS_PER_GPU * props.segmentMinutes / 60
})

const maxValue = computed(() => {
  let max = floorWattHours.value
  for (const fs of flatSegments.value) {
    if (fs.wattHours > max) max = fs.wattHours
  }
  return roundMaxToMagnitude(max)
})

function barHeight(value: number): string {
  return segmentBarHeight(value, {
    maxValue: maxValue.value,
    scaleMode: props.logScale ? 'log' : 'linear',
  })
}

function segmentTimeLabel(segIdx: number): string {
  return sharedSegmentTimeLabel(segIdx, props.segmentMinutes)
}
</script>
