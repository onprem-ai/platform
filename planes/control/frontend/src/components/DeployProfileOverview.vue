<template>
  <!-- The profile at a glance: what its files say, drawn. Each region fills when its
       own read answers. -->
  <div class="flex flex-col gap-4" data-testid="deploy-profile-overview">
    <!-- Each chart is drawn from one template, in its card and in its large view. -->
    <DefineWorkloadLegend v-slot="{ testId, large, results }">
      <ul class="mb-3 flex flex-wrap gap-x-2 gap-y-1" :class="large ? 'text-sm' : 'text-xs'" :data-testid="testId" @mouseleave="hoveredWorkload = null">
        <li v-for="(result, index) in results" :key="result.workload">
          <button
            type="button"
            class="flex items-center gap-1.5 rounded px-1.5 py-0.5 transition-opacity hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            :class="workloadShown(result.workload) ? '' : 'opacity-50'"
            :aria-pressed="isolatedWorkload === result.workload"
            :title="isolatedWorkload === result.workload ? 'Show every workload' : `Show only ${result.workload}`"
            :data-testid="`${testId.replace(/s$/, '')}-${result.workload.split('/')[0]}`"
            @mouseenter="hoveredWorkload = result.workload"
            @focus="hoveredWorkload = result.workload"
            @blur="hoveredWorkload = null"
            @click="toggleIsolated(result.workload)"
          >
            <span class="inline-block h-0.5 w-4" :style="{ background: workloadColor(index) }" aria-hidden="true" />
            <span :class="isolatedWorkload === result.workload ? 'font-medium' : ''">{{ workloadName(result.workload) }}<span class="text-muted-foreground">{{ workloadVersion(result.workload) }}</span></span>
            <span class="text-muted-foreground">
              {{ result.plateau_concurrency != null ? `plateau at ${result.plateau_concurrency}` : `stopped: ${result.stop_reason}` }}
            </span>
          </button>
        </li>
      </ul>
    </DefineWorkloadLegend>
    <DefinePerformanceChart v-slot="{ chart, height }">
      <div role="img" :aria-label="chart.description">
        <!-- No data on the container: it would replace each band's own points. -->
        <VisXYContainer :height="height" :duration="0" :x-scale="concurrencyScale()" :y-domain="Y_FROM_ZERO">
          <!-- The spread of each curve, drawn behind it. -->
          <VisArea
            v-for="band in chart.bands"
            :key="band.key"
            :data="band.points"
            :x="bandConcurrencyOf"
            :y="bandHeightOf"
            :baseline="bandLowOf"
            :color="band.color"
            :opacity="band.opacity"
          />
          <VisLine
            :data="chart.rows"
            :x="concurrencyOf"
            :y="chart.accessors"
            :color="chart.colors"
            :line-dash-array="chart.dashes"
            :line-width="1.5"
            :interpolate-missing-data="true"
          />
          <VisScatter :data="chart.rows" :x="concurrencyOf" :y="chart.accessors" :color="chart.colors" :size="4" />
          <VisAxis type="x" :data="chart.rows" :tick-values="chart.ticks" :tick-format="formatConcurrency" :grid-line="false" label="concurrent requests" />
          <VisAxis type="y" :data="chart.rows" :tick-format="chart.format" :num-ticks="4" />
          <VisCrosshair :data="chart.rows" :x="concurrencyOf" :y="chart.accessors" :color="chart.colors" :template="chart.tooltip" />
          <VisTooltip />
        </VisXYContainer>
      </div>
    </DefinePerformanceChart>
    <!-- An OCR or decision file's curves over concurrency, in its section's dialog: the
         same legend and chart templates as the performance view. -->
    <DefineSectionCurves v-slot="{ benchmark, testId }">
      <div class="overview-chart" :data-testid="testId">
        <ReuseWorkloadLegend :test-id="`${testId}-workloads`" :large="false" :results="orderedResultsOf(benchmark)" />
        <div class="grid gap-4 lg:grid-cols-2">
          <div v-for="chart in chartsOf(benchmark)" :key="chart.key" :data-testid="`${testId}-chart-${chart.key}`">
            <div class="mb-1 flex items-center gap-2">
              <h4 class="min-w-0 flex-1 text-xs font-medium">{{ chart.title }}</h4>
              <span class="text-[10px] text-muted-foreground">{{ chart.unit }}</span>
            </div>
            <ReusePerformanceChart :chart="chart" :height="170" />
            <p v-if="chart.note" class="mt-0.5 text-[10px] text-muted-foreground">{{ chart.note }}</p>
          </div>
        </div>
      </div>
    </DefineSectionCurves>
    <DefineCapacityTile v-slot="{ tile }">
      <div class="rounded-md border bg-card px-3 py-2" :data-testid="`overview-capacity-${tile.key}`">
        <div class="flex items-center gap-1 text-xs text-muted-foreground">
          {{ tile.label }}
          <InfoHint :text="tile.hint" />
        </div>
        <div class="mt-1 text-xl font-semibold tabular-nums">
          <Loader2 v-if="tile.state === 'loading'" class="h-4 w-4 animate-spin text-muted-foreground" />
          <span v-else-if="tile.state === 'failed'" class="text-sm font-normal text-destructive">Could not be read</span>
          <span v-else>{{ tile.value }}</span>
        </div>
        <p class="text-[11px] text-muted-foreground">{{ tile.state === 'value' ? tile.detail : '\u00a0' }}</p>
      </div>
    </DefineCapacityTile>
    <DefineMemoryView v-slot="{ large }">
      <!-- The donut, then its legend below it: the card stays narrow. The large view
           draws the donut bigger, with the legend beside it. -->
      <div class="flex items-center gap-4" :class="large ? 'flex-col sm:flex-row sm:gap-10' : 'flex-col'">
        <div class="relative shrink-0" :class="large ? 'h-80 w-80' : 'h-40 w-40'" role="img" :aria-label="memoryChartLabel">
          <VisSingleContainer v-if="memorySlices.length > 0" :data="memorySlices" :height="large ? 320 : 160" :duration="0">
            <VisDonut :value="sliceValue" :color="sliceColor" :pad-angle="0.01" :arc-width="large ? 44 : 22" />
          </VisSingleContainer>
          <div v-else class="flex h-full w-full items-center justify-center rounded-full border-muted" :class="large ? 'border-[44px]' : 'border-[22px]'" />
          <div class="pointer-events-none absolute inset-0 flex flex-col items-center justify-center text-center">
            <span class="font-semibold tabular-nums" :class="large ? 'text-2xl' : 'text-sm'">{{ hardwareBooking === null ? 'N/A' : formatMemorySize(hardwareBooking) }}</span>
            <span class="text-muted-foreground" :class="large ? 'text-xs' : 'text-[10px]'">booked</span>
          </div>
        </div>
        <ul class="w-full min-w-0 space-y-1" :class="large ? 'text-sm' : 'text-xs'" :data-testid="large ? 'overview-large-gpu-memory-parts' : 'overview-gpu-memory-parts'">
          <li v-for="slice in memoryLegend" :key="slice.key" class="flex items-center gap-2">
            <span class="inline-block h-2.5 w-2.5 shrink-0 rounded-sm" :style="{ background: slice.color }" aria-hidden="true" />
            <span class="flex-1 truncate">{{ slice.label }}</span>
            <span class="font-mono tabular-nums">{{ slice.bytes === null ? 'N/A' : formatMemorySize(slice.bytes) }}</span>
            <span class="w-9 text-right font-mono tabular-nums text-muted-foreground">{{ slice.share }}</span>
          </li>
        </ul>
      </div>
      <dl
        class="mt-4 space-y-1 border-t pt-3"
        :class="large ? 'text-sm' : 'text-xs'"
        :data-testid="large ? 'overview-large-gpu-memory-bookings' : 'overview-gpu-memory-bookings'"
      >
        <div v-for="row in bookingRows" :key="row.label" class="flex items-baseline justify-between gap-x-4">
          <dt class="flex min-w-0 items-center gap-1 text-muted-foreground">
            {{ row.label }}
            <InfoHint :text="row.hint" />
          </dt>
          <dd class="shrink-0 text-right font-mono tabular-nums" :class="row.alert ? 'text-destructive' : ''">{{ row.value }}</dd>
        </div>
      </dl>
    </DefineMemoryView>

    <!-- The context the model takes, then the speed of one replica in the selected
         benchmark: one request alone, and all requests together at the workload's
         peak, for decode and then prefill. -->
    <div class="grid grid-cols-1 gap-3 sm:grid-cols-3 lg:grid-cols-5" data-testid="overview-rates">
      <CapacityTileView v-for="tile in rateTiles" :key="tile.key" :tile="tile" />
    </div>

    <div class="grid gap-4 xl:grid-cols-[minmax(0,18rem)_minmax(0,1fr)]">
      <!-- GPU memory: where the memory of one GPU goes at the peak. -->
      <section class="overview-chart rounded-md border bg-card p-4" data-testid="overview-gpu-memory" aria-labelledby="overview-gpu-memory-title">
        <div class="mb-3 flex items-start gap-2">
          <div class="min-w-0 flex-1">
            <h2 id="overview-gpu-memory-title" class="text-sm font-medium">GPU memory per GPU</h2>
            <p class="text-xs text-muted-foreground">Measured at the peak, while benchmarked</p>
          </div>
          <button
            type="button"
            class="large-view-button"
            :disabled="detail === null"
            :title="detail === null ? (detailFailure !== null ? 'The deploy profile could not be read' : 'Waiting for the deploy profile') : 'Open a large view'"
            aria-label="Open a large view of GPU memory per GPU"
            data-testid="overview-large-view-gpu-memory"
            @click="largeView = 'gpu-memory'"
          >
            <Maximize class="h-3 w-3" aria-hidden="true" />
          </button>
        </div>
        <div v-if="detail === null && detailFailure === null" class="flex h-40 items-center justify-center">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="overview-gpu-memory-loading" />
        </div>
        <ApiFailureMessage
          v-else-if="detailFailure !== null"
          :failure="detailFailure"
          class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
          data-testid="overview-detail-error"
        />
        <ReuseMemoryView v-else :large="false" />
      </section>

      <!-- Performance: the benchmark's figures per concurrency level. -->
      <section class="overview-chart rounded-md border bg-card p-4" data-testid="overview-performance" aria-labelledby="overview-performance-title">
        <div class="mb-3 flex flex-wrap items-start gap-2">
          <div class="min-w-0">
            <h2 id="overview-performance-title" class="text-sm font-medium">Performance per concurrency</h2>
            <p class="text-xs text-muted-foreground" data-testid="overview-benchmark-subject">
              <template v-if="selectedBenchmark !== null">
                {{ selectedBenchmark.subject.hardware.gpu.count }} x {{ selectedBenchmark.subject.hardware.gpu.product }}
                · {{ selectedBenchmark.subject.engine.image }}
              </template>
              <template v-else>&nbsp;</template>
            </p>
          </div>
          <div class="ml-auto flex items-center gap-1.5 text-xs text-muted-foreground">
            <span id="overview-benchmark-label">Benchmark</span>
            <Select v-model="selectedBenchmarkPath" :disabled="shownBenchmarks === null || shownBenchmarks.length < 2">
              <SelectTrigger
                class="h-8 w-auto min-w-[8rem] border-transparent text-xs text-foreground shadow-none!"
                aria-labelledby="overview-benchmark-label"
                :title="shownBenchmarks !== null && shownBenchmarks.length < 2 ? 'The profile has one benchmark file or none' : undefined"
                data-testid="overview-benchmark-select"
              >
                <!-- With no benchmark there is nothing to choose: the placeholder is the absence marker. -->
                <SelectValue placeholder="N/A" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem v-for="benchmark in shownBenchmarks ?? []" :key="benchmark.path" :value="benchmark.path" class="text-xs">
                  {{ formatMeasuredOn(benchmark.measured_on) }} · {{ benchmark.gpu_product ?? 'N/A' }}
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
        </div>
        <div v-if="performanceState === 'loading'" class="flex h-40 items-center justify-center">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="overview-performance-loading" />
        </div>
        <ApiFailureMessage
          v-else-if="performanceFailure !== null"
          :failure="performanceFailure"
          class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
          data-testid="overview-benchmarks-error"
        />
        <p v-else-if="selectedBenchmark === null" class="py-6 text-center text-xs text-muted-foreground" data-testid="overview-no-benchmark">
          {{ embeddings ? 'N/A: the profile has no embeddings benchmark file in benchmarks/.' : 'N/A: the profile has no text generation benchmark file in benchmarks/. OCR and decision benchmark files show in their own sections.' }}
        </p>
        <template v-else>
          <!-- The workloads, one color each, shared by every chart. Pointing at one
               highlights its curves; clicking one shows only its curves, clicking it
               again shows them all. -->
          <ReuseWorkloadLegend test-id="overview-workloads" :large="false" :results="orderedResults" />
          <div class="grid gap-4 lg:grid-cols-2">
            <div v-for="chart in performanceCharts" :key="chart.key" :data-testid="`overview-chart-${chart.key}`">
              <div class="mb-1 flex items-center gap-2">
                <h3 class="min-w-0 flex-1 text-xs font-medium">{{ chart.title }}</h3>
                <span class="text-[10px] text-muted-foreground">{{ chart.unit }}</span>
                <button
                  type="button"
                  class="large-view-button"
                  title="Open a large view"
                  :aria-label="`Open a large view of ${chart.title}`"
                  :data-testid="`overview-large-view-${chart.key}`"
                  @click="largeView = chart.key"
                >
                  <Maximize class="h-3 w-3" aria-hidden="true" />
                </button>
              </div>
              <ReusePerformanceChart :chart="chart" :height="170" />
              <p v-if="chart.note" class="mt-0.5 text-[10px] text-muted-foreground">{{ chart.note }}</p>
            </div>
          </div>
        </template>
      </section>
    </div>
    <!-- Capacity of one replica: its throughput over a month, and the sessions the KV
         cache holds at once. -->
    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4" data-testid="overview-capacity">
      <CapacityTileView v-for="tile in capacityTiles" :key="tile.key" :tile="tile" />
    </div>

    <!-- One section per benchmark kind beyond text generation: OCR, decisions and agentic
         benchmarks, each with its figures in a line, a chart and a details dialog. A
         section is drawn only when the profile has a file of its kind: a conditional
         element, at the explicit request of the human directing the UI (CLAUDE.md, "no
         conditional UI elements"). Until the profile's record answered, the performance
         view above shows its spinner. -->
    <FullPassBenchmarks
      v-if="ocrEntries.length > 0"
      kind="ocr"
      :entries="ocrEntries"
      :shown-path="record?.shown_ocr_benchmark_file?.path ?? null"
      :benchmark-files="benchmarkFiles"
    >
      <template #curves="{ benchmark }">
        <ReuseSectionCurves :benchmark="benchmark" test-id="ocr-benchmarks-curves" />
      </template>
    </FullPassBenchmarks>
    <FullPassBenchmarks
      v-if="decisionEntries.length > 0"
      kind="decisions"
      :entries="decisionEntries"
      :shown-path="record?.shown_decision_benchmark_file?.path ?? null"
      :benchmark-files="benchmarkFiles"
    >
      <template #curves="{ benchmark }">
        <ReuseSectionCurves :benchmark="benchmark" test-id="decisions-benchmarks-curves" />
      </template>
    </FullPassBenchmarks>
    <AgenticBenchmarks
      v-if="agenticSuitesShown"
      :shown-results-by-suite="record?.shown_agentic_results_by_suite ?? {}"
      :benchmark-files="benchmarkFiles"
    />

    <!-- The facts, last: what the checker found, then the journal entries. -->
    <div class="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
      <div
        v-for="tile in factTiles"
        :key="tile.key"
        class="rounded-md border bg-card px-3 py-2"
        :data-testid="`overview-fact-${tile.key}`"
      >
        <div class="flex items-center gap-1.5 text-xs text-muted-foreground">
          <component :is="tile.icon" class="h-3.5 w-3.5" :class="tile.iconClass" aria-hidden="true" />
          {{ tile.label }}
        </div>
        <div class="mt-1 text-xl font-semibold tabular-nums" :title="tile.title">
          <Loader2 v-if="tile.state === 'loading'" class="h-4 w-4 animate-spin text-muted-foreground" />
          <span v-else-if="tile.state === 'failed'" class="text-sm font-normal text-destructive">Could not be read</span>
          <button
            v-else-if="tile.opens"
            type="button"
            class="underline-offset-2 hover:underline"
            :aria-label="`${tile.label}: ${tile.value}; ${tile.opensLabel}`"
            @click="tile.opens()"
          >{{ tile.value }}</button>
          <span v-else>{{ tile.value }}</span>
        </div>
      </div>
    </div>
    <ApiFailureMessage
      v-if="checkFailure !== null"
      :failure="checkFailure"
      class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
      data-testid="overview-check-error"
    />

    <!-- One chart at the size of the window, for a closer look. It draws the same
         template as its card, so pointing, the tooltips and the workload legend work
         the same; Escape or the close button returns to the page. -->
    <Dialog :open="largeView !== null" @update:open="(open: boolean) => { if (!open) largeView = null }">
      <DialogContent
        v-if="largeView !== null"
        class="flex h-[calc(100vh-2rem)] max-h-none w-[calc(100vw-2rem)] max-w-none flex-col overflow-hidden border-0 p-7 shadow-none sm:p-14 lg:p-24 xl:p-28"
      >
        <!-- The chart styles sit on this element: the dialog is moved to the end of the
             page, where this component's scoped styles do not reach its outer box. -->
        <div class="overview-chart overview-large-view flex min-h-0 flex-1 flex-col gap-4" data-testid="overview-large-view">
          <Button
            variant="ghost"
            size="icon-sm"
            class="absolute right-4 top-4 sm:right-8 sm:top-8"
            title="Close"
            aria-label="Close"
            data-testid="overview-large-view-close"
            @click="largeView = null"
          >
            <X class="h-4 w-4" />
          </Button>
          <DialogHeader class="pr-10">
            <DialogTitle>{{ largeViewChart?.title ?? 'GPU memory per GPU' }}</DialogTitle>
            <DialogDescription>
              <template v-if="largeViewChart !== null && selectedBenchmark !== null">
                {{ largeViewChart.unit }} by concurrent requests ·
                {{ selectedBenchmark.subject.hardware.gpu.count }} x {{ selectedBenchmark.subject.hardware.gpu.product }}
                · {{ selectedBenchmark.subject.engine.image }} · measured on {{ formatMeasuredOn(selectedBenchmark.measured_on) }}
              </template>
              <template v-else>Measured at the peak, while benchmarked</template>
            </DialogDescription>
          </DialogHeader>
          <template v-if="largeViewChart !== null">
            <ReuseWorkloadLegend test-id="overview-large-workloads" :large="true" :results="orderedResults" />
            <div ref="largeChartArea" class="min-h-0 flex-1" :data-testid="`overview-large-chart-${largeViewChart.key}`">
              <ReusePerformanceChart :chart="largeViewChart" :height="largeChartHeight" />
            </div>
            <p v-if="largeViewChart.note" class="text-xs text-muted-foreground">{{ largeViewChart.note }}</p>
          </template>
          <div v-else class="min-h-0 flex-1 overflow-y-auto" data-testid="overview-large-chart-gpu-memory">
            <div class="mx-auto flex max-w-3xl flex-col justify-center py-4">
              <ReuseMemoryView :large="true" />
            </div>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch, type Component } from 'vue'
