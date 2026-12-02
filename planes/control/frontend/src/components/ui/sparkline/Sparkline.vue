<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { VisXYContainer, VisLine, VisArea, VisAxis, VisStackedBar } from '@unovis/vue'

interface DataPoint {
  timestamp: number
  value: number
}

interface CombinedDataPoint {
  timestamp: number
  primaryValue?: number
  secondaryValue?: number
}

const props = withDefaults(defineProps<{
  data: DataPoint[]
  secondaryData?: DataPoint[]
  height?: number
  color?: string
  secondaryColor?: string
  secondaryLabel?: string
  secondaryLineCurve?: 'linear' | 'step' | 'stepAfter' | 'stepBefore'
  showAxis?: boolean
  unit?: string
  showArea?: boolean
  yMax?: number
  yMinCeiling?: number
  label?: string
  gridLines?: number[]
  decimals?: number
  squareCorners?: boolean
  topMarkerIntervalSeconds?: number
  /** Chart mark: 'line' (default) or 'bar' (one bar per data point). */
  variant?: 'line' | 'bar'
  /** Fixed time axis [start, end]. Without it the axis fits the data's own span, which
   * stretches a partly filled window across the whole chart. */
  xDomain?: [number, number]
  /** Spacing of the data points on the x axis; sizes bars for the whole domain rather
   * than for however many points are present. */
  dataStep?: number
}>(), {
  secondaryData: () => [],
  height: 60,
  color: '#3b82f6',
  secondaryColor: '#a1a1aa',
  secondaryLabel: '',
  secondaryLineCurve: 'linear',
  showAxis: false,
  unit: '',
  showArea: false,
  yMax: undefined,
  yMinCeiling: undefined,
  label: '',
  gridLines: () => [],
  decimals: undefined,
  squareCorners: false,
  topMarkerIntervalSeconds: undefined,
  variant: 'line',
  xDomain: undefined,
  dataStep: undefined,
})

const hasSecondarySeries = computed(() => props.secondaryData.length > 0)

// Samples are associated only by their explicit timestamps. A union preserves
// gaps in either metric instead of guessing that array positions correspond.
const combinedData = computed<CombinedDataPoint[]>(() => {
  const pointsByTimestamp = new Map<number, CombinedDataPoint>()
  for (const point of props.data) {
    pointsByTimestamp.set(point.timestamp, {
      ...pointsByTimestamp.get(point.timestamp),
      timestamp: point.timestamp,
      primaryValue: point.value,
    })
  }
  for (const point of props.secondaryData) {
    pointsByTimestamp.set(point.timestamp, {
      ...pointsByTimestamp.get(point.timestamp),
      timestamp: point.timestamp,
      secondaryValue: point.value,
    })
  }
  return [...pointsByTimestamp.values()].sort((left, right) => left.timestamp - right.timestamp)
})

const chartData = computed<DataPoint[] | CombinedDataPoint[]>(() =>
  hasSecondarySeries.value ? combinedData.value : props.data
)
const x = (point: DataPoint | CombinedDataPoint): number => point.timestamp
const y = (point: DataPoint): number => point.value
const primaryY = (point: CombinedDataPoint): number | undefined => point.primaryValue
const secondaryY = (point: CombinedDataPoint): number | undefined => point.secondaryValue

const yDomain = computed(() => {
  if (props.yMax !== undefined) {
    return [0, props.yMax]
  }
  if (props.yMinCeiling !== undefined) {
    const allValues = [
      ...props.data.map(point => point.value),
      ...props.secondaryData.map(point => point.value),
    ]
    const dataMax = allValues.reduce((maximum, value) => Math.max(maximum, value), 0)
    return [0, Math.max(dataMax, props.yMinCeiling)]
  }
  return undefined
})

const currentValue = computed(() => props.data.at(-1)?.value ?? null)
const currentSecondaryValue = computed(() => props.secondaryData.at(-1)?.value ?? null)

