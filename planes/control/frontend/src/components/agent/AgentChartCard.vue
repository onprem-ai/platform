<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import axios from 'axios'
import {
  VisXYContainer,
  VisLine,
  VisGroupedBar,
  VisAxis,
  VisCrosshair,
  VisTooltip,
  VisSingleContainer,
  VisDonut,
  VisSankey,
} from '@unovis/vue'
import { Sankey } from '@unovis/ts'
import { escapeHtml } from '@/utils/escapeHtml'
import { formatApiErrorWithReport } from '@/utils/error'
import { smartRound } from '@/utils/formatTokenCount'
import AgentRadarChart from './AgentRadarChart.vue'

export interface ChartSpec {
  chartType: 'line' | 'bar' | 'donut' | 'radar' | 'sankey'
  query: string
  title: string
  unit?: string
  start?: number
  end?: number
  step?: string
  // Sankey only: the two series labels whose values form the flow
  sourceLabel?: string
  targetLabel?: string
}

interface MetricLabeledSeries {
  labels: Record<string, string>
  points: { timestamp: number; value: number }[]
}

interface ChartRow {
  timestamp: number
  values: (number | undefined)[]
}

// Fixed-order categorical palettes validated with the dataviz six-checks
// validator against the app's muted surfaces (light #f4f4f4, dark #1a1a1a).
// The ORDER is the colorblind-safety mechanism -- never reorder or cycle.
// Series beyond 8 are cut and reported in the footer notice below.
const SERIES_COLORS_LIGHT = [
  '#2a78d6', '#1baf7a', '#eda100', '#008300', '#4a3aa7', '#e34948', '#e87ba4', '#eb6834',
]
const SERIES_COLORS_DARK = [
  '#3987e5', '#199e70', '#c98500', '#008300', '#9085e9', '#e66767', '#d55181', '#d95926',
]
const MAX_SERIES = 8
// Sankey nodes/links are not colored from the ordered palette, so the
// colorblind-ordering cap does not apply -- cap higher, purely for readability.
const MAX_SANKEY_SERIES = 24

const props = defineProps<{ spec: ChartSpec }>()

const loading = ref(true)
const errorMessage = ref<string | null>(null)
const allSeries = ref<MetricLabeledSeries[]>([])

// Theme reactivity: the app toggles dark mode via a class on <html>
// (see index.html), so watch that class instead of prefers-color-scheme.
const darkMode = ref(document.documentElement.classList.contains('dark'))
let themeObserver: MutationObserver | null = null
onMounted(() => {
  themeObserver = new MutationObserver(() => {
    darkMode.value = document.documentElement.classList.contains('dark')
  })
  themeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })
})
onBeforeUnmount(() => themeObserver?.disconnect())

const seriesColors = computed(() => (darkMode.value ? SERIES_COLORS_DARK : SERIES_COLORS_LIGHT))
const maxVisibleSeries = computed(() =>
  props.spec.chartType === 'sankey' ? MAX_SANKEY_SERIES : MAX_SERIES
)
const visibleSeries = computed(() => allSeries.value.slice(0, maxVisibleSeries.value))
const hiddenSeriesCount = computed(() => Math.max(0, allSeries.value.length - maxVisibleSeries.value))

// radar labels its own axes and sankey labels its own nodes -- a series
// legend would be redundant there
const showSeriesLegend = computed(
  () =>
    (props.spec.chartType === 'line' || props.spec.chartType === 'bar' || props.spec.chartType === 'donut') &&
    visibleSeries.value.length >= 2
)

const isRangeChart = computed(() => props.spec.chartType === 'line' || props.spec.chartType === 'bar')

async function fetchChartData() {
  loading.value = true
  errorMessage.value = null
  try {
    const { data } = isRangeChart.value
      ? await axios.get<{ series: MetricLabeledSeries[] }>('/api/v1/time-series/query-range', {
          params: { query: props.spec.query, start: props.spec.start, end: props.spec.end, step: props.spec.step },
        })
      : await axios.get<{ series: MetricLabeledSeries[] }>('/api/v1/time-series/query', {
          params: { query: props.spec.query },
        })
    allSeries.value = data.series
  } catch (err: unknown) {
    errorMessage.value = formatApiErrorWithReport(err, 'Failed to load chart data')
  } finally {
    loading.value = false
  }
}