import { createReusableTemplate, useElementSize } from '@vueuse/core'
import { VisArea, VisAxis, VisCrosshair, VisDonut, VisLine, VisScatter, VisSingleContainer, VisTooltip, VisXYContainer } from '@unovis/vue'
import { Scale } from '@unovis/ts'
import { AlertTriangle, BookOpen, CircleCheck, Lightbulb, Loader2, Maximize, OctagonX, X } from 'lucide-vue-next'
import AgenticBenchmarks from '@/components/AgenticBenchmarks.vue'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import FullPassBenchmarks from '@/components/FullPassBenchmarks.vue'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { useTheme } from '@/composables/useTheme'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { escapeHtml } from '@/utils/escapeHtml'
import { formatMemorySize } from '@/utils/formatSize'
import { smartRound } from '@/utils/formatTokenCount'
import type { CheckReport } from '@/utils/deployProfileChecks'
import { useDeployProfileBenchmarkFiles } from '@/composables/useDeployProfileBenchmarkFiles'
import type { DeployProfileBenchmarkFileEntry, DeployProfileRecord } from '@/utils/modelCatalogDeployProfiles'
import {
  fetchDeployProfileDocument,
  formatMeasuredOn,
  MEASURED_GPU_MEMORY_PARTS,
  type BenchmarkLevels,
  type BenchmarkPeakRates,
  type PeakRate,
  type BenchmarkSeries,
  type DecisionBenchmarkLevels,
  type DeployProfileBenchmark,
  type DeployProfileDecisionBenchmark,
  type DeployProfileEmbeddingBenchmark,
  type DeployProfileOcrBenchmark,
  type EmbeddingBenchmarkLevels,
  type EmbeddingPeakFigures,
  type OcrBenchmarkLevels,
  formatRate,
  formatSeconds,
  formatShare,
  isDecisionBenchmark,
  isOcrBenchmark,
  type DeployProfileDocumentAnswer,
  type MeasuredGpuMemoryPart,
} from '@/utils/deployProfileOverview'

