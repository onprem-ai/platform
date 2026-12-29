<script setup lang="ts">
import { computed } from 'vue'
import { VisLine, VisStackedBar, VisXYContainer } from '@unovis/vue'
import { BarChart3 } from 'lucide-vue-next'
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import LiveChartWindowPicker from '@/components/LiveChartWindowPicker.vue'
import type { TimeSeriesPoint } from '@/types'
import type { GpuUsageHistory } from '@/stores/liveStats'
import {
  GPU_CHART_MEASURES,
  GPU_CHART_MEASURE_ORDER,
  useGpuChartMeasure,
} from '@/utils/gpuChartMeasure'

interface GpuMeasureChartPoint {
  timestamp: number
  valuesByGpu: Record<string, number>
}

interface GpuMeasureSeriesDescriptor {
  gpuId: string
  label: string
  color: string
  points: TimeSeriesPoint[]
}

const props = withDefaults(defineProps<{
  powerData: TimeSeriesPoint[]
  /** Every GPU of the node; the chart draws the picked measure of each. */
  gpus: GpuUsageHistory[]
  powerYMax: number
  /** Fixed time axis [start, end]. Without it the axis fits the data's own span. */
  xDomain?: [number, number]
  /** Spacing of the data points; sizes bars for the whole domain. */
  dataStep?: number
  height?: number
  topMarkerIntervalSeconds?: number
  /** The page's chart windows, offered in the chart's menu; picking one changes every
   * server's charts (the window lives in the page's URL). */
  windowMinutes?: number | null
  windowMinutesChoices?: number[] | null
  windowUnavailableReason?: string
  testId?: string
}>(), {
  xDomain: undefined,
  dataStep: undefined,
  height: 84,
  topMarkerIntervalSeconds: 60,
  windowMinutes: null,
  windowMinutesChoices: null,
  windowUnavailableReason: 'The usage charts are still loading.',
  testId: 'gpu-chart',
})

const emit = defineEmits<{
  (e: 'select-window', windowMinutes: number): void
}>()

// The measure drawn beside the power bars: one choice for the whole page.
const { measure, selectMeasure } = useGpuChartMeasure()
const display = computed(() => GPU_CHART_MEASURES[measure.value])

// One grey per GPU, darker with each: a shade is presentation, not data.
const measureDescriptors = computed<GpuMeasureSeriesDescriptor[]>(() =>
  props.gpus.map((gpu, index) => ({
    gpuId: gpu.gpu_uuid,
    label: gpu.gpu_label,
    color: `hsl(0 0% ${Math.max(25, 65 - index * 12)}%)`,
    points: gpu[display.value.field],
  })),
)

const measureData = computed<GpuMeasureChartPoint[]>(() => {
  const pointsByTimestamp = new Map<number, GpuMeasureChartPoint>()
  for (const descriptor of measureDescriptors.value) {
    for (const point of descriptor.points) {
      const chartPoint = pointsByTimestamp.get(point.timestamp) ?? {
        timestamp: point.timestamp,
        valuesByGpu: {},
      }
      chartPoint.valuesByGpu[descriptor.gpuId] = point.value
      pointsByTimestamp.set(point.timestamp, chartPoint)
    }
  }
  return [...pointsByTimestamp.values()].sort((left, right) => left.timestamp - right.timestamp)
})

const allTimestamps = computed(() => [
  ...props.powerData.map(point => point.timestamp),
  ...measureData.value.map(point => point.timestamp),
])
const xDomain = computed<[number, number] | undefined>(() => {
  if (props.xDomain) return props.xDomain
  if (allTimestamps.value.length === 0) return undefined
  return [Math.min(...allTimestamps.value), Math.max(...allTimestamps.value)]
})

const topMarkerPositions = computed<number[]>(() => {
  if (!xDomain.value || !props.topMarkerIntervalSeconds) return []
  const [rangeStart, rangeEnd] = xDomain.value
  if (rangeEnd <= rangeStart) return []
  const interval = props.topMarkerIntervalSeconds
  const firstMarker = Math.ceil(rangeStart / interval) * interval
  const positions: number[] = []
  for (let timestamp = firstMarker; timestamp <= rangeEnd; timestamp += interval) {
    positions.push(((timestamp - rangeStart) / (rangeEnd - rangeStart)) * 100)
  }
  return positions
})

