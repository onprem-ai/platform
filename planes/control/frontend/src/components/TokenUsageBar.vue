<template>
  <div class="space-y-1">
    <div class="flex items-center gap-2">
      <span class="text-base font-semibold text-foreground">
        {{ label }}
      </span>
      <span class="ml-auto flex items-center gap-2 text-xs font-mono text-muted-foreground">
        <span>{{ computeUnits ? 'CU:' : 'tokens:' }}</span>
        <span class="flex items-center gap-1">
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5" :class="computeUnits ? 'bg-blue-400/80' : 'bg-blue-500/80'" />
          <template v-if="windowPrefillTotal > 0">{{ formatTokenCount(windowPrefillTotal) }}</template>
          prefill{{ computeUnits ? ' ×1' : '' }}
        </span>
        <span class="flex items-center gap-1">
          <span class="inline-block w-1.5 h-1.5 rounded-sm mr-0.5" :class="computeUnits ? 'bg-violet-500/80' : 'bg-emerald-500/80'" />
          <template v-if="windowDecodeTotal > 0">{{ formatTokenCount(windowDecodeTotal) }}</template>
          decode{{ computeUnits ? ' ×5' : '' }}
        </span>
        <span class="text-muted-foreground">
          | {{ ratio }} ratio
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
                 the same background; bars paint on top of it. -->
            <div class="absolute bottom-0 left-0 right-0 bg-muted-foreground/10" style="height: 100%" />
            <!-- Output/decode bar (bottom, green; violet in CU mode -- adjacent hue to the prefill blue, harmonic instead of alarm-orange) -->
            <div
              v-if="displayOutput(fs) > 0"
              class="absolute bottom-0 left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="computeUnits
                ? (hoveredIdx === idx ? 'bg-violet-500/80' : 'bg-violet-500/50')
                : (hoveredIdx === idx ? 'bg-emerald-500/80' : 'bg-emerald-500/50')"
              :style="{ height: barHeight(displayOutput(fs)) }"
            />
            <!-- Input/prefill bar (stacked on top, blue) -->
            <div
              v-if="displayInput(fs) > 0"
              class="absolute left-0 right-0 rounded-t-[1px] transition-opacity"
              :class="computeUnits
                ? (hoveredIdx === idx ? 'bg-blue-400/80' : 'bg-blue-400/50')
                : (hoveredIdx === idx ? 'bg-blue-500/80' : 'bg-blue-500/50')"
              :style="{ bottom: barHeight(displayOutput(fs)), height: barHeight(displayInput(fs)) }"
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
          <div class="grid grid-cols-[auto_auto_auto_auto] gap-x-3" data-testid="token-usage-figures">
            <span />
            <span class="text-right text-muted-foreground">{{ computeUnits ? 'CU' : 'tokens' }}</span>
            <span class="text-right text-muted-foreground">avg tok/s</span>
            <span class="text-right text-muted-foreground">max tok/s</span>
            <template v-for="row in tooltipRows(flatSegments[hoveredIdx])" :key="row.label">
              <span class="flex items-center gap-1.5 text-muted-foreground">
                <span class="inline-block w-1.5 h-1.5 rounded-sm" :class="row.dotClass" />
                {{ row.label }}
              </span>
              <span class="text-right text-foreground">{{ formatTokenCount(row.amount) }}</span>
              <span class="text-right text-foreground">{{ formatTokensPerSecond(row.average) }}</span>
              <span class="text-right text-foreground">{{ formatTokensPerSecond(row.maximum) }}</span>
            </template>
            <span class="text-muted-foreground">Total</span>
            <span class="text-right text-foreground font-medium">{{ formatTokenCount(displayInput(flatSegments[hoveredIdx]) + displayOutput(flatSegments[hoveredIdx])) }}</span>
          </div>
          <SegmentRequestFigures
            :total-requests="flatSegments[hoveredIdx].speed.total_requests"
            :median-in-flight="flatSegments[hoveredIdx].speed.median_requests_in_flight_while_busy"
            :show-in-flight="showInFlight"
            class="mt-1 border-t border-border pt-1"
          />
          <div class="mt-1 border-t border-border pt-1 text-[10px] text-muted-foreground">
            <div>avg includes idle time, max = busiest minute</div>
            <div v-if="showInFlight">median in flight = only while busy</div>
          </div>
        </SegmentTooltip>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import type { TokenDayData, TokenSegment } from '@/composables/useMonitoring'
