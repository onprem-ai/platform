<template>
  <div class="space-y-1.5">
    <div class="flex items-center gap-2">
      <span class="text-xs font-medium" :class="available ? 'text-foreground' : 'text-muted-foreground/50'">
        {{ label }}
      </span>
      <span v-if="sublabel" class="text-xs text-muted-foreground" :class="{ 'opacity-40': !available }">
        {{ sublabel }}
      </span>
      <span
        v-if="!available"
        class="ml-auto text-[10px] font-medium text-muted-foreground/50 uppercase tracking-wide"
      >
        Not configured
      </span>
    </div>

    <div class="relative h-7">
      <!-- Single continuous bar — wider gap at day boundaries -->
      <div class="flex rounded-sm overflow-hidden h-full">
        <div
          v-for="(fs, idx) in flatSegments"
          :key="idx"
          class="flex-1 transition-opacity cursor-default"
          :class="[segmentClass(fs.segment, hoveredIdx === idx), fs.isGroupStart ? 'ml-[3px]' : (idx > 0 ? 'ml-px' : '')]"
          :style="{ '--bar-color': segmentBarColor(fs.segment) }"
          @mouseenter="available ? (hoveredIdx = idx, isLocalHover = true) : undefined"
          @mouseleave="hoveredIdx = null; isLocalHover = false"
        />
      </div>

      <!-- Tooltip -->
      <div
        v-if="isLocalHover && hoveredIdx != null && flatSegments[hoveredIdx]"
        class="absolute bottom-full mb-2 z-10 whitespace-nowrap rounded-md bg-popover border border-border px-3 py-2 text-xs shadow-md pointer-events-none"
        :style="tooltipPosition"
      >
        <div class="font-medium text-foreground mb-0.5">{{ formatDate(flatSegments[hoveredIdx].date) }}</div>
        <div class="text-muted-foreground">{{ segmentLabel(flatSegments[hoveredIdx].segIdx) }}</div>
        <div :class="segmentTextClass(flatSegments[hoveredIdx].segment)" class="mt-0.5">
          {{ segmentSuccessLabel(flatSegments[hoveredIdx].segment) }}
        </div>
        <div v-if="flatSegments[hoveredIdx].segment.message" class="text-muted-foreground mt-0.5">
          {{ flatSegments[hoveredIdx].segment.message }}
        </div>
        <div v-if="flatSegments[hoveredIdx].segment.averageLatencyMs != null" class="mt-0.5">
          <span class="text-muted-foreground">Latency: </span>
          <span class="text-foreground">{{ Math.round(flatSegments[hoveredIdx].segment.averageLatencyMs!) }} ms</span>
        </div>
      </div>
    </div>

    <div class="flex justify-between text-[10px] text-muted-foreground font-mono" :class="{ 'opacity-40': !available }">
      <span>{{ days.length === 1 ? 'Today' : formatDateShort(days[0].date) }}</span>
      <span>{{ uptimePercent !== null ? `${uptimePercent.toFixed(2)}%` : 'N/A' }}</span>
      <span>Now</span>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed } from 'vue'
import { useHoverSync } from '@/composables/useHoverSync'
import { useSegmentBar, segmentTimeLabel } from '@/composables/useSegmentBar'
import { formatDate, formatDateShort } from '@/utils/formatDate'

type SegmentStatus =
  | 'operational'
  | 'disrupted'
  | 'outage'
  | 'not_deployed'
  | 'deploying'
  | 'saturated'
  | 'maintenance'

export interface UptimeSegment {
  status: SegmentStatus
  uptimePercent?: number
  averageLatencyMs?: number
  message?: string
}

export interface UptimeDay {
  date: string
  startSegment: number
  segments: UptimeSegment[]
}

interface FlatSegment {
  date: string
  segIdx: number
  segment: UptimeSegment
  isGroupStart: boolean
}