onMounted(fetchChartData)

function seriesLabel(series: MetricLabeledSeries): string {
  const { __name__: metricName, ...rest } = series.labels
  const restText = Object.entries(rest)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([key, value]) => `${key}=${value}`)
    .join(', ')
  return restText || metricName || 'value'
}

// Extra G tier for Prometheus-style magnitudes; rounding shared via
// smartRound (issue #416).
function formatValue(value: number): string {
  const abs = Math.abs(value)
  if (abs >= 1e9) return `${smartRound(value / 1e9)}G`
  if (abs >= 1e6) return `${smartRound(value / 1e6)}M`
  if (abs >= 1000) return `${smartRound(value / 1000)}k`
  if (abs >= 1) return value.toFixed(1)
  return value.toFixed(2)
}

function formatTimestamp(unixSeconds: number): string {
  const date = new Date(unixSeconds * 1000)
  const rangeSeconds = (props.spec.end ?? 0) - (props.spec.start ?? 0)
  return rangeSeconds > 86400
    ? date.toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })
    : date.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })
}

// ----- line chart -----

// Merge per-series points into rows keyed by timestamp; VM range queries
// share the step so timestamps align, but missing samples stay undefined.
const rows = computed<ChartRow[]>(() => {
  const seriesCount = visibleSeries.value.length
  const byTimestamp = new Map<number, (number | undefined)[]>()
  visibleSeries.value.forEach((series, seriesIndex) => {
    for (const point of series.points) {
      let row = byTimestamp.get(point.timestamp)
      if (!row) {
        row = new Array(seriesCount).fill(undefined)
        byTimestamp.set(point.timestamp, row)
      }
      row[seriesIndex] = point.value
    }
  })
  return [...byTimestamp.entries()]
    .sort(([a], [b]) => a - b)
    .map(([timestamp, values]) => ({ timestamp, values }))
})

const x = (d: ChartRow) => d.timestamp
const yAccessors = computed(() =>
  visibleSeries.value.map((_series, seriesIndex) => (d: ChartRow) => d.values[seriesIndex])
)
// Shared by VisLine, VisGroupedBar and VisCrosshair -- same (datum, index) signature
const seriesColor = (_d: unknown, seriesIndex: number) => seriesColors.value[seriesIndex]

// ----- bar chart -----

// VisGroupedBar needs the expected x-step (in unix seconds, our x unit) to
// size bars correctly when samples are missing; undefined lets unovis
// derive it from the data.
const STEP_UNIT_SECONDS: Record<string, number> = {
  ms: 0.001,
  s: 1,
  m: 60,
  h: 3600,
  d: 86400,
  w: 604800,
}

function parseStepDurationSeconds(step: string | undefined): number | undefined {
  if (!step) return undefined
  const match = /^(\d+(?:\.\d+)?)(ms|s|m|h|d|w)?$/.exec(step.trim())
  if (!match) return undefined
  return Number(match[1]) * STEP_UNIT_SECONDS[match[2] ?? 's']
}

const barDataStep = computed(() => parseStepDurationSeconds(props.spec.step))

function crosshairTemplate(d: ChartRow): string {
  const rowLines = visibleSeries.value
    .map((series, seriesIndex) => {
      const value = d.values[seriesIndex]
      if (value === undefined) return null
      const dot = `<span style="display:inline-block;width:8px;height:8px;border-radius:50%;background:${seriesColors.value[seriesIndex]}"></span>`
      return `${dot} ${escapeHtml(seriesLabel(series))}: ${formatValueWithUnit(value)}`
    })
    .filter(Boolean)
  return [formatTimestamp(d.timestamp), ...rowLines].join('<br/>')
}