import SegmentRequestFigures from '@/components/SegmentRequestFigures.vue'
import SegmentTooltip from '@/components/SegmentTooltip.vue'
import { useHoverSync } from '@/composables/useHoverSync'
import {
  useSegmentBar,
  segmentBarHeight,
  segmentTimeLabel as sharedSegmentTimeLabel,
} from '@/composables/useSegmentBar'
import { formatTokenCount, smartRound } from '@/utils/formatTokenCount'
import { formatDate } from '@/utils/formatDate'

interface FlatTokenSegment {
  date: string
  segIdx: number
  inputTokens: number
  outputTokens: number
  speed: TokenSegment
  isGroupStart: boolean
}

const DECODE_CU_WEIGHT = 5

const props = withDefaults(defineProps<{
  label?: string
  days: TokenDayData[]
  segmentMinutes: number
  height?: number
  logScale?: boolean
  computeUnits?: boolean
  /** Only for all models together: the API gateway does not record the requests in
   * flight per model or API gateway key. */
  showInFlight?: boolean
}>(), {
  label: 'Token Usage',
  height: 48,
  logScale: false,
  computeUnits: false,
  showInFlight: false,
})

function displayInput(fs: FlatTokenSegment): number {
  return fs.inputTokens
}

function displayOutput(fs: FlatTokenSegment): number {
  return props.computeUnits ? fs.outputTokens * DECODE_CU_WEIGHT : fs.outputTokens
}

function tooltipRows(fs: FlatTokenSegment) {
  return [
    {
      label: props.computeUnits ? 'Prefill ×1' : 'Prefill',
      dotClass: props.computeUnits ? 'bg-blue-400/80' : 'bg-blue-500/80',
      amount: displayInput(fs),
      average: fs.speed.average_input_tokens_per_second,
      maximum: fs.speed.maximum_input_tokens_per_second,
    },
    {
      label: props.computeUnits ? 'Decode ×5' : 'Decode',
      dotClass: props.computeUnits ? 'bg-violet-500/80' : 'bg-emerald-500/80',
      amount: displayOutput(fs),
      average: fs.speed.average_output_tokens_per_second,
      maximum: fs.speed.maximum_output_tokens_per_second,
    },
  ]
}

/** A few tokens in a quiet segment are not "0 tok/s". */
function formatTokensPerSecond(value: number): string {
  if (value > 0 && value < 0.1) return '<0.1'
  return value < 10 ? smartRound(value) : formatTokenCount(value)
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

const flatSegments = computed<FlatTokenSegment[]>(() => {
  const result: FlatTokenSegment[] = []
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
        inputTokens: seg.input_tokens,
        outputTokens: seg.output_tokens,
        speed: seg,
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
    const total = displayInput(fs) + displayOutput(fs)
    if (total > max) max = total
  }
  return max > 0 ? max * 1.1 : 100
})

const windowPrefillTotal = computed(() => {
  return flatSegments.value.reduce((acc, fs) => acc + displayInput(fs), 0)
})

const windowDecodeTotal = computed(() => {
  return flatSegments.value.reduce((acc, fs) => acc + displayOutput(fs), 0)
})

const ratio = computed(() => {
  const prefill = windowPrefillTotal.value
  const decode = windowDecodeTotal.value
  if (decode === 0) return '0:1'
  return `${Math.ceil(prefill / decode)}:1`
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
