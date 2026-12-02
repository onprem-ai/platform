<template>
  <div class="space-y-2">
    <div class="flex items-center gap-2 mt-2">
      <slot name="meta" />
      <span class="ml-auto flex items-center gap-2 text-xs font-mono text-muted-foreground">
        <span>rejections:</span>
        <span
          class="flex items-center gap-1"
          title="Turned away at admission: the model's concurrency budget was fully reserved (error code concurrency_budget_exceeded). Healthy load shedding -- clients can simply retry."
        >
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5 bg-rose-500/80" />
          {{ formatTokenCount(gateTotal) }} over capacity
        </span>
        <span
          class="flex items-center gap-1"
          title="Rejected by the KV-cache OOM guard: engine memory exceeded the safety threshold (error code kv_cache_utilization_exceeded). Worth investigating even at small counts -- capacity planning or engine config smell."
        >
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5 bg-purple-500/80" />
          {{ formatTokenCount(kvGuardTotal) }} memory guard
        </span>
        <span
          v-if="deadlineTotal !== undefined"
          class="flex items-center gap-1"
          title="Shed because the engine produced no first token within the deadline (error code ttft_deadline_exceeded). Indicates engine degradation."
        >
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5 bg-orange-400/80" />
          {{ formatTokenCount(deadlineTotal) }} first-token timeout
        </span>
        <span class="text-muted-foreground">
          | {{ formatTokenCount(totalRejected) }} / {{ formatTokenCount(totalRequestsSum) }} ({{ overallRejectionPercent }}%) rejected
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
            <!-- Gray track: always rendered so filled and empty segments share
                 the same background; series paint on top of it. -->
            <div class="absolute bottom-0 left-0 right-0 bg-muted-foreground/10" style="height: 100%" />
            <!-- Gate rejections (bottom, rose) -->
            <div
              v-if="fs.gateRejections > 0"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-rose-500/80' : 'bg-rose-500/60'"
              :style="{ height: barHeight(fs.gateRejections) }"
            />
            <!-- KV-guard rejections (stacked above gate, purple) -->
            <div
              v-if="fs.kvGuardRejections > 0"
              class="absolute left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-purple-500/80' : 'bg-purple-500/60'"
              :style="{ bottom: barHeight(fs.gateRejections), height: barHeight(fs.kvGuardRejections) }"
            />
            <!-- Deadline rejections (stacked on top, orange; deadline mode only) -->
            <div
              v-if="displayDeadline(fs) > 0"
              class="absolute left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-orange-400/80' : 'bg-orange-400/60'"
              :style="{ bottom: deadlineBottom(fs), height: barHeight(displayDeadline(fs)) }"
            />
          </div>
        </div>

        <!-- Tooltip -->
        <div
          v-if="isLocalHover && hoveredIdx != null && flatSegments[hoveredIdx]"
          class="absolute bottom-full mb-2 z-10 whitespace-nowrap rounded-md bg-popover border border-border px-3 py-2 text-xs shadow-md pointer-events-none"
          :style="tooltipPosition"
        >
          <div class="font-medium text-foreground mb-1">{{ formatDate(flatSegments[hoveredIdx].date) }}</div>
          <div class="text-muted-foreground mb-1">{{ segmentTimeLabel(flatSegments[hoveredIdx].segIdx) }}</div>
          <div class="flex items-center gap-1.5">
            <span class="inline-block w-1.5 h-1.5 rounded-sm bg-rose-500/80" />
            <span class="text-muted-foreground">Over capacity:</span>
            <span class="text-foreground font-medium">{{ formatTokenCount(flatSegments[hoveredIdx].gateRejections) }}</span>
          </div>
          <div class="flex items-center gap-1.5">
            <span class="inline-block w-1.5 h-1.5 rounded-sm bg-purple-500/80" />
            <span class="text-muted-foreground">Memory guard:</span>
            <span class="text-foreground font-medium">{{ formatTokenCount(flatSegments[hoveredIdx].kvGuardRejections) }}</span>
          </div>
          <div v-if="deadlineTotal !== undefined" class="flex items-center gap-1.5">
            <span class="inline-block w-1.5 h-1.5 rounded-sm bg-orange-400/80" />
            <span class="text-muted-foreground">First-token timeout:</span>
            <span class="text-foreground font-medium">{{ formatTokenCount(flatSegments[hoveredIdx].deadlineRejections) }}</span>
          </div>
          <div
            class="mt-1.5 pt-1.5 border-t border-border/40"
          >
            <span class="text-muted-foreground">
              {{ formatTokenCount(flatSegments[hoveredIdx].gateRejections + flatSegments[hoveredIdx].kvGuardRejections + (displayDeadline(flatSegments[hoveredIdx]) || 0)) }}
              / {{ formatTokenCount(flatSegments[hoveredIdx].totalRequests) }}
              ({{ rejectionPercent(flatSegments[hoveredIdx]) }}%) rejected
            </span>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import type { RejectionDayData } from '@/composables/useMonitoring'