// ----- donut chart -----

interface DonutSlice {
  label: string
  value: number
  color: string
}

const donutData = computed<DonutSlice[]>(() =>
  visibleSeries.value.map((series, seriesIndex) => ({
    label: seriesLabel(series),
    value: series.points.length > 0 ? series.points[series.points.length - 1].value : 0,
    color: seriesColors.value[seriesIndex],
  }))
)
const donutValue = (d: DonutSlice) => d.value
const donutColor = (d: DonutSlice) => d.color
const donutTotal = computed(() => donutData.value.reduce((sum, slice) => sum + slice.value, 0))

// ----- radar chart -----

const radarAxes = computed(() =>
  visibleSeries.value.map((series) => ({
    label: seriesLabel(series),
    value: series.points.length > 0 ? series.points[series.points.length - 1].value : 0,
  }))
)

// ----- sankey chart -----

interface SankeyNodeDatum {
  id: string
  label: string
}

interface SankeyLinkDatum {
  source: string
  target: string
  value: number
}

const sankeyData = computed<{ nodes: SankeyNodeDatum[]; links: SankeyLinkDatum[] }>(() => {
  const { sourceLabel, targetLabel } = props.spec
  if (!sourceLabel || !targetLabel) return { nodes: [], links: [] }
  const nodeIds = new Set<string>()
  const links: SankeyLinkDatum[] = []
  for (const series of visibleSeries.value) {
    const source = series.labels[sourceLabel]
    const target = series.labels[targetLabel]
    const lastPoint = series.points[series.points.length - 1]
    // d3-sankey cannot lay out non-positive flows or self-loops -- skip them.
    // Sharing one node id across roles keeps multi-hop chains (a->b, b->c)
    // rendering as connected flows.
    if (!source || !target || source === target || !lastPoint || lastPoint.value <= 0) continue
    nodeIds.add(source)
    nodeIds.add(target)
    links.push({ source, target, value: lastPoint.value })
  }
  return { nodes: [...nodeIds].map((id) => ({ id, label: id })), links }
})

const sankeyNodeLabel = (node: SankeyNodeDatum) => node.label

function formatValueWithUnit(value: number): string {
  return `${formatValue(value)}${escapeHtml(props.spec.unit || '')}`
}

// Post-layout datum shapes come from d3-sankey (value = summed flows,
// source/target resolved to node objects), hence the local casts.
const sankeyTooltipTriggers = {
  [Sankey.selectors.node]: (node: unknown) => {
    const datum = node as { label?: string; value?: number }
    return `${escapeHtml(datum.label ?? '')}: ${formatValueWithUnit(datum.value ?? 0)}`
  },
  [Sankey.selectors.link]: (link: unknown) => {
    const datum = link as {
      source?: { label?: string }
      target?: { label?: string }
      value?: number
    }
    const sourceText = escapeHtml(datum.source?.label ?? '')
    const targetText = escapeHtml(datum.target?.label ?? '')
    return `${sourceText} to ${targetText}: ${formatValueWithUnit(datum.value ?? 0)}`
  },
}
</script>

