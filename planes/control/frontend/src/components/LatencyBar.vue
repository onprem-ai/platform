<template>
  <div class="space-y-1">
    <div class="flex items-center gap-2">
      <span class="text-[10px] font-medium text-muted-foreground uppercase tracking-wide">
        {{ label }}
      </span>
      <div class="flex items-center gap-2 text-[9px] font-mono text-muted-foreground">
        <span class="flex items-center gap-0.5">
          <span class="inline-block w-1.5 h-1.5 rounded-sm bg-primary/80" />p50
        </span>
        <span class="flex items-center gap-0.5">
          <span class="inline-block w-1.5 h-1.5 rounded-sm bg-primary/50" />p80
        </span>
        <span class="flex items-center gap-0.5">
          <span class="inline-block w-1.5 h-1.5 rounded-sm bg-primary/30" />p95
        </span>
      </div>
      <span class="ml-auto text-[10px] font-mono text-muted-foreground" data-testid="latency-latest-p50">
        latest p50 {{ latestP50 !== null ? `${Math.round(latestP50)} ms` : 'N/A' }}
      </span>
    </div>

    <div class="relative" :style="{ height: height + 'px' }">
      <!-- Bar chart area -->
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
            <!-- p95 bar (tallest, faintest) -->
            <div
              v-if="fs.p95 != null"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-primary/50' : 'bg-primary/20'"
              :style="{ height: barHeight(fs.p95) }"
            />
            <!-- p80 bar (middle) -->
            <div
              v-if="fs.p80 != null"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-primary/70' : 'bg-primary/40'"
              :style="{ height: barHeight(fs.p80) }"
            />
            <!-- p50 bar (shortest, most opaque) -->
            <div
              v-if="fs.p50 != null"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'bg-primary' : 'bg-primary/70'"
              :style="{ height: barHeight(fs.p50) }"
            />
            <!-- No samples in this segment: the muted placeholder -->
            <div
              v-if="fs.samples === 0"
              class="absolute bottom-0 left-0 right-0 bg-muted-foreground/10"
              style="height: 100%"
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
          <template v-if="flatSegments[hoveredIdx].p50 != null">
            <div class="flex items-center gap-1.5">
              <span class="inline-block w-1.5 h-1.5 rounded-sm bg-primary/80" />
              <span class="text-muted-foreground">p50:</span>
              <span class="text-foreground">{{ Math.round(flatSegments[hoveredIdx].p50!) }} ms</span>
            </div>
            <div class="flex items-center gap-1.5">
              <span class="inline-block w-1.5 h-1.5 rounded-sm bg-primary/50" />
              <span class="text-muted-foreground">p80:</span>
              <span class="text-foreground">{{ flatSegments[hoveredIdx].p80 != null ? Math.round(flatSegments[hoveredIdx].p80!) + ' ms' : '--' }}</span>
            </div>
            <div class="flex items-center gap-1.5">
              <span class="inline-block w-1.5 h-1.5 rounded-sm bg-primary/30" />
              <span class="text-muted-foreground">p95:</span>
              <span class="text-foreground">{{ flatSegments[hoveredIdx].p95 != null ? Math.round(flatSegments[hoveredIdx].p95!) + ' ms' : '--' }}</span>
            </div>
          </template>
          <template v-else>
            <div class="text-muted-foreground">No data</div>
          </template>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import { useHoverSync } from '@/composables/useHoverSync'
import {
  useSegmentBar,
  roundMaxToMagnitude,
  segmentBarHeight,
  segmentTimeLabel as sharedSegmentTimeLabel,
} from '@/composables/useSegmentBar'
import { formatDate } from '@/utils/formatDate'

export interface LatencySegment {
  p50Ms: number | null
  p80Ms: number | null
  p95Ms: number | null
  samples: number
}

export interface LatencyDay {
  date: string
  startSegment: number
  segments: LatencySegment[]
}

interface FlatLatencySegment {
  date: string
  segIdx: number
  p50: number | null
  p95: number | null
  p80: number | null
  samples: number
  isGroupStart: boolean
}

const props = withDefaults(defineProps<{
  label?: string
  days: LatencyDay[]
  segmentMinutes: number
  height?: number
}>(), {
  label: 'Response time (log scale)',
  height: 32,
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

const flatSegments = computed<FlatLatencySegment[]>(() => {
  const result: FlatLatencySegment[] = []
  const groupSize = segmentsPerGroup.value
  for (const day of props.days) {
    const offset = day.startSegment ?? 0
    for (let i = 0; i < day.segments.length; i++) {
      const seg = day.segments[i]
      const actualIdx = offset + i
      const isGroupStart = result.length > 0 && (actualIdx % groupSize === 0)
      result.push({
        date: day.date,
        segIdx: actualIdx,
        p50: seg.p50Ms,
        p95: seg.p95Ms,
        p80: seg.p80Ms,
        samples: seg.samples,
        isGroupStart,
      })
    }
  }
  return result
})

const maxValue = computed(() => {
  let max = 0
  for (const fs of flatSegments.value) {
    const val = fs.p95 ?? fs.p80 ?? fs.p50
    if (val != null && val > max) max = val
  }
  return roundMaxToMagnitude(max)
})

// Smallest positive plotted value, backed off 20% so the shortest bar keeps
// visible height. Strictly positive because it feeds log10 in barHeight.
const floorValue = computed(() => {
  let min = Infinity
  for (const fs of flatSegments.value) {
    for (const val of [fs.p50, fs.p80, fs.p95]) {
      if (val != null && val > 0 && val < min) min = val
    }
  }
  if (min === Infinity) return 1
  return min * 0.8
})

const latestP50 = computed(() => {
  for (let i = flatSegments.value.length - 1; i >= 0; i--) {
    if (flatSegments.value[i].p50 != null) return flatSegments.value[i].p50
  }
  return null
})

// Log scale: response time spans ~100ms (warm) to tens of seconds (cold start /
// queueing). On a linear scale one cold-start spike flattens every normal
// bar onto the baseline; log keeps the day-to-day variation readable while
// spikes still stand out.
function barHeight(value: number | null): string {
  return segmentBarHeight(value, {
    maxValue: maxValue.value,
    scaleMode: 'log-floor',
    floorValue: floorValue.value,
  })
}

function segmentTimeLabel(segIdx: number): string {
  return sharedSegmentTimeLabel(segIdx, props.segmentMinutes)
}
</script>