const props = defineProps<{
  modelCatalogId: string
  deployProfilePath: string
  /** The profile's record (`deploy-profiles/get`): its benchmark files in short, the
   * file each kind's card figures come from, and the stored check result; null until
   * it answered. */
  record: DeployProfileRecord | null
  /** Why the record could not be read; null when it was, or has not answered yet. */
  recordFailure: ApiFailure | null
}>()

const emit = defineEmits<{
  /** Open the check report. */
  (event: 'open-check'): void
  /** Open the profile's journal in the files view. */
  (event: 'open-journal', path: string): void
}>()

// --- Templates ---------------------------------------------------------------------

// Each chart is one template, drawn in its card and again in the large view.
const [DefineWorkloadLegend, ReuseWorkloadLegend] = createReusableTemplate<{ testId: string; large: boolean; results: ShownResult[] }>()
const [DefinePerformanceChart, ReusePerformanceChart] = createReusableTemplate<{ chart: PerformanceChart; height: number }>()
const [DefineMemoryView, ReuseMemoryView] = createReusableTemplate<{ large: boolean }>()
const [DefineSectionCurves, ReuseSectionCurves] = createReusableTemplate<{ benchmark: DeployProfileOcrBenchmark | DeployProfileDecisionBenchmark; testId: string }>()


// --- Reads: the profile's document, its record's stored check result and its benchmark
// files, each with its own state ----------------------------------------------------

const detail = ref<DeployProfileDocumentAnswer | null>(null)
const detailFailure = ref<ApiFailure | null>(null)
/** The check result the control plane stored when it built the catalog. */
const check = computed<CheckReport | null>(() => props.record?.stored_check_result ?? null)
const checkFailure = computed<ApiFailure | null>(() => props.recordFailure)
let detailRequest = 0

async function loadDetail(): Promise<void> {
  const request = ++detailRequest
  detail.value = null
  detailFailure.value = null
  try {
    const answer = await fetchDeployProfileDocument(props.modelCatalogId, props.deployProfilePath)
    if (request === detailRequest) detail.value = answer
  } catch (error: unknown) {
    if (request === detailRequest) detailFailure.value = apiFailureOf(error, 'The deploy profile could not be read')
  }
}

/** The benchmark files shown, each read in full once for the page's life. */
const benchmarkFiles = useDeployProfileBenchmarkFiles()