const formatValue = (value: number | null): string => {
  if (value === null) return '-'
  // Fixed decimal count requested by the caller (e.g. whole watts for power)
  if (props.decimals !== undefined) {
    if (value >= 1000) return `${(value / 1000).toFixed(1)}k`
    return value.toFixed(props.decimals)
  }
  if (value >= 1000) return `${(value / 1000).toFixed(1)}k`
  if (value >= 1) return value.toFixed(1)
  return value.toFixed(2)
}

const formattedValue = computed(() => formatValue(currentValue.value))
const formattedSecondaryValue = computed(() => formatValue(currentSecondaryValue.value))
const lineYAccessors = computed(() =>
  hasSecondarySeries.value ? [primaryY, secondaryY] : y
)
const lineColors = computed(() =>
  hasSecondarySeries.value ? [props.color, props.secondaryColor] : props.color
)

const topMarkerPositions = computed<number[]>(() => {
  if (!props.topMarkerIntervalSeconds || chartData.value.length < 2) return []
  const timestamps = chartData.value.map(point => point.timestamp)
  const [rangeStart, rangeEnd] = props.xDomain ?? [Math.min(...timestamps), Math.max(...timestamps)]
  if (rangeEnd <= rangeStart) return []

  const interval = props.topMarkerIntervalSeconds
  const firstMarker = Math.ceil(rangeStart / interval) * interval
  const positions: number[] = []
  for (let timestamp = firstMarker; timestamp <= rangeEnd; timestamp += interval) {
    positions.push(((timestamp - rangeStart) / (rangeEnd - rangeStart)) * 100)
  }
  return positions
})

const areaColor = computed(() => 'rgba(128, 128, 128, 0.3)')

// Bars are solid fills and read much heavier than the 1.5px line, so knock
// them back. color-mix keeps whatever color the caller passed (hex or CSS
// var) theme-aware instead of hardcoding an rgba.
const barColor = computed(() => `color-mix(in srgb, ${props.color} 55%, transparent)`)

// "Live" indicator dot in the top-right corner. Flashes on every `data` prop
// change so an operator can see the chart is being updated even when the
// numbers themselves are flat. Default state is a faint dot (ambient
// liveness signal); on update it snaps to full opacity / slightly larger,
// then fades back via CSS transition.
const flash = ref(false)
let flashTimer: ReturnType<typeof setTimeout> | null = null
watch(
  () => [props.data, props.secondaryData],
  () => {
    flash.value = true
    if (flashTimer) clearTimeout(flashTimer)
    // Hold the bright state long enough for the eye + render pipeline to
    // catch it, then let the CSS transition fade back to the ambient state.
    flashTimer = setTimeout(() => {
      flash.value = false
    }, 120)
  },
)
onBeforeUnmount(() => {
  if (flashTimer) clearTimeout(flashTimer)
})
</script>

