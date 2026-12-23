<template>
  <div class="space-y-2">
    <div class="flex items-center gap-2 mt-2">
      <span class="ml-auto flex items-center gap-2 text-xs font-mono text-muted-foreground">
        <span>unsuccessful:</span>
        <Loader2
          v-if="state === 'loading'"
          class="h-3 w-3 animate-spin"
          aria-label="Loading"
          data-testid="unsuccessful-requests-loading"
        />
        <span v-else-if="state === 'failed'" data-testid="unsuccessful-requests-failed">not loaded</span>
        <template v-else>
          <span
            v-for="each in countByGroup(series.unsuccessful_requests_by_reason)"
            :key="each.group.id"
            class="flex items-center gap-1"
            :data-testid="`unsuccessful-requests-${each.group.id}`"
          >
            <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5" :class="each.group.colorClass" />
            {{ formatTokenCount(each.total) }} {{ each.group.label }}
          </span>
          <span data-testid="unsuccessful-requests-share">
            | {{ formatTokenCount(series.unsuccessful_requests) }} / {{ formatTokenCount(series.total_requests) }}
            ({{ formatUnsuccessfulPercent(series.unsuccessful_percent) }})
          </span>
          <InfoHint :text="reasonsText" label="Unsuccessful requests by reason" />
        </template>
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
            data-testid="unsuccessful-requests-segment"
            @mouseenter="hoveredIdx = idx; isLocalHover = true"
            @mouseleave="hoveredIdx = null; isLocalHover = false"
          >
            <!-- Gray track: always rendered so filled and empty segments share
                 the same background; the bar paints on top of it. -->
            <div class="absolute bottom-0 left-0 right-0 bg-muted-foreground/10" style="height: 100%" />
            <!-- The bar's height is the segment's total; the groups share it by their counts. -->
            <div
              v-if="fs.segment.unsuccessful_requests > 0"
              class="absolute bottom-0 left-0 right-0 flex flex-col-reverse overflow-hidden rounded-t-[1px] transition-opacity"
              :class="hoveredIdx === idx ? 'opacity-100' : 'opacity-80'"
              :style="{ height: barHeight(fs.segment.unsuccessful_requests) }"
            >
              <div
                v-for="each in fs.groups"
                :key="each.group.id"
                class="min-h-0"
                :class="each.group.colorClass"
                :style="{ flex: `${each.total} 1 0%` }"
              />
            </div>
          </div>
        </div>

        <!-- Tooltip -->
        <div
          v-if="state === 'ready' && isLocalHover && hovered"
          class="absolute bottom-full mb-2 z-10 whitespace-nowrap rounded-md bg-popover border border-border px-3 py-2 text-xs shadow-md pointer-events-none"
          :style="tooltipPosition"
          data-testid="unsuccessful-requests-tooltip"
        >
          <div class="font-medium text-foreground mb-1">{{ formatDate(hovered.date) }}</div>
          <div class="text-muted-foreground mb-1">{{ segmentTimeLabel(hovered.segIdx, segmentMinutes) }}</div>
          <div v-for="each in hovered.reasons" :key="each.reason" class="flex items-center gap-1.5">
            <span class="inline-block w-1.5 h-1.5 rounded-sm" :class="unsuccessfulReasonGroup(each.reason).colorClass" />
            <span class="text-muted-foreground">{{ unsuccessfulReasonLabel(each.reason) }}:</span>
            <span class="text-foreground font-medium">{{ formatTokenCount(each.total) }}</span>
          </div>
          <div class="mt-1.5 pt-1.5 border-t border-border/40 text-muted-foreground">
            {{ formatTokenCount(hovered.segment.unsuccessful_requests) }}
            / {{ formatTokenCount(hovered.segment.total_requests) }}
            ({{ formatUnsuccessfulPercent(hovered.segment.unsuccessful_percent) }}) unsuccessful
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import InfoHint from '@/components/InfoHint.vue'
import type { UnsuccessfulRequestsSegment, UnsuccessfulRequestsSeries } from '@/composables/useMonitoring'
import { useHoverSync } from '@/composables/useHoverSync'
import {
  useSegmentBar,
  roundMaxToMagnitude,
  segmentBarHeight,
  segmentTimeLabel,
} from '@/composables/useSegmentBar'
import { formatTokenCount } from '@/utils/formatTokenCount'
import { formatDate } from '@/utils/formatDate'
import {
  countByGroup,
  formatUnsuccessfulPercent,
  unsuccessfulReasonGroup,
  unsuccessfulReasonLabel,
} from '@/utils/unsuccessfulRequests'

interface FlatSegment {
  date: string
  segIdx: number
  isGroupStart: boolean
  segment: UnsuccessfulRequestsSegment
  reasons: { reason: string; total: number }[]
  groups: ReturnType<typeof countByGroup>
}

const props = withDefaults(defineProps<{
  series: UnsuccessfulRequestsSeries
  segmentMinutes: number
  /** Until the control plane answered, the lane shows no numbers. */
  state: 'loading' | 'failed' | 'ready'
  height?: number
  logScale?: boolean
}>(), {
  height: 28,
  logScale: false,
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

const flatSegments = computed<FlatSegment[]>(() => {
  const result: FlatSegment[] = []
  for (const day of props.series.days) {
    day.segments.forEach((segment, i) => {
      const segIdx = (day.start_segment ?? 0) + i
      const reasons = Object.entries(segment.unsuccessful_requests_by_reason)
        .map(([reason, total]) => ({ reason, total }))
        .sort((a, b) => b.total - a.total)
      result.push({
        date: day.date,
        segIdx,
        isGroupStart: result.length > 0 && segIdx % segmentsPerGroup.value === 0,
        segment,
        reasons,
        groups: countByGroup(reasons),
      })
    })
  }
  return result
})

const hovered = computed(() =>
  hoveredIdx.value === null ? undefined : flatSegments.value[hoveredIdx.value],
)

const maxValue = computed(() =>
  roundMaxToMagnitude(
    flatSegments.value.reduce((max, fs) => Math.max(max, fs.segment.unsuccessful_requests), 0),
  ),
)

function barHeight(value: number): string {
  return segmentBarHeight(value, {
    maxValue: maxValue.value,
    scaleMode: props.logScale ? 'log' : 'linear',
  })
}

const reasonsText = computed(() => {
  const reasons = props.series.unsuccessful_requests_by_reason
  if (reasons.length === 0) return 'No unsuccessful requests in this period.'
  return reasons
    .map(each => `${unsuccessfulReasonLabel(each.reason)}: ${each.total.toLocaleString()}`)
    .join('\n')
})
</script>