const props = defineProps<{
  label: string
  sublabel?: string
  available: boolean
  days: UptimeDay[]
  segmentMinutes: number
  timezone?: string
  /** The bar's uptime over the whole window, as the control plane computed it. */
  uptimePercent: number | null
}>()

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
  const groupSize = segmentsPerGroup.value
  for (const day of props.days) {
    const offset = day.startSegment ?? 0
    for (let i = 0; i < day.segments.length; i++) {
      const actualIdx = offset + i
      const isGroupStart = result.length > 0 && (actualIdx % groupSize === 0)
      result.push({ date: day.date, segIdx: actualIdx, segment: day.segments[i], isGroupStart })
    }
  }
  return result
})

function segmentLabel(segIdx: number): string {
  return segmentTimeLabel(segIdx, props.segmentMinutes, {
    spaced: true,
    timezoneSuffix: props.timezone ? tzAbbreviation.value : undefined,
  })
}

const tzAbbreviation = computed(() => {
  if (!props.timezone) return ''
  try {
    const formatter = new Intl.DateTimeFormat('en-US', { timeZone: props.timezone, timeZoneName: 'short' })
    const parts = formatter.formatToParts(new Date())
    return parts.find(p => p.type === 'timeZoneName')?.value ?? ''
  } catch {
    return ''
  }
})

const SEGMENT_CLASSES: Record<string, [string, string]> = {
  not_deployed: ['bg-muted-foreground/25', 'bg-muted-foreground/15'],
  deploying: ['uptime-deploying-highlighted', 'uptime-deploying'],
  operational: ['bg-primary brightness-125', 'bg-primary/70'],
  disrupted: ['uptime-dynamic-bar', 'uptime-dynamic-bar-unhighlighted'],
  maintenance: ['bg-sky-500 brightness-125', 'bg-sky-500/70'],
  saturated: ['bg-amber-500 brightness-110', 'bg-amber-500/70'],
}
const SEGMENT_CLASS_DEFAULT: [string, string] = ['uptime-dynamic-bar', 'uptime-dynamic-bar-unhighlighted']
const SEGMENT_CLASS_UNAVAILABLE: [string, string] = ['bg-muted-foreground/30', 'bg-muted-foreground/20']

function segmentClass(segment: UptimeSegment, highlighted: boolean): string {
  if (!props.available) return SEGMENT_CLASS_UNAVAILABLE[highlighted ? 0 : 1]
  const pair = SEGMENT_CLASSES[segment.status] ?? SEGMENT_CLASS_DEFAULT
  return pair[highlighted ? 0 : 1]
}

/**
 * Convert RGB [r,g,b] (0-255) to HSL string for CSS.
 */
function rgbToHslString(r: number, g: number, b: number): string {
  const rr = r / 255, gg = g / 255, bb = b / 255
  const max = Math.max(rr, gg, bb), min = Math.min(rr, gg, bb)
  const diff = max - min
  let h = 0, s = 0, l = (max + min) / 2
  if (diff !== 0) {
    s = l > 0.5 ? diff / (2 - max - min) : diff / (max + min)
    if (max === rr) h = ((gg - bb) / diff + (gg < bb ? 6 : 0)) * 60
    else if (max === gg) h = ((bb - rr) / diff + 2) * 60
    else h = ((rr - gg) / diff + 4) * 60
  }
  return `hsl(${Math.round(h)}, ${Math.round(s * 100)}%, ${Math.round(l * 100)}%)`
}

/**
 * Compute a bar fill color based on uptime percent.
 *
 * Uses RGB interpolation in the transition zone (40-70%) to avoid passing
 * through green on the hue wheel. Three segments:
 *   - 70-100% -> teal HSL, desaturates and darkens
 *   - 40-70%  -> cross-fade from teal RGB to rust RGB (no green)
 *   - 0-40%   -> rust HSL to red HSL
 *
 * Returns undefined for operational / not_deployed / deploying / saturated / maintenance.
 */