// Another profile, or the profile built from another revision (a commit, a finished
// catalog build): its document and its benchmark files are read again.
watch(
  () => [props.modelCatalogId, props.deployProfilePath, props.record?.built_from_revision_id ?? null] as const,
  ([modelCatalogId, deployProfilePath, builtFromRevisionId], before) => {
    const changed = benchmarkFiles.setProfile(modelCatalogId, deployProfilePath, builtFromRevisionId)
    if (before === undefined || changed) void loadDetail()
  },
  { immediate: true },
)

function entriesOf(kind: DeployProfileBenchmarkFileEntry['kind']): DeployProfileBenchmarkFileEntry[] {
  return props.record?.benchmark_files.filter((entry) => entry.kind === kind) ?? []
}
const ocrEntries = computed(() => entriesOf('ocr'))
const decisionEntries = computed(() => entriesOf('decision'))
const agenticSuitesShown = computed(() =>
  Object.values(props.record?.shown_agentic_results_by_suite ?? {}).some((shown) => shown.length > 0),
)

// --- The facts -------------------------------------------------------------------

interface FactTile {
  key: string
  label: string
  icon: Component
  iconClass: string
  state: 'loading' | 'failed' | 'value'
  value: number | string | null
  title: string
  opens: (() => void) | null
  opensLabel: string
}

function countOf(severity: 'error' | 'warning' | 'hint'): number | null {
  return check.value === null ? null : check.value.problems.filter((problem) => problem.severity === severity).length
}

function checkState(): FactTile['state'] {
  if (check.value !== null) return 'value'
  return checkFailure.value !== null ? 'failed' : 'loading'
}

const factTiles = computed<FactTile[]>(() => {
  const journal = detail.value?.journal ?? null
  const openCheck = () => emit('open-check')
  const notChecked = check.value?.not_checked.length ?? 0
  const errors = countOf('error')
  const warnings = countOf('warning')
  const hints = countOf('hint')
  return [
    {
      key: 'passed',
      label: 'Checks passed',
      icon: CircleCheck,
      iconClass: 'text-primary',
      state: checkState(),
      value: check.value?.passed.length ?? null,
      title: notChecked > 0 ? `${notChecked} rule${notChecked === 1 ? '' : 's'} could not run; open the check report` : 'Open the check report',
      opens: openCheck,
      opensLabel: 'open the check report',
    },
    {
      key: 'errors',
      label: 'Errors',
      icon: OctagonX,
      iconClass: errors ? 'text-destructive' : 'text-muted-foreground',
      state: checkState(),
      value: errors,
      title: 'Open the check report',
      opens: openCheck,
      opensLabel: 'open the check report',
    },
    {
      key: 'warnings',
      label: 'Warnings',
      icon: AlertTriangle,
      iconClass: warnings ? 'text-amber-600' : 'text-muted-foreground',
      state: checkState(),
      value: warnings,
      title: 'Open the check report',
      opens: openCheck,
      opensLabel: 'open the check report',
    },
    {
      key: 'hints',
      label: 'Hints',
      icon: Lightbulb,
      iconClass: 'text-muted-foreground',
      state: checkState(),
      value: hints,
      title: 'Open the check report',
      opens: openCheck,
      opensLabel: 'open the check report',
    },
    {
      key: 'journal',
      label: 'Journal entries',
      icon: BookOpen,
      iconClass: 'text-muted-foreground',
      state: detail.value !== null ? 'value' : detailFailure.value !== null ? 'failed' : 'loading',
      value: journal?.length ?? null,
      title: journal !== null && journal.length > 0 ? journal.join('\n') : 'No entries in journal/',
      opens: journal !== null && journal.length > 0 ? () => emit('open-journal', `journal/${journal[journal.length - 1]}`) : null,
      opensLabel: 'open the newest entry',
    },
  ]
})

// --- Colors ------------------------------------------------------------------------

// The categorical palettes the agent's charts use, validated for color vision
// deficiency against the app's surfaces. The order is the safety mechanism: never
// reorder or cycle.
const COLORS_LIGHT = ['#2a78d6', '#1baf7a', '#eda100', '#4a3aa7', '#e34948', '#e87ba4', '#eb6834', '#008300']
const COLORS_DARK = ['#3987e5', '#199e70', '#c98500', '#9085e9', '#e66767', '#d55181', '#d95926', '#008300']
const { isDark } = useTheme()
const palette = computed(() => (isDark.value ? COLORS_DARK : COLORS_LIGHT))
function workloadColor(index: number): string {
  return palette.value[index % palette.value.length]
}

// --- GPU memory ------------------------------------------------------------------

const MEMORY_PART_LABELS: Record<MeasuredGpuMemoryPart, string> = {
  model_weights: 'Model weights',
  drafters: 'Drafters',
  cuda_graphs: 'CUDA graphs',
  runtime_overhead: 'Runtime overhead',
  kv_cache: 'KV cache',
}

const runtime = computed(() => detail.value?.deploy_profile.runtime ?? null)
const maxContextLength = computed(() => detail.value?.deploy_profile.model?.capabilities?.max_context_length ?? null)

/** A token count as the model cards write it: 262144 is 256K, 1048576 is 1M. */
function formatTokens(tokens: number): string {
  if (tokens >= 1 << 20 && tokens % (1 << 20) === 0) return `${tokens / (1 << 20)}M`
  if (tokens >= 1024 && tokens % 1024 === 0) return `${tokens / 1024}K`
  return tokens.toLocaleString()
}
const measured = computed(() => runtime.value?.measured_gpu_memory_bytes_per_device ?? null)
const hardwareBooking = computed(() => detail.value?.deploy_profile.hardware?.gpu?.memory_bytes_per_device ?? null)
const engineBooking = computed(() => runtime.value?.engine_memory_booking_bytes_per_device ?? null)
const peak = computed(() => {
  if (measured.value === null) return null
  return MEASURED_GPU_MEMORY_PARTS.reduce((sum, part) => sum + (measured.value?.[part] ?? 0), 0)
})
const headroom = computed(() =>
  hardwareBooking.value !== null && peak.value !== null ? hardwareBooking.value - peak.value : null,
)

interface MemorySlice {
  key: string
  label: string
  bytes: number | null
  color: string
  share: string
}

/** The measured parts the profile has and the headroom left in the hardware booking,
 * largest first. */
const memoryLegend = computed<MemorySlice[]>(() => {
  const whole = Math.max(hardwareBooking.value ?? 0, peak.value ?? 0)
  const share = (bytes: number | null) => (bytes === null || whole === 0 ? '' : `${Math.round((bytes / whole) * 100)}%`)
  const parts = MEASURED_GPU_MEMORY_PARTS.filter((part) => measured.value?.[part] !== undefined).map((part, index) => ({
    key: part,
    label: MEMORY_PART_LABELS[part],
    bytes: measured.value?.[part] ?? null,
    color: palette.value[index],
    share: share(measured.value?.[part] ?? null),
  }))
  if (parts.length === 0) {
    return [{ key: 'measured', label: 'Not measured yet', bytes: null, color: 'var(--muted)', share: '' }]
  }
  const left = headroom.value !== null && headroom.value > 0 ? headroom.value : 0
  // Largest first, in the legend and around the donut. Each part keeps the color it
  // was given above, so a color always names the same part.
  return [...parts, { key: 'headroom', label: 'Headroom', bytes: left, color: 'var(--muted)', share: share(left) }]
    .sort((a, b) => (b.bytes ?? 0) - (a.bytes ?? 0))
})
const memorySlices = computed(() => memoryLegend.value.filter((slice) => slice.bytes !== null && slice.bytes > 0))
const sliceValue = (slice: MemorySlice) => slice.bytes ?? 0
const sliceColor = (slice: MemorySlice) => slice.color
const memoryChartLabel = computed(() =>
  memorySlices.value.length === 0
    ? 'GPU memory: not measured'
    : `GPU memory: ${memoryLegend.value.map((slice) => `${slice.label} ${slice.bytes === null ? 'N/A' : formatMemorySize(slice.bytes)}`).join(', ')}`,
)

function sizeOrAbsent(bytes: number | null): string {
  return bytes === null ? 'N/A' : formatMemorySize(bytes)
}