import { useHoverSync } from '@/composables/useHoverSync'
import {
  useSegmentBar,
  roundMaxToMagnitude,
  segmentBarHeight,
  segmentTimeLabel as sharedSegmentTimeLabel,
} from '@/composables/useSegmentBar'
import { formatTokenCount } from '@/utils/formatTokenCount'
import { formatDate } from '@/utils/formatDate'

interface FlatRejectionSegment {
  date: string
  segIdx: number
  gateRejections: number
  kvGuardRejections: number
  deadlineRejections: number
  totalRequests: number
  isGroupStart: boolean
}

const props = withDefaults(defineProps<{
  days: RejectionDayData[]
  segmentMinutes: number
  height?: number
  logScale?: boolean
  gateTotal?: number
  kvGuardTotal?: number
  /** Undefined hides the deadline series (per-key rows have no deadline data). */
  deadlineTotal?: number
}>(), {
  height: 28,
  logScale: false,
  gateTotal: 0,
  kvGuardTotal: 0,
})

// Per-key rows have no deadline data; hide the deadline series there.
function displayDeadline(fs: FlatRejectionSegment): number {
  return props.deadlineTotal !== undefined ? fs.deadlineRejections : 0
}

const hoveredIdx = useHoverSync()
const isLocalHover = ref(false)

// flatSegments is declared below; the getter only runs lazily inside a
// computed, after setup has finished, so this forward reference is safe.
const { segmentsPerGroup, tooltipPosition } = useSegmentBar({
  segmentMinutes: () => props.segmentMinutes,
  segmentCount: () => flatSegments.value.length,
  hoveredIdx,
})

const flatSegments = computed<FlatRejectionSegment[]>(() => {
  const result: FlatRejectionSegment[] = []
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
        gateRejections: seg.gate_rejections,
        kvGuardRejections: seg.kv_guard_rejections,
        deadlineRejections: seg.deadline_rejections,
        totalRequests: seg.total_requests,
        isGroupStart,
      })
    }
  }
  return result
})

const maxValue = computed(() => {
  let max = 0
  for (const fs of flatSegments.value) {
    const total = fs.gateRejections + fs.kvGuardRejections + displayDeadline(fs)
    if (total > max) max = total
  }
  return roundMaxToMagnitude(max)
})

function barHeight(value: number): string {
  return segmentBarHeight(value, {
    maxValue: maxValue.value,
    scaleMode: props.logScale ? 'log' : 'linear',
  })
}

// Deadline sits on top of both lower series; barHeight returns percentage
// strings, so stack via CSS calc instead of numeric addition.
function deadlineBottom(fs: FlatRejectionSegment): string {
  return `calc(${barHeight(fs.gateRejections)} + ${barHeight(fs.kvGuardRejections)})`
}

function segmentTimeLabel(segIdx: number): string {
  return sharedSegmentTimeLabel(segIdx, props.segmentMinutes)
}

const totalRequestsSum = computed(() =>
  flatSegments.value.reduce((sum, fs) => sum + fs.totalRequests, 0),
)

const totalRejected = computed(() =>
  props.gateTotal + props.kvGuardTotal + (props.deadlineTotal ?? 0),
)

const overallRejectionPercent = computed(() => {
  const total = totalRequestsSum.value
  if (total === 0) return "0"
  return ((totalRejected.value / total) * 100).toFixed(0)
})

function rejectionPercent(fs: FlatRejectionSegment): string {
  const rejected = fs.gateRejections + fs.kvGuardRejections + displayDeadline(fs)
  if (fs.totalRequests === 0) return "0"
  return ((rejected / fs.totalRequests) * 100).toFixed(0)
}
</script>
