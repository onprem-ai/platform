import { computed, type ComputedRef, type Ref } from 'vue'

/**
 * Shared math and label helpers for the segment bar-chart family
 * (UptimeBar, LatencyBar, EventsDots, TokenUsageBar, PassthroughRequestBar).
 * Each component keeps its own template and data mapping; the grouping,
 * scaling, and label logic lives here so the variants cannot drift apart
 * (extracted for issue #416).
 */

// En-dash time-range separator (UI text). Escaped so this .ts source stays ASCII-only.
const EN_DASH_SEPARATOR = '\u2013'

/**
 * Number of flat segments per visual group.
 * 24h view (10min segments): group by hour (6 per group).
 * 3d/30d views (30min/360min segments): group by day.
 */
export function computeSegmentsPerGroup(segmentMinutes: number): number {
  if (segmentMinutes < 30) {
    return 60 / segmentMinutes
  }
  return 24 * 60 / segmentMinutes
}

/**
 * Round a chart maximum up to a clean value at its own order of magnitude
 * (e.g. 742 -> 800, 4200 -> 5000). Returns 100 when there is no positive data.
 */
export function roundMaxToMagnitude(max: number): number {
  if (max <= 0) return 100
  const magnitude = Math.pow(10, Math.floor(Math.log10(max)))
  return Math.ceil(max / magnitude) * magnitude
}

export interface BarHeightOptions {
  maxValue: number
  /**
   * - 'linear': value / maxValue
   * - 'log': log10(value + 1) / log10(maxValue + 1); the +1 keeps zero safe
   * - 'log-floor': log10 range between a strictly positive floorValue and
   *   maxValue, clamping smaller values to the floor. Used when the data is
   *   never zero but spans orders of magnitude (e.g. TTFT latency).
   */
  scaleMode: 'linear' | 'log' | 'log-floor'
  /** Required for 'log-floor'. Must be strictly positive (it feeds log10). */
  floorValue?: number
}

/** CSS height percentage for one bar segment. Plotted bars keep a 1% minimum height. */
export function segmentBarHeight(value: number | null, options: BarHeightOptions): string {
  if (value == null) return '0%'
  if (options.scaleMode === 'log-floor') {
    if (options.floorValue == null || options.floorValue <= 0) {
      throw new Error('segmentBarHeight: log-floor scale mode requires a positive floorValue')
    }
    const logRange = Math.log10(options.maxValue) - Math.log10(options.floorValue)
    if (logRange <= 0) return '0%'
    const clamped = Math.max(value, options.floorValue)
    const pct = Math.max(1, ((Math.log10(clamped) - Math.log10(options.floorValue)) / logRange) * 100)
    return `${pct}%`
  }
  if (value <= 0 || options.maxValue <= 0) return '0%'
  if (options.scaleMode === 'log') {
    const pct = Math.max(1, (Math.log10(value + 1) / Math.log10(options.maxValue + 1)) * 100)
    return `${pct}%`
  }
  const pct = Math.max(1, (value / options.maxValue) * 100)
  return `${pct}%`
}

export interface SegmentTimeLabelOptions {
  /** Put spaces around the en-dash ("08:00 - 08:30" style used by UptimeBar). */
  spaced?: boolean
  /**
   * Timezone abbreviation appended after the range. Appended whenever
   * provided, even as an empty string (UptimeBar keeps the trailing space
   * when the Intl abbreviation lookup resolves empty).
   */
  timezoneSuffix?: string
}

/** Clock-time range label for a segment, e.g. "08:00-08:30" (en-dash separator). */
export function segmentTimeLabel(
  segIdx: number,
  segmentMinutes: number,
  options: SegmentTimeLabelOptions = {},
): string {
  const startMin = segIdx * segmentMinutes
  const endMin = (segIdx + 1) * segmentMinutes
  const formatMinutesAsClock = (m: number): string => {
    const h = Math.floor((m % 1440) / 60)
    const min = m % 60
    return String(h).padStart(2, '0') + ':' + String(min).padStart(2, '0')
  }
  const separator = options.spaced ? ` ${EN_DASH_SEPARATOR} ` : EN_DASH_SEPARATOR
  const range = formatMinutesAsClock(startMin) + separator + formatMinutesAsClock(endMin % 1440)
  return options.timezoneSuffix != null ? `${range} ${options.timezoneSuffix}` : range
}

export interface UseSegmentBarInput {
  segmentMinutes: () => number
  /** Total flattened segment count; drives the tooltip x-position. */
  segmentCount: () => number
  hoveredIdx: Ref<number | null>
}

export interface UseSegmentBarReturn {
  segmentsPerGroup: ComputedRef<number>
  /** The hovered segment's centre, for SegmentTooltip. */
  tooltipPosition: ComputedRef<Record<string, string>>
}

/** Reactive helpers shared by every segment bar component. */
export function useSegmentBar(input: UseSegmentBarInput): UseSegmentBarReturn {
  const segmentsPerGroup = computed(() => computeSegmentsPerGroup(input.segmentMinutes()))
  const tooltipPosition = computed<Record<string, string>>((): Record<string, string> => {
    if (input.hoveredIdx.value == null) return {}
    const pct = ((input.hoveredIdx.value + 0.5) / input.segmentCount()) * 100
    return { left: `${pct}%` }
  })
  return { segmentsPerGroup, tooltipPosition }
}