const bookingRows = computed(() => {
  const overshoot = engineBooking.value !== null && peak.value !== null ? peak.value - engineBooking.value : null
  const tokens = runtime.value?.measured_kv_cache_tokens_per_replica ?? null
  return [
    {
      label: 'Hardware booking',
      hint: 'hardware.gpu.memory_bytes_per_device: the memory a replica holds on each GPU. Planning places a replica only on GPUs with this much free.',
      value: sizeOrAbsent(hardwareBooking.value),
      alert: false,
    },
    {
      label: 'Engine booking',
      hint: 'runtime.engine_memory_booking_bytes_per_device: the memory the engine is told to use. N/A: the engine is told the hardware booking.',
      value: sizeOrAbsent(engineBooking.value),
      alert: false,
    },
    {
      label: 'Measured peak',
      hint: 'The sum of runtime.measured_gpu_memory_bytes_per_device: the memory the replica used at its peak while benchmarked.',
      value: sizeOrAbsent(peak.value),
      alert: false,
    },
    {
      label: 'Headroom',
      hint: 'The hardware booking minus the measured peak. Below zero, the replica uses more than it books.',
      value: headroom.value === null ? 'N/A' : `${headroom.value < 0 ? '-' : ''}${formatMemorySize(Math.abs(headroom.value))}`,
      alert: headroom.value !== null && headroom.value < 0,
    },
    {
      label: 'Above engine booking',
      hint: 'The measured peak minus the engine booking: what the engine took beyond what it was told. N/A without an engine booking.',
      value: overshoot === null ? 'N/A' : `${overshoot < 0 ? '-' : ''}${formatMemorySize(Math.abs(overshoot))}`,
      alert: false,
    },
    {
      label: 'KV cache tokens',
      hint: 'runtime.measured_kv_cache_tokens_per_replica: how many tokens the KV cache holds across the replica\'s GPUs.',
      value: tokens === null ? 'N/A' : tokens.toLocaleString(),
      alert: false,
    },
    {
      label: 'Max-context requests',
      hint: 'How many requests of the full max context (model.capabilities.max_context_length) the KV cache holds at once: the KV cache tokens divided by the max context. Shorter requests fit more. N/A without both values.',
      value: tokens === null || maxContextLength.value === null ? 'N/A' : smartRound(tokens / maxContextLength.value),
      alert: false,
    },
  ]
})

// --- Capacity --------------------------------------------------------------------

/** The month the throughput figures are stated for. */
const SECONDS_PER_MONTH = 30 * 24 * 60 * 60
/** The context one session holds, by kind of use. */
const AGENTIC_SESSION_TOKENS = 96 * 1024
const OFFICE_SESSION_TOKENS = 32 * 1024

interface CapacityTile {
  key: string
  label: string
  hint: string
  state: 'loading' | 'failed' | 'value'
  value: string
  detail: string
}
const [DefineCapacityTile, CapacityTileView] = createReusableTemplate<{ tile: CapacityTile }>()

/** A large token count in words a reader compares: 5.2B, 1.3T. */
function formatTokenVolume(tokens: number): string {
  const units: [number, string][] = [[1e12, 'T'], [1e9, 'B'], [1e6, 'M'], [1e3, 'K']]
  const unit = units.find(([base]) => tokens >= base)
  return unit === undefined ? String(Math.round(tokens)) : `${smartRound(tokens / unit[0])}${unit[1]}`
}

/** Which of the control plane's peak rates a tile shows (`BenchmarkPeakRates`). */
type PeakRateKey = keyof BenchmarkPeakRates

/** The selected benchmark's peak rate, computed by the control plane: the same
 * function gives the model card its figures, so the two pages never disagree. */
function peakOf(key: PeakRateKey): PeakRate | null {
  return selectedPeakRates.value?.[key] ?? null
}

/** What the benchmark lacks when no workload measured the series. */
const NO_MEASURED_RATE = 'No workload of the selected benchmark measured it'

function throughputTile(key: string, label: string, peakKey: 'concurrent_decode' | 'concurrent_prefill'): CapacityTile {
  const hint = `The selected benchmark's ${peakKey} peak rate (the highest any workload reached), times 30 days of seconds: the most one replica produces when it is kept at that load all month. Real use is lower.`
  const pending = benchmarksPending(key, label, hint)
  if (pending !== null) return pending
  const peak = peakOf(peakKey)
  if (peak === null) {
    return { key, label, hint, state: 'value', value: 'N/A', detail: NO_MEASURED_RATE }
  }
  return {
    key,
    label,
    hint,
    state: 'value',
    value: `${formatTokenVolume(peak.tokens_per_second * SECONDS_PER_MONTH)} tokens`,
    detail: `${formatRate(peak.tokens_per_second)} tokens/s at ${peak.concurrency} concurrent requests (${workloadName(peak.workload)})`,
  }
}

/** A loading or failed tile while the selected benchmark has not answered; null once it
 * has, or when the profile has none. */
function benchmarksPending(key: string, label: string, hint: string): CapacityTile | null {
  const state = performanceState.value
  if (state !== 'loading' && state !== 'failed') return null
  return { key, label, hint, state, value: '', detail: '' }
}

/** One request alone: the highest rate a single user saw in any workload. */
function singleUserTile(key: string, label: string, peakKey: 'single_user_decode' | 'single_user_prefill'): CapacityTile {
  const hint = peakKey === 'single_user_decode'
    ? 'One request alone: the highest 1 / inter_token_latency_seconds_p50 at concurrency 1 of any workload in the selected benchmark. The speed one user sees while the answer is written; it varies with the answer, most with speculative decoding.'
    : 'One request alone: the highest prefill_tokens_per_second at concurrency 1 of any workload in the selected benchmark. How fast one user\'s prompt is read.'
  const pending = benchmarksPending(key, label, hint)
  if (pending !== null) return pending
  const peak = peakOf(peakKey)
  if (peak === null) {
    return { key, label, hint, state: 'value', value: 'N/A', detail: `${NO_MEASURED_RATE} at concurrency 1` }
  }
  return { key, label, hint, state: 'value', value: `${formatRate(peak.tokens_per_second)} tokens/s`, detail: `One request alone (${workloadName(peak.workload)})` }
}

/** All requests together at the concurrency the highest rate was measured at: the
 * most one replica serves. */
function concurrentTile(key: string, label: string, peakKey: 'concurrent_decode' | 'concurrent_prefill'): CapacityTile {
  const hint = `The selected benchmark's ${peakKey} peak rate: the highest any workload reached, all concurrent requests together, the most one replica serves at once.`
  const pending = benchmarksPending(key, label, hint)
  if (pending !== null) return pending
  const peak = peakOf(peakKey)
  if (peak === null) {
    return { key, label, hint, state: 'value', value: 'N/A', detail: NO_MEASURED_RATE }
  }
  return {
    key,
    label,
    hint,
    state: 'value',
    value: `${formatRate(peak.tokens_per_second)} tokens/s`,
    detail: `At ${peak.concurrency} concurrent requests (${workloadName(peak.workload)})`,
  }
}

function sessionsTile(key: string, label: string, sessionTokens: number, use: string): CapacityTile {
  const hint = `runtime.measured_kv_cache_tokens_per_replica divided by ${sessionTokens.toLocaleString()} tokens, the context one ${use} session holds, rounded: how many such sessions the KV cache keeps at the same time. Users who are not all active at once, and prompts that share a prefix, let more users share it.`
  if (detail.value === null) {
    return { key, label, hint, state: detailFailure.value !== null ? 'failed' : 'loading', value: '', detail: '' }
  }
  const tokens = runtime.value?.measured_kv_cache_tokens_per_replica ?? null
  if (tokens === null) {
    return { key, label, hint, state: 'value', value: 'N/A', detail: 'The KV cache is not measured yet' }
  }
  const context = maxContextLength.value
  const cropped = context !== null && context < sessionTokens
  return {
    key,
    label,
    hint,
    state: 'value',
    value: `${Math.round(tokens / sessionTokens).toLocaleString()} sessions`,
    detail: cropped
      ? `At ${formatTokens(sessionTokens)} each; the model accepts at most ${formatTokens(context)}`
      : `At ${formatTokens(sessionTokens)} tokens each, at the same time`,
  }
}

