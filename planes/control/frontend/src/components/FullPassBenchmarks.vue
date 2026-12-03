<template>
  <!-- One benchmark kind whose workloads end in a full pass with an accuracy: OCR
       (pages) or decisions. The same layout as the agentic benchmarks: the figures in
       a line, the accuracy by group as a radar, every level and group in a dialog. -->
  <section class="rounded-md border bg-card p-4" :aria-labelledby="`${kind}-benchmarks-title`" :data-testid="`${kind}-benchmarks`">
    <div class="mb-3 flex flex-wrap items-start gap-2">
      <div class="min-w-0">
        <h2 :id="`${kind}-benchmarks-title`" class="text-sm font-medium">{{ words.title }}</h2>
        <p class="text-xs text-muted-foreground" :data-testid="`${kind}-benchmarks-subject`">
          <template v-if="selected !== null">
            {{ selected.subject.hardware.gpu.count }} x {{ selected.subject.hardware.gpu.product }}
            · {{ selected.subject.engine.image }} · measured on {{ formatMeasuredOn(selected.measured_on) }}
          </template>
          <template v-else>&nbsp;</template>
        </p>
      </div>
      <div class="ml-auto flex items-center gap-2 text-xs text-muted-foreground">
        <span :id="`${kind}-benchmarks-select-label`">Benchmark</span>
        <Select v-model="selectedPath" :disabled="entries.length < 2">
          <SelectTrigger
            class="h-7 w-auto min-w-[8rem] border-transparent text-xs text-foreground shadow-none!"
            :aria-labelledby="`${kind}-benchmarks-select-label`"
            :title="entries.length < 2 ? `The profile has one ${words.file}` : undefined"
            :data-testid="`${kind}-benchmarks-select`"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem v-for="entry in entries" :key="entry.path" :value="entry.path" class="text-xs">
              {{ formatMeasuredOn(entry.measured_on) }} · {{ entry.gpu_product ?? 'N/A' }}
            </SelectItem>
          </SelectContent>
        </Select>
        <Button variant="outline" size="sm" class="h-7 text-xs" :disabled="selected === null" :data-testid="`${kind}-benchmarks-details`" @click="detailsOpen = true">
          Details
        </Button>
      </div>
    </div>

    <!-- The selected file in full: read when it is selected, once per page. -->
    <div v-if="selectedState?.state === 'loading'" class="flex justify-center py-6">
      <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" :data-testid="`${kind}-benchmarks-loading`" />
    </div>
    <ApiFailureMessage
      v-else-if="selectedState?.state === 'failed'"
      :failure="selectedState.failure"
      class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
      :data-testid="`${kind}-benchmarks-error`"
    />
    <div v-else-if="selected !== null" class="grid gap-4 lg:grid-cols-[minmax(0,1fr)_minmax(0,36rem)]">
      <div class="space-y-3 text-xs">
        <!-- The control plane's figures of the file, the ones the model card shows. -->
        <dl class="flex flex-wrap gap-x-6 gap-y-1" :data-testid="`${kind}-benchmarks-figures`">
          <div v-for="figure in figures" :key="figure.key" class="flex items-baseline gap-1.5">
            <dt class="flex items-center gap-1 text-muted-foreground">{{ figure.label }} <InfoHint :text="figure.hint" /></dt>
            <dd class="text-sm font-semibold tabular-nums" :title="figure.detail">{{ figure.value }}</dd>
          </div>
        </dl>
        <!-- One line per workload: its full pass, as the file states it. -->
        <ul class="space-y-1" :data-testid="`${kind}-benchmarks-workloads`">
          <li v-for="result in selected.results" :key="result.workload" class="flex flex-wrap items-baseline gap-x-3 gap-y-0.5">
            <span class="min-w-[10rem] font-medium">{{ result.workload }}</span>
            <template v-if="result.full_pass">
              <span class="tabular-nums">{{ result.full_pass.accuracy ? `${formatShare(result.full_pass.accuracy.score)} ${words.scoreName}` : 'No accuracy' }}</span>
              <span class="tabular-nums text-muted-foreground">over {{ result.full_pass.requests }} {{ words.requests }}, {{ result.full_pass.requests_failed ?? 0 }} failed, at {{ result.full_pass.concurrency }} concurrent</span>
            </template>
            <span v-else class="text-muted-foreground">No full pass: the workload version makes none</span>
          </li>
        </ul>
      </div>

      <BenchmarkRadar
        v-if="radarAxes.length > 0"
        :axes="radarAxes"
        :caption="`${words.scoreLabel} by group of ${accuracyResult?.workload}`"
        group-header="Group"
        :count-header="words.groupCount"
        :share-header="words.scoreLabel"
        :test-id="`${kind}-benchmarks-radar`"
      />
      <p v-else class="py-6 text-center text-xs text-muted-foreground" :data-testid="`${kind}-benchmarks-no-accuracy`">
        N/A: no workload of this file made a full pass with an accuracy.
      </p>
    </div>
  </section>

  <!-- Depth one step away: the curves over concurrency, then each workload's full pass,
       its groups and its levels. -->
  <Dialog :open="detailsOpen && selected !== null" @update:open="(open: boolean) => { detailsOpen = open }">
    <DialogContent v-if="selected !== null" class="max-h-[calc(100vh-4rem)] max-w-5xl overflow-y-auto">
      <div class="flex min-w-0 flex-col gap-4" :data-testid="`${kind}-benchmarks-dialog`">
        <DialogHeader>
          <DialogTitle>{{ words.title }}</DialogTitle>
          <DialogDescription>
            {{ selected.subject.hardware.gpu.count }} x {{ selected.subject.hardware.gpu.product }}
            · measured on {{ formatMeasuredOn(selected.measured_on) }} · {{ selected.path }}
          </DialogDescription>
        </DialogHeader>
        <!-- The speed over concurrency, drawn by the page with the performance view's
             own curves. -->
        <slot name="curves" :benchmark="selected" />
        <div v-for="result in selected.results" :key="result.workload" class="space-y-2">
          <h3 class="text-xs font-medium">{{ result.workload }} <span class="font-normal text-muted-foreground">· stopped: {{ result.stop_reason }}</span></h3>
          <dl v-if="result.full_pass" class="grid grid-cols-2 gap-x-4 gap-y-1 text-xs sm:grid-cols-4">
            <div><dt class="text-muted-foreground">Full pass at</dt><dd>{{ result.full_pass.concurrency }} concurrent</dd></div>
            <div><dt class="text-muted-foreground">{{ words.requestsLabel }}</dt><dd class="tabular-nums">{{ result.full_pass.requests }} ({{ result.full_pass.requests_failed ?? 0 }} failed)</dd></div>
            <div><dt class="text-muted-foreground">{{ words.rateLabel }}</dt><dd class="tabular-nums">{{ optional(fullPassRate(result), formatRate) }}</dd></div>
            <div v-if="kind === 'ocr'"><dt class="text-muted-foreground">Pages truncated</dt><dd class="tabular-nums">{{ optional(ocrTruncated(result), String) }}</dd></div>
            <div v-else><dt class="text-muted-foreground">Expected calibration error</dt><dd class="tabular-nums">{{ optional(calibrationError(result), (value) => value.toFixed(3)) }}</dd></div>
          </dl>
          <p v-else class="text-xs text-muted-foreground">No full pass: the workload version makes none.</p>
          <div v-if="result.full_pass?.accuracy" class="overflow-x-auto">
            <table class="w-full text-xs tabular-nums">
              <caption class="mb-1 text-left text-xs">{{ words.scoreLabel }} {{ formatShare(result.full_pass.accuracy.score) }}: {{ words.scoreMeaning }}</caption>
              <thead><tr class="border-b text-left text-muted-foreground"><th scope="col" class="py-1 pr-3 font-normal">Group</th><th scope="col" class="py-1 pr-3 font-normal">{{ words.groupCount }}</th><th scope="col" class="py-1 pr-3 font-normal">{{ words.scoreLabel }}</th></tr></thead>
              <tbody>
                <tr v-for="group in groupsOf(result)" :key="group.name" class="border-b last:border-0">
                  <th scope="row" class="py-1 pr-3 text-left font-normal">{{ group.name }}</th>
                  <td class="py-1 pr-3">{{ group.count }}</td>
                  <td class="py-1 pr-3">{{ formatShare(group.score) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="overflow-x-auto">
            <table class="w-full text-xs tabular-nums">
              <caption class="mb-1 text-left text-xs">Levels</caption>
              <thead>
                <tr class="border-b text-left text-muted-foreground">
                  <th scope="col" class="py-1 pr-3 font-normal">Concurrency</th>
                  <th v-for="column in words.levelColumns" :key="column.series" scope="col" class="py-1 pr-3 font-normal">{{ column.label }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(concurrency, index) in result.levels.concurrency" :key="concurrency" class="border-b last:border-0">
                  <th scope="row" class="py-1 pr-3 text-left font-normal">{{ concurrency }}</th>
                  <td v-for="column in words.levelColumns" :key="column.series" class="py-1 pr-3">{{ levelValue(result, column, index) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import BenchmarkRadar, { type RadarAxis } from '@/components/BenchmarkRadar.vue'
import type { DeployProfileBenchmarkFiles } from '@/composables/useDeployProfileBenchmarkFiles'
import type { DeployProfileBenchmarkFileEntry } from '@/utils/modelCatalogDeployProfiles'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import {
  formatMeasuredOn,
  formatRate,
  formatSeconds,
  formatShare,
  type DecisionBenchmarkResult,
  type DeployProfileDecisionBenchmark,
  type DeployProfileOcrBenchmark,
  type OcrBenchmarkResult,
} from '@/utils/deployProfileOverview'

type Kind = 'ocr' | 'decisions'
type AnyResult = OcrBenchmarkResult | DecisionBenchmarkResult
interface LevelColumn {
  series: string
  label: string
  format: (value: number) => string
}

defineSlots<{
  /** The selected file's curves over concurrency, at the top of the dialog. */
  curves?: (props: { benchmark: DeployProfileOcrBenchmark | DeployProfileDecisionBenchmark }) => unknown
}>()

const props = defineProps<{
  kind: Kind
  /** The profile's benchmark files of this kind in short, from its record, newest first. */
  entries: DeployProfileBenchmarkFileEntry[]
  /** The file the model card shows, selected first. */
  shownPath: string | null
  /** The page's benchmark files: the selected one is read in full once. */
  benchmarkFiles: DeployProfileBenchmarkFiles
}>()

/** The benchmark kind the control plane names this section's files by. */
const fileKind = computed(() => (props.kind === 'ocr' ? 'ocr' : 'decision'))

const integer = (value: number) => String(Math.round(value))

/** What differs between the two kinds: words and the series names of their schemas. */
const WORDS: Record<Kind, {
  title: string
  file: string
  requests: string
  requestsLabel: string
  rateLabel: string
  scoreName: string
  scoreLabel: string
  scoreMeaning: string
  groupCount: string
  levelColumns: LevelColumn[]
}> = {
  ocr: {
    title: 'OCR',
    file: 'OCR benchmark file',
    requests: 'pages',
    requestsLabel: 'Pages',
    rateLabel: 'Pages/min',
    scoreName: 'olmOCR-Bench',
    scoreLabel: 'olmOCR-Bench score',
    scoreMeaning: 'the mean of the groups, as olmOCR-Bench publishes its scores; every group counts the same, whatever its number of tests.',
    groupCount: 'Tests',
    levelColumns: [
      { series: 'pages_per_minute', label: 'Pages/min', format: formatRate },
      { series: 'seconds_per_page_p50', label: 's/page p50', format: formatSeconds },
      { series: 'seconds_per_page_p95', label: 's/page p95', format: formatSeconds },
      { series: 'pages_truncated', label: 'Truncated', format: integer },
    ],
  },
  decisions: {
    title: 'Decisions',
    file: 'decision benchmark file',
    requests: 'cases',
    requestsLabel: 'Cases',
    rateLabel: 'Decisions/s',
    scoreName: 'correct',
    scoreLabel: 'Correct answers',
    scoreMeaning: 'the share of all cases answered with their gold answer.',
    groupCount: 'Cases',
    levelColumns: [
      { series: 'decisions_per_second', label: 'Decisions/s', format: formatRate },
      { series: 'seconds_per_decision_p50', label: 's/decision p50', format: formatSeconds },
      { series: 'seconds_per_decision_p95', label: 's/decision p95', format: formatSeconds },
      { series: 'requests', label: 'Requests', format: integer },
      { series: 'decisions_correct', label: 'Correct', format: integer },
    ],
  },
}

const words = computed(() => WORDS[props.kind])

const selectedPath = ref<string | null>(null)
watch(
  () => [props.shownPath, props.entries] as const,
  ([shownPath, listed]) => {
    if (selectedPath.value === null || !listed.some((entry) => entry.path === selectedPath.value)) {
      selectedPath.value = shownPath ?? listed[0]?.path ?? null
    }
  },
  { immediate: true },
)
// The selected file is read in full when it is selected; a file read before is kept.
watch(
  [selectedPath, () => props.benchmarkFiles.cacheGeneration.value],
  ([path]) => {
    if (path !== null) props.benchmarkFiles.request(fileKind.value, path)
  },
  { immediate: true },
)
const selectedState = computed(() =>
  selectedPath.value === null ? null : props.benchmarkFiles.stateOf(fileKind.value, selectedPath.value),
)
const selected = computed<DeployProfileOcrBenchmark | DeployProfileDecisionBenchmark | null>(() =>
  selectedState.value?.state === 'value' ? selectedState.value.file : null,
)
const detailsOpen = ref(false)

interface Figure {
  key: string
  label: string
  hint: string
  value: string
  detail: string
}

/** The control plane's peak figures of the selected file, the ones the model card shows;
 * N/A where no workload measured one. */
const figures = computed<Figure[]>(() => {
  const benchmark = selected.value
  if (benchmark === null) return []
  const accuracy = benchmark.peak_figures.accuracy
  const accuracyFigure: Figure = {
    key: 'accuracy',
    label: words.value.scoreLabel,
    hint: `full_pass.accuracy.score of the first workload that made a full pass: ${words.value.scoreMeaning}`,
    value: accuracy === null ? 'N/A' : formatShare(accuracy.score),
    detail: accuracy === null ? '' : accuracy.workload,
  }
  if ('single_page' in benchmark.peak_figures) {
    const { single_page: single, peak_throughput: peak } = benchmark.peak_figures
    return [
      { key: 'single', label: 'One page, alone', hint: 'seconds_per_page_p50 at concurrency 1: how long one page waits for its text when it is the only one.', value: single === null ? 'N/A' : formatSeconds(single.seconds_p50), detail: single?.workload ?? '' },
      { key: 'peak', label: 'Pages/min, at most', hint: 'The highest pages_per_minute at any concurrency: the pages one replica reads, all requests together.', value: peak === null ? 'N/A' : `${formatRate(peak.pages_per_minute)} at ${peak.concurrency} concurrent`, detail: peak?.workload ?? '' },
      accuracyFigure,
    ]
  }
  const { single_decision: single, peak_throughput: peak } = benchmark.peak_figures
  return [
    { key: 'single', label: 'One decision, alone', hint: 'seconds_per_decision_p50 at concurrency 1: how long one typed decision waits for its answer when it is the only one.', value: single === null ? 'N/A' : formatSeconds(single.seconds_p50), detail: single?.workload ?? '' },
    { key: 'peak', label: 'Decisions/s, at most', hint: 'The highest decisions_per_second at any concurrency: the decisions one replica answers, all requests together.', value: peak === null ? 'N/A' : `${formatRate(peak.decisions_per_second)} at ${peak.concurrency} concurrent`, detail: peak?.workload ?? '' },
    accuracyFigure,
  ]
})

/** The workload whose accuracy the card shows (the control plane names it). */
const accuracyResult = computed<AnyResult | null>(() => {
  const benchmark = selected.value
  const workload = benchmark?.peak_figures.accuracy?.workload
  if (benchmark === null || workload === undefined) return null
  return (benchmark.results as AnyResult[]).find((result) => result.workload === workload) ?? null
})

interface Group {
  name: string
  count: number
  score: number
}

/** A full pass's groups as the file states them: OCR counts tests, decisions cases. */
function groupsOf(result: AnyResult): Group[] {
  const groups = result.full_pass?.accuracy?.groups ?? []
  return groups.map((group) => ({ name: group.name, count: 'tests' in group ? group.tests : group.cases, score: group.score }))
}

const radarAxes = computed<RadarAxis[]>(() =>
  accuracyResult.value === null
    ? []
    : groupsOf(accuracyResult.value).map((group) => ({
        key: group.name,
        label: group.name,
        shortLabel: group.name,
        share: group.score,
        count: `n=${group.count}`,
      })),
)

function fullPassRate(result: AnyResult): number | null | undefined {
  const pass = result.full_pass
  if (!pass) return null
  return 'pages_per_minute' in pass ? pass.pages_per_minute : 'decisions_per_second' in pass ? pass.decisions_per_second : null
}
function ocrTruncated(result: AnyResult): number | null | undefined {
  const pass = result.full_pass
  return pass && 'pages_truncated' in pass ? pass.pages_truncated : null
}
function calibrationError(result: AnyResult): number | null | undefined {
  const accuracy = result.full_pass?.accuracy
  return accuracy && 'expected_calibration_error' in accuracy ? accuracy.expected_calibration_error : null
}
function optional(value: number | null | undefined, format: (value: number) => string): string {
  return value === null || value === undefined ? 'N/A' : format(value)
}

function levelValue(result: AnyResult, column: LevelColumn, index: number): string {
  const series = (result.levels as unknown as Record<string, (number | null)[] | undefined>)[column.series]
  return optional(series?.[index], column.format)
}
</script>