<template>
  <div>
    <!-- Label above chart (when label prop is set) -->
    <div v-if="label" class="flex justify-between text-xs text-muted-foreground mb-0.5">
      <div v-if="hasSecondarySeries" class="flex items-center gap-3">
        <span class="flex items-center gap-1">
          <span class="h-0.5 w-3" :style="{ backgroundColor: color }" />
          {{ label }}
        </span>
        <span class="flex items-center gap-1">
          <span class="h-0.5 w-3" :style="{ backgroundColor: secondaryColor }" />
          {{ secondaryLabel }}
        </span>
      </div>
      <span v-else>{{ label }}</span>
      <!-- Grouped so the optional actions slot (e.g. metric picker) sits
           directly next to the values despite the justify-between row. -->
      <div class="flex items-center gap-3">
        <template v-if="hasSecondarySeries">
          <span>{{ label }} {{ formattedValue }}{{ unit }}</span>
          <span>{{ secondaryLabel }} {{ formattedSecondaryValue }}{{ unit }}</span>
        </template>
        <span v-else>{{ formattedValue }}{{ unit }}</span>
        <slot name="actions" />
      </div>
    </div>
  <div class="sparkline-wrapper" :class="{ 'sparkline-wrapper-square': squareCorners }">
    <!-- Value overlay in upper left (only when no label) -->
    <div v-if="!label" class="sparkline-value">
      <span class="text-xs font-mono text-muted-foreground">{{ formattedValue }}{{ unit }}</span>
    </div>
    <!-- "Live" dot in upper right — pulses on each data update -->
    <div class="live-indicator" :class="{ flash }" aria-hidden="true" />
    <template v-if="chartData.length > 0">
      <!-- Short top-edge ticks provide time cadence without a full x axis. -->
      <div v-if="topMarkerPositions.length > 0" class="top-marker-overlay">
        <div
          v-for="position in topMarkerPositions"
          :key="position"
          class="top-marker"
          :style="{ left: `${position}%` }"
        />
      </div>
      <!-- Grid lines overlay -->
      <div v-if="gridLines.length > 0 && yMax" class="grid-overlay">
        <div
          v-for="val in gridLines"
          :key="val"
          class="grid-line"
          :style="{ bottom: `${(val / yMax) * 100}%` }"
        />
      </div>
      <VisXYContainer
        :data="chartData"
        :height="height"
        :duration="0"
        :x-domain="xDomain"
        :yDomain="yDomain"
      >
        <template v-if="variant === 'bar'">
          <VisStackedBar
            :x="x"
            :y="hasSecondarySeries ? primaryY : y"
            :color="barColor"
            :bar-padding="0.25"
            :data-step="dataStep"
            :rounded-corners="squareCorners ? 0 : 2"
          />
          <VisLine
            v-if="hasSecondarySeries"
            :x="x"
            :y="secondaryY"
            :color="secondaryColor"
            :curve-type="secondaryLineCurve"
            :line-width="1.5"
          />
        </template>
        <template v-else>
          <VisArea v-if="showArea && !hasSecondarySeries" :x="x" :y="y" :color="areaColor" :opacity="1" />
          <VisLine :x="x" :y="lineYAccessors" :color="lineColors" :line-width="1.5" />
        </template>
        <VisAxis
          v-if="showAxis"
          type="y"
          :tick-format="(v: number) => v.toFixed(0)"
          :num-ticks="3"
        />
      </VisXYContainer>
    </template>
    <div v-else class="sparkline-empty">
      <span class="text-xs text-muted-foreground opacity-30">No data</span>
    </div>
  </div>
  </div>
</template>

<style scoped>
.sparkline-wrapper {
  position: relative;
  background: rgba(128, 128, 128, 0.1);
  border-radius: 4px;
  width: 100%;
  overflow: hidden; /* Prevent unovis chart from causing layout shift during init */
}

.sparkline-wrapper-square {
  border-radius: 0;
}

.sparkline-value {
  position: absolute;
  top: -3px;
  left: 4px;
  z-index: 2;
  pointer-events: none;
}

.top-marker-overlay {
  position: absolute;
  inset: 0;
  pointer-events: none;
  z-index: 2;
}

.top-marker {
  position: absolute;
  top: 0;
  width: 1px;
  height: 8px;
  background: currentColor;
  opacity: 0.35;
}

.grid-overlay {
  position: absolute;
  inset: 0;
  pointer-events: none;
  z-index: 1;
}

.grid-line {
  position: absolute;
  left: 0;
  right: 0;
  height: 1px;
  background: currentColor;
  opacity: 0.15;
}

.sparkline-empty {
  display: flex;
  align-items: center;
  justify-content: center;
  height: v-bind('height + "px"');
}

/* Live-update indicator dot. Ambient state: small + faint = "this chart is
 * alive but quiet right now". On data tick: snaps to bright + slightly
 * larger (the .flash class), then transitions back to ambient over ~500ms.
 * Using `transition: none` in the flash state makes the rise instant; the
 * fall uses the transition declared on the base rule. */
.live-indicator {
  position: absolute;
  top: 4px;
  right: 4px;
  width: 3px;
  height: 3px;
  border-radius: 50%;
  background: currentColor;
  opacity: 0.25;
  transition: opacity 500ms ease-out;
  pointer-events: none;
  z-index: 2;
}
.live-indicator.flash {
  opacity: 1;
  transition: none;
}
</style>