/** The profile's max context, prompt and completion together. */
function contextTile(): CapacityTile {
  const key = 'context'
  const label = 'Max context'
  const hint = 'model.capabilities.max_context_length: the most tokens one request holds, prompt and completion together.'
  if (detail.value === null) {
    return { key, label, hint, state: detailFailure.value !== null ? 'failed' : 'loading', value: '', detail: '' }
  }
  const context = maxContextLength.value
  if (context === null) {
    return { key, label, hint, state: 'value', value: 'N/A', detail: 'Not stated in the profile' }
  }
  return { key, label, hint, state: 'value', value: formatTokens(context), detail: `${context.toLocaleString()} tokens per request` }
}

/** An embeddings tile while the benchmarks have not answered, or the figure is absent. */
function embeddingTile(key: string, label: string, hint: string, shown: ((figures: EmbeddingPeakFigures) => { value: string; detail: string } | null)): CapacityTile {
  const pending = benchmarksPending(key, label, hint)
  if (pending !== null) return pending
  const figures = selectedPeakFigures.value
  const answer = figures === null ? null : shown(figures)
  if (answer === null) {
    return { key, label, hint, state: 'value', value: 'N/A', detail: figures === null ? 'The profile has no embeddings benchmark' : NO_MEASURED_RATE }
  }
  return { key, label, hint, state: 'value', ...answer }
}

const embeddingRateTiles = computed<CapacityTile[]>(() => [
  contextTile(),
  embeddingTile(
    'query-latency',
    'Query latency, alone',
    'embed-text-query: request_latency_seconds_p50 at concurrency 1 in the selected benchmark. How long one search question of one or two sentences waits for its vector.',
    (figures) => figures.query_latency === null ? null : {
      value: formatSeconds(figures.query_latency.seconds_p50),
      detail: figures.query_latency.seconds_p95 === null ? 'One question alone (p50)' : `One question alone (p50); p95 ${formatSeconds(figures.query_latency.seconds_p95)}`,
    },
  ),
  embeddingTile(
    'query-throughput',
    'Queries, at most',
    'embed-text-query: the highest inputs_per_second in the selected benchmark: the search questions one replica embeds per second, all requests together.',
    (figures) => figures.query_throughput === null ? null : {
      value: `${formatRate(figures.query_throughput.inputs_per_second)} /s`,
      detail: `At ${figures.query_throughput.concurrency} concurrent requests`,
    },
  ),
  embeddingTile(
    'indexing-throughput',
    'Indexing, at most',
    'embed-text-indexing: the highest inputs_per_second in the selected benchmark: the document chunks of about 500 tokens (500 in 1.1.0, 512 in 1.0.0) one replica embeds per second, in batches of 32.',
    (figures) => figures.indexing_throughput === null ? null : {
      value: `${formatRate(figures.indexing_throughput.inputs_per_second)} chunks/s`,
      detail: `At ${figures.indexing_throughput.concurrency} concurrent requests of 32 chunks`,
    },
  ),
])

const rateTiles = computed<CapacityTile[]>(() => embeddings.value ? embeddingRateTiles.value : [
  contextTile(),
  singleUserTile('single-user-decode', 'Single-user decode, at most', 'single_user_decode'),
  concurrentTile('concurrent-decode', 'Concurrent decode, at most', 'concurrent_decode'),
  singleUserTile('single-user-prefill', 'Single-user prefill, at most', 'single_user_prefill'),
  concurrentTile('concurrent-prefill', 'Concurrent prefill, at most', 'concurrent_prefill'),
])

const embeddingCapacityTiles = computed<CapacityTile[]>(() => [
  embeddingTile(
    'indexing-month',
    'Indexing per month, at most',
    'embed-text-indexing: the highest inputs_per_second times 30 days of seconds: the most chunks of about 500 tokens one replica embeds when kept at that load all month. Real use is lower.',
    (figures) => figures.indexing_throughput === null ? null : {
      value: `${formatTokenVolume(figures.indexing_throughput.inputs_per_second * SECONDS_PER_MONTH)} chunks`,
      detail: `${formatRate(figures.indexing_throughput.inputs_per_second)} chunks/s all month`,
    },
  ),
])

const capacityTiles = computed<CapacityTile[]>(() => embeddings.value ? embeddingCapacityTiles.value : [
  throughputTile('decode-month', 'Decode per month, at most', 'concurrent_decode'),
  throughputTile('prefill-month', 'Prefill per month, at most', 'concurrent_prefill'),
  sessionsTile('agentic-sessions', 'Agentic sessions (96K)', AGENTIC_SESSION_TOKENS, 'agentic'),
  sessionsTile('office-sessions', 'Office sessions (32K)', OFFICE_SESSION_TOKENS, 'office work'),
])

// --- Performance -----------------------------------------------------------------

/** Whether the page shows an embedding model's figures: its embeddings benchmarks, in
 * inputs per second and request latency, in place of tokens per second. */
const embeddings = computed(() => props.record?.embedding === true)

type AnyBenchmark = DeployProfileBenchmark | DeployProfileEmbeddingBenchmark | DeployProfileOcrBenchmark | DeployProfileDecisionBenchmark
/** The benchmarks the performance view selects from: text generation, or embeddings. */
type PerformanceBenchmark = DeployProfileBenchmark | DeployProfileEmbeddingBenchmark

/** The kind of benchmark the performance view selects from: an embedding model's
 * embeddings benchmarks, else its text generation benchmarks. */
const performanceKind = computed<'performance' | 'embedding'>(() => (embeddings.value ? 'embedding' : 'performance'))

/** The benchmark files the performance view selects from, in short: null until the
 * record answered. OCR and decision files show in their own sections. */
const shownBenchmarks = computed<DeployProfileBenchmarkFileEntry[] | null>(() =>
  props.record === null ? null : entriesOf(performanceKind.value),
)
const shownPath = computed(() =>
  embeddings.value
    ? props.record?.shown_embedding_benchmark_file?.path ?? null
    : props.record?.shown_benchmark_file?.path ?? null,
)

const selectedBenchmarkPath = ref<string | null>(null)
watch(
  () => [shownBenchmarks.value, shownPath.value] as const,
  ([benchmarks, shown]) => {
    if (benchmarks === null) return
    const keep = benchmarks.some((benchmark) => benchmark.path === selectedBenchmarkPath.value)
    if (!keep) selectedBenchmarkPath.value = shown ?? benchmarks[0]?.path ?? null
  },
  { immediate: true },
)
// The selected file is read in full when it is selected; one read per file per page.
watch(
  [performanceKind, selectedBenchmarkPath, benchmarkFiles.cacheGeneration],
  ([kind, path]) => {
    if (path !== null) benchmarkFiles.request(kind, path)
  },
  { immediate: true },
)
const selectedState = computed(() =>
  selectedBenchmarkPath.value === null ? null : benchmarkFiles.stateOf(performanceKind.value, selectedBenchmarkPath.value),
)
const selectedBenchmark = computed<PerformanceBenchmark | null>(() =>
  selectedState.value?.state === 'value' ? selectedState.value.file : null,
)

/** Where the performance view stands: the record or the selected file not answered
 * yet, one of them failed, no file to show, or the selected file. */
const performanceState = computed<'loading' | 'failed' | 'none' | 'value'>(() => {
  if (props.recordFailure !== null) return 'failed'
  if (shownBenchmarks.value === null) return 'loading'
  if (selectedState.value === null) return 'none'
  if (selectedState.value.state === 'failed') return 'failed'
  return selectedState.value.state === 'loading' ? 'loading' : 'value'
})
const performanceFailure = computed<ApiFailure | null>(() => {
  if (props.recordFailure !== null) return props.recordFailure
  return selectedState.value?.state === 'failed' ? selectedState.value.failure : null
})
/** The selected benchmark's peak figures, of the kind the control plane computed for it. */
const selectedPeakRates = computed<BenchmarkPeakRates | null>(() => {
  const benchmark = selectedBenchmark.value
  return benchmark !== null && 'peak_rates' in benchmark ? benchmark.peak_rates : null
})
const selectedPeakFigures = computed<EmbeddingPeakFigures | null>(() => {
  const benchmark = selectedBenchmark.value
  return benchmark !== null && 'peak_figures' in benchmark ? benchmark.peak_figures : null
})
/** One result as the charts read it: a text generation, an embeddings, an OCR or a
 * decision result, its series by name. */
