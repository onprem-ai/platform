<template>
  <div class="space-y-1" :data-testid="`events-lane`" :data-lane-label="label">
    <div class="flex items-center gap-1.5">
      <span
        class="text-xs font-medium"
        :class="unavailable ? 'text-muted-foreground/50' : 'text-foreground'"
      >
        {{ label }}
      </span>
      <span
        v-if="unavailable"
        class="inline-flex text-muted-foreground"
        data-testid="events-lane-unavailable"
        :title="unavailableReason ?? undefined"
        :aria-label="unavailableReason ?? undefined"
      >
        <Info class="h-3.5 w-3.5" />
      </span>
      <span
        v-if="partialReason !== null"
        class="inline-flex text-amber-500"
        data-testid="events-lane-partial"
        :title="partialReason"
        :aria-label="partialReason"
      >
        <AlertTriangle class="h-3.5 w-3.5" />
      </span>
    </div>

    <div class="relative h-5">
      <div class="flex h-full rounded-sm overflow-hidden" :class="{ 'opacity-40': unavailable }">
        <div
          v-for="(fs, idx) in flatSegments"
          :key="idx"
          data-testid="events-segment"
          class="flex-1 flex flex-col items-center justify-center gap-px transition-colors"
          :class="[
            hoveredIdx === idx ? 'bg-muted-foreground/25' : 'bg-muted-foreground/10',
            fs.isGroupStart ? 'ml-[3px]' : (idx > 0 ? 'ml-px' : ''),
            fs.segment.count > 0 && !unavailable ? 'cursor-pointer' : 'cursor-default',
          ]"
          @mouseenter="hoveredIdx = idx; isLocalHover = true"
          @mouseleave="hoveredIdx = null; isLocalHover = false"
          @click="onSegmentClick(fs)"
        >
          <span
            v-for="(entry, entryIdx) in fs.segment.entries"
            :key="entryIdx"
            class="block h-1 w-1 max-w-full rounded-full"
            :class="SEVERITY_DOT_CLASSES[entry.severity]"
          />
        </div>
      </div>

      <div
        v-if="isLocalHover && hoveredIdx != null && flatSegments[hoveredIdx]"
        class="absolute bottom-full mb-2 z-10 whitespace-nowrap rounded-md bg-popover border border-border px-3 py-2 text-xs shadow-md pointer-events-none"
        :style="tooltipPosition"
      >
        <div class="font-medium text-foreground mb-0.5">{{ formatDate(flatSegments[hoveredIdx].date) }}</div>
        <div class="text-muted-foreground">{{ segmentLabel(flatSegments[hoveredIdx].segIdx) }}</div>
        <div v-if="unavailable" class="text-muted-foreground mt-0.5">{{ unavailableReason }}</div>
        <div v-else-if="flatSegments[hoveredIdx].segment.entries.length === 0" class="text-muted-foreground mt-0.5">
          No events
        </div>
        <div
          v-for="(entry, entryIdx) in flatSegments[hoveredIdx].segment.entries"
          v-else
          :key="entryIdx"
          class="mt-0.5 flex items-center gap-1.5"
        >
          <span class="inline-block h-1.5 w-1.5 rounded-full" :class="SEVERITY_DOT_CLASSES[entry.severity]" />
          <span class="text-foreground">{{ entry.count }}&times; {{ entry.title }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { AlertTriangle, Info } from 'lucide-vue-next'
import { useHoverSync } from '@/composables/useHoverSync'
import { useSegmentBar, segmentTimeLabel } from '@/composables/useSegmentBar'
import type { TimelineDay, TimelineSegment, TimelineSeverity } from '@/composables/useStatus'
import { formatDate } from '@/utils/formatDate'

interface FlatSegment {
  date: string
  segIdx: number
  segment: TimelineSegment
  isGroupStart: boolean
}

export interface EventsSegmentClick {
  date: string
  segIdx: number
}

const props = withDefaults(defineProps<{
  label: string
  days: TimelineDay[]
  segmentMinutes: number
  unavailableReason?: string | null
  /** The lane is drawn normally but some of its sources could not be read. */
  partialReason?: string | null
}>(), {
  unavailableReason: null,
  partialReason: null,
})

const emit = defineEmits<{
  'segment-click': [EventsSegmentClick]
}>()

const SEVERITY_DOT_CLASSES: Record<TimelineSeverity, string> = {
  critical: 'bg-red-500',
  warning: 'bg-amber-500',
  recovered: 'bg-emerald-500',
  action: 'bg-sky-500',
  info: 'bg-muted-foreground',
}

const hoveredIdx = useHoverSync()
const isLocalHover = ref(false)

const unavailable = computed(() => props.unavailableReason !== null)

// flatSegments is declared below; the getter only runs lazily inside a
// computed, after setup has finished, so this forward reference is safe.
const { segmentsPerGroup, tooltipPosition } = useSegmentBar({
  segmentMinutes: () => props.segmentMinutes,
  segmentCount: () => flatSegments.value.length,
  hoveredIdx,
})

const flatSegments = computed<FlatSegment[]>(() => {
  const result: FlatSegment[] = []
  const groupSize = segmentsPerGroup.value
  for (const day of props.days) {
    const offset = day.start_segment
    for (let i = 0; i < day.segments.length; i++) {
      const actualIdx = offset + i
      const isGroupStart = result.length > 0 && (actualIdx % groupSize === 0)
      result.push({ date: day.date, segIdx: actualIdx, segment: day.segments[i], isGroupStart })
    }
  }
  return result
})

function segmentLabel(segIdx: number): string {
  return segmentTimeLabel(segIdx, props.segmentMinutes, { spaced: true })
}

function onSegmentClick(fs: FlatSegment): void {
  if (fs.segment.count === 0) return
  emit('segment-click', { date: fs.date, segIdx: fs.segIdx })
}
</script>