function segmentBarColor(segment: UptimeSegment): string | undefined {
  if (segment.status === 'operational') return undefined
  if (segment.status === 'not_deployed' || segment.status === 'deploying' || segment.status === 'saturated' || segment.status === 'maintenance') return undefined
  const pct = Math.max(0, Math.min(100, segment.uptimePercent ?? 0))

  if (pct >= 80) {
    // 80-100%: teal hue, desaturate and darken
    const t = (pct - 80) / 20
    const sat = Math.round(25 + (80 - 25) * t)
    const light = Math.round(35 + (45 - 35) * t)
    return `hsl(175, ${sat}%, ${light}%)`
  }

  // Pre-computed RGB endpoints for cross-fade (no hue interpolation)
  // hsl(175, 25%, 35%) -> ~[67, 96, 93] (dark muted teal)
  const tealRgb: [number, number, number] = [67, 96, 93]
  // hsl(15, 55%, 37%) -> ~[146, 76, 43] (muted rust)
  const rustRgb: [number, number, number] = [146, 76, 43]
  // hsl(0, 90%, 40%) -> ~[194, 10, 10] (red)
  const redRgb: [number, number, number] = [194, 10, 10]

  if (pct >= 50) {
    // 50-80%: RGB cross-fade from rust at 50% to teal at 80%.
    const t = (pct - 50) / 30  // 0 at 50%, 1 at 80%
    const r = Math.round(rustRgb[0] + (tealRgb[0] - rustRgb[0]) * t)
    const g = Math.round(rustRgb[1] + (tealRgb[1] - rustRgb[1]) * t)
    const b = Math.round(rustRgb[2] + (tealRgb[2] - rustRgb[2]) * t)
    return rgbToHslString(r, g, b)
  }

  // 0-50%: RGB cross-fade from red at 0% to rust at 50%.
  const t = pct / 50  // 0 at 0%, 1 at 50%
  const r = Math.round(redRgb[0] + (rustRgb[0] - redRgb[0]) * t)
  const g = Math.round(redRgb[1] + (rustRgb[1] - redRgb[1]) * t)
  const b = Math.round(redRgb[2] + (rustRgb[2] - redRgb[2]) * t)
  return rgbToHslString(r, g, b)
}

function segmentTextClass(segment: UptimeSegment): string {
  if (segment.status === 'not_deployed') return 'text-muted-foreground/50'
  if (segment.status === 'deploying') return 'text-primary/60'
  if (segment.status === 'operational') return 'text-primary'
  if (segment.status === 'disrupted') return 'text-orange-500'
  if (segment.status === 'maintenance') return 'text-sky-500'
  if (segment.status === 'saturated') return 'text-amber-500'
  return 'text-red-500'
}

function segmentSuccessLabel(segment: UptimeSegment): string {
  if (segment.status === 'not_deployed') return 'Not deployed'
  if (segment.status === 'deploying') return 'Deploying'
  if (segment.status === 'operational') return '100% success rate'
  if (segment.status === 'maintenance') return 'Planned maintenance'
  if (segment.status === 'saturated') return 'Saturated: busy, not down'
  return `${Math.round(segment.uptimePercent ?? 0)}% success rate`
}

</script>

<style scoped>
/* Non-100% success rate bar: fill color driven by --bar-color CSS variable.
   Highlight on hover via opacity change instead of brightness filter (which
   doesn't play well with CSS custom properties on background-color). */
.uptime-dynamic-bar {
  background-color: var(--bar-color, hsl(35, 60%, 40%));
}
.uptime-dynamic-bar-unhighlighted {
  background-color: var(--bar-color, hsl(35, 60%, 40%));
  opacity: 0.7;
}

/* Diagonal stripe pattern for "deploying" segments (downloading or loading a model) */
.uptime-deploying,
.uptime-deploying-highlighted {
  background-color: hsl(var(--primary) / 0.15);
  background-image: repeating-linear-gradient(
    45deg,
    transparent,
    transparent 3px,
    hsl(var(--primary) / 0.2) 3px,
    hsl(var(--primary) / 0.2) 6px
  );
}
.uptime-deploying-highlighted {
  background-color: hsl(var(--primary) / 0.25);
  background-image: repeating-linear-gradient(
    45deg,
    transparent,
    transparent 3px,
    hsl(var(--primary) / 0.35) 3px,
    hsl(var(--primary) / 0.35) 6px
  );
}
</style>