interface ShownResult {
  workload: string
  stop_reason: string
  plateau_concurrency?: number | null
  levels: BenchmarkLevels & EmbeddingBenchmarkLevels & OcrBenchmarkLevels & DecisionBenchmarkLevels
}

/** The workload the legend lists first: the mix closest to real use, or the query a
 * user waits on. */
const FIRST_WORKLOADS = ['mixed-load', 'embed-text-query', 'decide-text']

/** The selected benchmark's results, the first workload first, the others in the file's
 * order. A result's place here is its color in every chart. */
function orderedResultsOf(benchmark: AnyBenchmark | null): ShownResult[] {
  const results: ShownResult[] = benchmark?.results ?? []
  const isFirst = (result: ShownResult) => FIRST_WORKLOADS.includes(result.workload.split('/')[0])
  return [...results.filter(isFirst), ...results.filter((result) => !isFirst(result))]
}
const orderedResults = computed<ShownResult[]>(() => orderedResultsOf(selectedBenchmark.value))

/** The workload the pointer or the keyboard is on in the legend; its curves stand out. */
const hoveredWorkload = ref<string | null>(null)
/** The workload clicked in the legend; only its curves are drawn. */
const isolatedWorkload = ref<string | null>(null)
watch(selectedBenchmarkPath, () => {
  hoveredWorkload.value = null
  isolatedWorkload.value = null
})

/** A workload as the legend writes it: the name, then the version in grey
 * ("mixed-load" and "/1.0.0"). */
function workloadName(workload: string): string {
  return workload.split('/')[0]
}
function workloadVersion(workload: string): string {
  const slash = workload.indexOf('/')
  return slash === -1 ? '' : workload.slice(slash)
}

function toggleIsolated(workload: string): void {
  isolatedWorkload.value = isolatedWorkload.value === workload ? null : workload
}

/** Whether the legend draws a workload at full strength: it is drawn, and no other
 * workload is highlighted. */
function workloadShown(workload: string): boolean {
  if (isolatedWorkload.value !== null && isolatedWorkload.value !== workload) return false
  return hoveredWorkload.value === null || hoveredWorkload.value === workload
}

/** A curve's color: faded while another workload is highlighted. */
function curveColor(color: string, workload: string): string {
  return hoveredWorkload.value === null || hoveredWorkload.value === workload ? color : `${color}33`
}

/** A band's opacity: light behind its curve, lighter still while another workload is
 * highlighted. */
function bandOpacity(workload: string): number {
  return hoveredWorkload.value === null || hoveredWorkload.value === workload ? 0.18 : 0.04
}

/** One level of a band: the low and the high edge at one concurrency. */
interface BandPoint {
  concurrency: number
  low: number
  high: number
}

interface ChartBand {
  key: string
  color: string
  opacity: number
  points: BandPoint[]
}

const bandConcurrencyOf = (point: BandPoint) => point.concurrency
const bandLowOf = (point: BandPoint) => point.low
const bandHeightOf = (point: BandPoint) => point.high - point.low

interface ChartRow {
  concurrency: number
  values: (number | undefined)[]
}

interface PerformanceChart {
  key: string
  title: string
  unit: string
  description: string
  note: string | null
  rows: ChartRow[]
  bands: ChartBand[]
  accessors: ((row: ChartRow) => number | undefined)[]
  colors: (row: unknown, index: number) => string
  dashes: (row: unknown, index: number) => number[]
  format: (value: number) => string
  tooltip: (row: ChartRow) => string
  ticks: number[]
}

interface ChartLine {
  workload: string
  label: string
  color: string
  dashed: boolean
  valueAt: (result: ShownResult, levelIndex: number) => number | null
  /** The spread drawn behind the curve at one level, low and high; null where the
   * benchmark has none. */
  bandAt: ((result: ShownResult, levelIndex: number) => [number, number] | null) | null
  result: ShownResult
}

function seriesValue(series: BenchmarkSeries | undefined, index: number): number | null {
  return series?.[index] ?? null
}

const concurrencyOf = (row: ChartRow) => row.concurrency
/** Every chart's y axis starts at 0, so the heights of two charts compare; the top
 * follows the data. */
const Y_FROM_ZERO: [number, undefined] = [0, undefined]
const concurrencyScale = () => Scale.scaleLog().base(2)
function formatConcurrency(value: number | Date): string {
  return String(value)
}

/** The x axis ticks of a chart: the powers of two up to its highest level. */
function concurrencyTicksOf(lines: ChartLine[]): number[] {
  const highest = Math.max(1, ...lines.flatMap((line) => line.result.levels.concurrency))
  const ticks: number[] = []
  for (let tick = 1; tick <= highest; tick *= 2) ticks.push(tick)
  return ticks
}

/** A tooltip's absence marker: grey, so the measured values stand out. */
const TOOLTIP_ABSENT = '<span style="color:var(--muted-foreground)">N/A</span>'

function buildChart(
  key: string,
  title: string,
  unit: string,
  note: string | null,
  lines: ChartLine[],
  format: (value: number) => string,
): PerformanceChart {
  const byConcurrency = new Map<number, (number | undefined)[]>()
  lines.forEach((line, lineIndex) => {
    line.result.levels.concurrency.forEach((concurrency, levelIndex) => {
      let values = byConcurrency.get(concurrency)
      if (values === undefined) {
        values = new Array<number | undefined>(lines.length).fill(undefined)
        byConcurrency.set(concurrency, values)
      }
      values[lineIndex] = line.valueAt(line.result, levelIndex) ?? undefined
    })
  })
  const rows = [...byConcurrency.entries()]
    .sort(([a], [b]) => a - b)
    .map(([concurrency, values]) => ({ concurrency, values }))
  return {
    key,
    title,
    unit,
    note,
    description: `${title} by concurrent requests for ${lines.map((line) => line.label).join(', ')}`,
    rows,
    // A level without both edges is left out of the band, never drawn at 0.
    bands: lines.flatMap((line, lineIndex) => {
      const bandAt = line.bandAt
      if (bandAt === null) return []
      const points = line.result.levels.concurrency.flatMap((concurrency, levelIndex) => {
        const edges = bandAt(line.result, levelIndex)
        return edges === null ? [] : [{ concurrency, low: Math.min(...edges), high: Math.max(...edges) }]
      })
      return points.length === 0
        ? []
        : [{ key: `${line.workload}-${lineIndex}`, color: line.color, opacity: bandOpacity(line.workload), points }]
    }),
    accessors: lines.map((_line, index) => (row: ChartRow) => row.values[index]),
    colors: (_row, index) => {
      const line = lines[index]
      return line === undefined ? palette.value[0] : curveColor(line.color, line.workload)
    },
    dashes: (_row, index) => (lines[index]?.dashed ? [4, 3] : []),
    format,
    ticks: concurrencyTicksOf(lines),
    tooltip: (row) =>
      [
        `${row.concurrency} concurrent request${row.concurrency === 1 ? '' : 's'}`,
        ...lines.map((line, index) => {
          const value = row.values[index]
          return `<span style="color:${line.color}">${line.dashed ? '- -' : '--'}</span> ${escapeHtml(line.label)}: ${value === undefined ? TOOLTIP_ABSENT : escapeHtml(format(value))}`
        }),
      ].join('<br/>'),
  }
}

/** The curves over concurrency of one benchmark, of its kind: the performance view's
 * selected benchmark, or an OCR or decision file in its section's dialog. */