const x = (point: TimeSeriesPoint | GpuMeasureChartPoint): number => point.timestamp
const powerY = (point: TimeSeriesPoint): number => point.value
// Unovis treats new accessor functions as a configuration change and renders
// the line immediately. In a hidden tab those D3 transitions pile up until
// the next animation frame. Only a change in GPU identity or order needs new
// accessors. Fresh samples still reach the container through measureData.
const gpuIds = computed<string[]>((previous) => {
  const ids = props.gpus.map(gpu => gpu.gpu_uuid)
  return previous && previous.length === ids.length && ids.every((id, index) => id === previous[index])
    ? previous
    : ids
})
const measureYAccessors = computed(() =>
  gpuIds.value.map(id => (point: GpuMeasureChartPoint): number | undefined => point.valuesByGpu[id])
)
const measureColors = computed(() =>
  measureDescriptors.value.map(descriptor => descriptor.color)
)
const currentPower = computed(() => props.powerData.at(-1)?.value ?? null)
const currentMeasures = computed(() => measureDescriptors.value.map(descriptor => ({
  gpuId: descriptor.gpuId,
  label: descriptor.label,
  color: descriptor.color,
  value: descriptor.points.at(-1)?.value ?? null,
})))
const barColor = 'color-mix(in srgb, var(--muted-foreground) 55%, transparent)'
</script>

<template>
  <div>
    <div class="mb-0.5 flex justify-between gap-4 text-xs text-muted-foreground">
      <div class="flex flex-wrap items-center gap-3">
        <span class="flex items-center gap-1">
          <span class="h-2.5 w-2.5 bg-muted-foreground/55" />
          Power
        </span>
        <span
          v-for="gpuMeasure in currentMeasures"
          :key="gpuMeasure.gpuId"
          class="flex items-center gap-1"
        >
          <span class="h-0.5 w-3" :style="{ backgroundColor: gpuMeasure.color }" />
          {{ gpuMeasure.label }} {{ display.seriesLabel }}
        </span>
      </div>
      <div class="flex flex-wrap items-center justify-end gap-3">
        <span>Power {{ currentPower?.toFixed(0) ?? '-' }} W</span>
        <span
          v-for="gpuMeasure in currentMeasures"
          :key="`value-${gpuMeasure.gpuId}`"
          :data-testid="`${testId}-value-${gpuMeasure.gpuId}`"
        >
          {{ gpuMeasure.label }} {{ gpuMeasure.value?.toFixed(0) ?? '-' }}{{ display.unit }}
        </span>
        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <button
              class="text-muted-foreground hover:text-foreground transition-colors"
              title="GPU measure and time window"
              :data-testid="`${testId}-menu`"
            >
              <BarChart3 class="h-3 w-3" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="w-44">
            <DropdownMenuLabel class="text-xs font-normal text-muted-foreground">GPU</DropdownMenuLabel>
            <DropdownMenuCheckboxItem
              v-for="option in GPU_CHART_MEASURE_ORDER"
              :key="option"
              :model-value="option === measure"
              :data-testid="`${testId}-measure-${option}`"
              @update:model-value="selectMeasure(option)"
            >
              {{ GPU_CHART_MEASURES[option].menuLabel }}
            </DropdownMenuCheckboxItem>
            <DropdownMenuSeparator />
            <LiveChartWindowPicker
              embedded
              :window-minutes="windowMinutes"
              :window-minutes-choices="windowMinutesChoices"
              :unavailable-reason="windowUnavailableReason"
              :test-id="`${testId}-window`"
              @select="(minutes: number) => emit('select-window', minutes)"
            />
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </div>

    <div class="chart-wrapper" :style="{ height: `${height}px` }">
      <div class="top-marker-overlay">
        <div
          v-for="position in topMarkerPositions"
          :key="position"
          class="top-marker"
          :style="{ left: `${position}%` }"
        />
      </div>
      <VisXYContainer
        v-if="powerData.length > 0"
        :data="powerData"
        :height="height"
        :duration="0"
        :x-domain="xDomain"
        :y-domain="[0, powerYMax]"
      >
        <VisStackedBar
          :x="x"
          :y="powerY"
          :color="barColor"
          :bar-padding="0.25"
          :data-step="dataStep"
          :rounded-corners="0"
        />
      </VisXYContainer>
      <div v-if="measureData.length > 0" class="measure-overlay">
        <VisXYContainer
          :data="measureData"
          :height="height"
          :duration="0"
          :x-domain="xDomain"
          :y-domain="display.yDomain"
        >
          <VisLine
            :x="x"
            :y="measureYAccessors"
            :color="measureColors"
            curve-type="stepAfter"
            :line-width="1.5"
          />
        </VisXYContainer>
      </div>
      <div v-if="powerData.length === 0 && measureData.length === 0" class="empty-state">
        No data
      </div>
    </div>
  </div>
</template>

<style scoped>
.chart-wrapper {
  position: relative;
  width: 100%;
  overflow: hidden;
  background: rgba(128, 128, 128, 0.1);
}

.measure-overlay {
  position: absolute;
  inset: 0;
  pointer-events: none;
}

.top-marker-overlay {
  position: absolute;
  inset: 0;
  z-index: 2;
  pointer-events: none;
}

.top-marker {
  position: absolute;
  top: 0;
  width: 1px;
  height: 8px;
  background: currentColor;
  opacity: 0.35;
}

.empty-state {
  display: flex;
  height: 100%;
  align-items: center;
  justify-content: center;
  font-size: 0.75rem;
  color: var(--muted-foreground);
  opacity: 0.3;
}
</style>