<template>
  <div class="agent-chart-card rounded-lg border bg-card px-3 py-2.5">
    <div class="flex items-baseline justify-between mb-1.5">
      <span class="text-xs font-medium">{{ spec.title }}</span>
      <span v-if="spec.unit" class="text-xs text-muted-foreground">{{ spec.unit }}</span>
    </div>

    <div
      v-if="loading"
      class="flex items-center justify-center h-24 text-xs text-muted-foreground animate-pulse"
    >
      Loading chart...
    </div>

    <div
      v-else-if="errorMessage"
      class="rounded-md border border-destructive/50 bg-destructive/10 px-3 py-2 text-xs text-destructive"
    >
      <div class="font-medium mb-1">Chart failed to load</div>
      <pre class="whitespace-pre-wrap break-words font-mono">{{ errorMessage }}</pre>
      <button class="mt-1.5 underline" @click="fetchChartData">Retry</button>
    </div>

    <div v-else-if="allSeries.length === 0" class="text-xs text-muted-foreground py-3">
      No data returned -- the time range may be past the 30-day retention.
      <button class="ml-1 underline" @click="fetchChartData">Retry</button>
    </div>

    <template v-else>
      <VisXYContainer
        v-if="isRangeChart"
        :data="rows"
        :height="180"
        :duration="0"
      >
        <VisLine
          v-if="spec.chartType === 'line'"
          :x="x"
          :y="yAccessors"
          :color="seriesColor"
          :line-width="1.5"
        />
        <VisGroupedBar
          v-else
          :x="x"
          :y="yAccessors"
          :color="seriesColor"
          :rounded-corners="2"
          :bar-padding="0.1"
          :group-padding="0.15"
          :data-step="barDataStep"
        />
        <VisAxis type="x" :tick-format="formatTimestamp" :num-ticks="4" :grid-line="false" />
        <VisAxis type="y" :tick-format="formatValue" :num-ticks="3" />
        <VisCrosshair :x="x" :y="yAccessors" :color="seriesColor" :template="crosshairTemplate" />
        <VisTooltip />
      </VisXYContainer>

      <AgentRadarChart
        v-else-if="spec.chartType === 'radar'"
        :axes="radarAxes"
        :color="seriesColors[0]"
        :format-value="formatValue"
        :unit="spec.unit"
      />

      <template v-else-if="spec.chartType === 'sankey'">
        <div v-if="sankeyData.links.length === 0" class="text-xs text-muted-foreground py-3">
          No positive flows to display -- all values are zero, self-referencing, or missing labels.
          <button class="ml-1 underline" @click="fetchChartData">Retry</button>
        </div>
        <VisSingleContainer v-else :data="sankeyData" :height="200" :duration="0">
          <VisSankey
            :label="sankeyNodeLabel"
            :node-width="12"
            :node-padding="8"
            :highlight-subtree-on-hover="true"
          />
          <VisTooltip :triggers="sankeyTooltipTriggers" />
        </VisSingleContainer>
      </template>

      <VisSingleContainer v-else :data="donutData" :height="160" :duration="0">
        <VisDonut :value="donutValue" :color="donutColor" :pad-angle="0.02" :arc-width="20" />
      </VisSingleContainer>

      <div v-if="showSeriesLegend" class="mt-1.5 flex flex-wrap gap-x-3 gap-y-0.5">
        <div
          v-for="(series, seriesIndex) in visibleSeries"
          :key="seriesIndex"
          class="flex items-center gap-1.5 text-xs text-muted-foreground"
        >
          <span
            class="inline-block h-2 w-2 rounded-full shrink-0"
            :style="{ background: seriesColors[seriesIndex] }"
          />
          <span class="break-all">{{ seriesLabel(series) }}</span>
          <span v-if="spec.chartType === 'donut'" class="font-mono">
            {{ formatValue(donutData[seriesIndex].value) }}{{ spec.unit || '' }}
            ({{ donutTotal > 0 ? ((donutData[seriesIndex].value / donutTotal) * 100).toFixed(0) : 0 }}%)
          </span>
        </div>
      </div>

      <div v-if="hiddenSeriesCount > 0" class="mt-1 text-xs text-muted-foreground">
        Showing first {{ maxVisibleSeries }} of {{ allSeries.length }} series -- narrow the query to see the rest.
      </div>
    </template>
  </div>
</template>

<style scoped>
.agent-chart-card {
  /* Recessive chart chrome: hairline grid, muted tick labels */
  --vis-axis-grid-color: color-mix(in oklab, currentColor 12%, transparent);
  --vis-axis-tick-color: transparent;
  --vis-axis-tick-label-color: var(--muted-foreground);
  --vis-axis-tick-label-font-size: 10px;
  --vis-tooltip-background-color: var(--card);
  --vis-tooltip-text-color: var(--card-foreground);
  --vis-tooltip-border-color: var(--border);
}
</style>