function chartsOf(benchmark: AnyBenchmark | null): PerformanceChart[] {
  const perWorkload = (valueAt: ChartLine['valueAt'], bandAt: ChartLine['bandAt'] = null): ChartLine[] =>
    orderedResultsOf(benchmark)
      .map((result, index) => ({
        workload: result.workload,
        label: result.workload.split('/')[0],
        color: workloadColor(index),
        dashed: false,
        valueAt,
        bandAt,
        result,
      }))
      .filter((line) => isolatedWorkload.value === null || line.workload === isolatedWorkload.value)
  if (benchmark !== null && isOcrBenchmark(benchmark)) {
    return [
      buildChart(
        'pages',
        'Pages/min, total',
        'pages/min',
        'Pages answered per minute, all requests together.',
        perWorkload((result, index) => seriesValue(result.levels.pages_per_minute, index)),
        formatRate,
      ),
      buildChart(
        'seconds-per-page',
        'Seconds per page',
        'seconds',
        'From sending a page to its whole text. Line: the median (p50). Band: up to the slowest 5% (p95).',
        perWorkload(
          (result, index) => seriesValue(result.levels.seconds_per_page_p50, index),
          (result, index) => {
            const median = seriesValue(result.levels.seconds_per_page_p50, index)
            const slow = seriesValue(result.levels.seconds_per_page_p95, index)
            return median === null || slow === null ? null : [median, slow]
          },
        ),
        formatSeconds,
      ),
    ]
  }
  if (benchmark !== null && isDecisionBenchmark(benchmark)) {
    return [
      buildChart(
        'decisions',
        'Decisions/s, total',
        'decisions/s',
        'Decisions answered per second, all requests together.',
        perWorkload((result, index) => seriesValue(result.levels.decisions_per_second, index)),
        formatRate,
      ),
      buildChart(
        'seconds-per-decision',
        'Seconds per decision',
        'seconds',
        'From sending a decision to its answer. Line: the median (p50). Band: up to the slowest 5% (p95).',
        perWorkload(
          (result, index) => seriesValue(result.levels.seconds_per_decision_p50, index),
          (result, index) => {
            const median = seriesValue(result.levels.seconds_per_decision_p50, index)
            const slow = seriesValue(result.levels.seconds_per_decision_p95, index)
            return median === null || slow === null ? null : [median, slow]
          },
        ),
        formatSeconds,
      ),
      buildChart(
        'decisions-correct',
        'Correct answers',
        'share',
        "The share of a level's answers that equal their gold answer. A level that falls below the others answered fast and wrong.",
        perWorkload((result, index) => {
          const correct = seriesValue(result.levels.decisions_correct, index)
          const requests = seriesValue(result.levels.requests, index)
          return correct === null || !requests ? null : correct / requests
        }),
        formatShare,
      ),
    ]
  }
  if (embeddings.value) {
    return [
      buildChart(
        'inputs',
        'Inputs/s, total',
        'inputs/s',
        'Inputs embedded per second, a batch counted input by input.',
        perWorkload((result, index) => seriesValue(result.levels.inputs_per_second, index)),
        formatRate,
      ),
      buildChart(
        'request-latency',
        'Request latency',
        'seconds',
        'From sending a request to its whole answer, all of its inputs. Line: the median (p50). Band: up to the slowest 5% (p95).',
        perWorkload(
          (result, index) => seriesValue(result.levels.request_latency_seconds_p50, index),
          (result, index) => {
            const median = seriesValue(result.levels.request_latency_seconds_p50, index)
            const slow = seriesValue(result.levels.request_latency_seconds_p95, index)
            return median === null || slow === null ? null : [median, slow]
          },
        ),
        formatSeconds,
      ),
    ]
  }
  return [
    buildChart(
      'decode',
      'Decode tokens/s, total',
      'tokens/s',
      'Band: one standard deviation over the measurement window.',
      perWorkload(
        (result, index) => seriesValue(result.levels.decode_tokens_per_second, index),
        (result, index) => {
          const mean = seriesValue(result.levels.decode_tokens_per_second, index)
          const cv = seriesValue(result.levels.decode_tokens_per_second_cv, index)
          return mean === null || cv === null ? null : [Math.max(0, mean * (1 - cv)), mean * (1 + cv)]
        },
      ),
      formatRate,
    ),
    buildChart(
      'decode-per-request',
      'Decode tokens/s, single user',
      'tokens/s',
      'One over the median inter-token latency: the speed one user sees. Band: down to the slowest 5% (p95).',
      perWorkload(
        (result, index) => {
          const latency = seriesValue(result.levels.inter_token_latency_seconds_p50, index)
          return latency ? 1 / latency : null
        },
        (result, index) => {
          const median = seriesValue(result.levels.inter_token_latency_seconds_p50, index)
          const slow = seriesValue(result.levels.inter_token_latency_seconds_p95, index)
          return median && slow ? [1 / slow, 1 / median] : null
        },
      ),
      formatRate,
    ),
    buildChart(
      'prefill',
      'Prefill tokens/s, total',
      'tokens/s',
      null,
      perWorkload((result, index) => seriesValue(result.levels.prefill_tokens_per_second, index)),
      formatRate,
    ),
    buildChart(
      'ttft',
      'Time to first token',
      'seconds',
      'Line: the median (p50). Band: up to the slowest 5% (p95).',
      perWorkload(
        (result, index) => seriesValue(result.levels.time_to_first_token_seconds_p50, index),
        (result, index) => {
          const median = seriesValue(result.levels.time_to_first_token_seconds_p50, index)
          const slow = seriesValue(result.levels.time_to_first_token_seconds_p95, index)
          return median === null || slow === null ? null : [median, slow]
        },
      ),
      formatSeconds,
    ),
  ]
}

const performanceCharts = computed<PerformanceChart[]>(() => chartsOf(selectedBenchmark.value))

// --- The large view --------------------------------------------------------------

/** The chart shown at the size of the window: 'gpu-memory' or a performance chart's
 * key; null while none is. */
const largeView = ref<string | null>(null)
const largeViewChart = computed(() =>
  largeView.value === null || largeView.value === 'gpu-memory'
    ? null
    : performanceCharts.value.find((chart) => chart.key === largeView.value) ?? null,
)
// A chart that is gone (another benchmark has no such chart) closes its large view.
watch(largeViewChart, (chart) => {
  if (largeView.value !== null && largeView.value !== 'gpu-memory' && chart === null) largeView.value = null
})
/** The large chart fills the space the dialog leaves it. */
const largeChartArea = ref<HTMLElement | null>(null)
const { height: largeChartAreaHeight } = useElementSize(largeChartArea)
const largeChartHeight = computed(() => Math.max(240, Math.floor(largeChartAreaHeight.value)))
</script>

<style scoped>
.overview-chart {
  --vis-axis-grid-color: color-mix(in oklab, currentColor 12%, transparent);
  --vis-axis-tick-color: transparent;
  --vis-axis-tick-label-color: var(--muted-foreground);
  --vis-axis-label-color: var(--muted-foreground);
  --vis-axis-tick-label-font-size: 10px;
  --vis-axis-label-font-size: 10px;
  --vis-tooltip-background-color: var(--card);
  --vis-tooltip-text-color: var(--card-foreground);
  --vis-tooltip-border-color: var(--border);
  --vis-donut-background-color: var(--muted);
}

/* The large view: larger axis text and tooltip text, for reading from a distance. */
.overview-large-view {
  --vis-axis-tick-label-font-size: 14px;
  --vis-axis-label-font-size: 14px;
  --vis-tooltip-padding: 10px 14px;
  font-size: 14px;
}

/* The large-view button in a chart's upper right corner. */
.large-view-button {
  display: inline-flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  width: 1.5rem;
  height: 1.5rem;
  border-radius: 0.25rem;
  color: var(--muted-foreground);
  transition: color 150ms, background-color 150ms;
}
.large-view-button:hover:not(:disabled) {
  color: var(--foreground);
  background: var(--accent);
}
.large-view-button:focus-visible {
  outline: 2px solid var(--ring);
  outline-offset: 1px;
}
.large-view-button:disabled {
  cursor: not-allowed;
  opacity: 0.5;
}
</style>
