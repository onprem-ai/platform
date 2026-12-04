<template>
  <!-- A suite whose files are still being read, or could not be read: its section with
       a spinner, or the reason. -->
  <section
    v-for="pending in pendingSuites"
    :key="`pending-${pending.suite}`"
    class="rounded-md border bg-card p-4"
    :aria-labelledby="`agentic-${pending.suite}-title`"
    :data-testid="`agentic-benchmarks-${pending.suite}`"
  >
    <div class="mb-3 flex flex-wrap items-start gap-2">
      <h2 :id="`agentic-${pending.suite}-title`" class="min-w-0 text-sm font-medium">
        Agentic benchmarks: {{ pending.suite }}
      </h2>
      <Button
        variant="outline"
        size="sm"
        class="ml-auto h-7 text-xs"
        disabled
        :title="pending.failure === null ? 'The benchmark files are being read' : 'The benchmark files could not be read'"
        :data-testid="`agentic-${pending.suite}-details`"
      >
        Details
      </Button>
    </div>
    <div v-if="pending.failure === null" class="flex justify-center py-6">
      <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" :data-testid="`agentic-${pending.suite}-loading`" />
    </div>
    <ApiFailureMessage
      v-else
      :failure="pending.failure"
      class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
      :data-testid="`agentic-${pending.suite}-error`"
    />
  </section>
  <!-- The profile's agentic benchmarks: how many tasks of each benchmark it solved with
       the files and tools each task gives, and what a solved task cost. One block per
       suite (coding, office), with the newest result of each of its benchmarks, which
       may come from different runs (files) of the suite. -->
  <section
    v-for="block in blocks"
    :key="block.suite"
    class="rounded-md border bg-card p-4"
    :aria-labelledby="`agentic-${block.suite}-title`"
    :data-testid="`agentic-benchmarks-${block.suite}`"
  >
    <div class="mb-3 flex flex-wrap items-start gap-2">
      <div class="min-w-0">
        <h2 :id="`agentic-${block.suite}-title`" class="text-sm font-medium">
          Agentic benchmarks: {{ block.suite }}
        </h2>
        <p class="text-xs text-muted-foreground" :data-testid="`agentic-${block.suite}-subject`">
          {{ block.subjectText }}
        </p>
      </div>
      <div class="ml-auto flex items-center gap-2">
        <Button
          variant="outline"
          size="sm"
          class="h-7 text-xs"
          :data-testid="`agentic-${block.suite}-details`"
          @click="detailsSuite = block.suite"
        >
          Details
        </Button>
      </div>
    </div>

    <!-- Compact: one line per benchmark, with what a solved task cost. -->
    <ul class="space-y-2 text-xs" :data-testid="`agentic-${block.suite}-results`">
        <li
          v-for="result in block.lines"
          :key="result.benchmark"
          class="flex flex-wrap items-baseline gap-x-3 gap-y-0.5"
          :data-testid="`agentic-result-${result.name}`"
        >
          <span class="min-w-[13rem] font-medium" :title="result.benchmark">{{ result.displayName }}</span>
          <span class="text-sm font-semibold tabular-nums">{{ percent(result.passRate) }}</span>
          <span class="tabular-nums text-muted-foreground">{{ result.passedText }}</span>
          <span class="tabular-nums" :title="'Input and output tokens of all tasks, divided by the passed tasks'">
            {{ formatTokenCount(result.inputPerPassed) }} in · {{ formatTokenCount(result.outputPerPassed) }} out per solved task
          </span>
          <span class="tabular-nums" :title="'Agent time of all tasks, divided by the passed tasks'">
            {{ seconds(result.secondsPerPassed) }} per solved task
          </span>
          <InfoHint
            v-if="result.deviation !== null"
            tone="alert"
            :text="result.deviation"
            :data-testid="`agentic-result-${result.name}-deviation`"
          />
          <!-- When the section takes results from more than one run: the run of this one. -->
          <span v-if="result.runText !== null" class="tabular-nums text-muted-foreground" :data-testid="`agentic-result-${result.name}-run`">
            {{ result.runText }}
          </span>
          <!-- A result with attempts that have no line, at the human's explicit request. -->
          <span v-if="result.incomplete !== null" class="tabular-nums text-destructive" :data-testid="`agentic-result-${result.name}-incomplete`">
            {{ result.incomplete }}
          </span>
          <!-- A benchmark with too few groups for a radar shows them here as numbers. -->
          <span v-if="result.inlineGroups !== null" class="tabular-nums text-muted-foreground" :data-testid="`agentic-result-${result.name}-groups`">
            {{ result.inlineGroups }}
          </span>
        </li>
      </ul>

    <!-- What the checker finds in the shown results' files, from the same response as the
         figures; drawn only when it finds something, at the human's explicit request. -->
    <ul v-if="block.problems.length > 0" class="mt-3 space-y-1 text-xs" :data-testid="`agentic-${block.suite}-problems`">
      <li v-for="problem in block.problems" :key="problem.message" class="flex items-start gap-1.5">
        <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0 text-destructive" aria-hidden="true" />
        <span><span class="font-mono text-muted-foreground">{{ problem.rule_id }}</span> {{ problem.message }}. {{ problem.next_step }}.</span>
      </li>
    </ul>

    <!-- One radar per benchmark, the pass rate by its groups (Terminal-Bench by its five
         groups of categories, Aider Polyglot by language), each axis with its n. A
         benchmark with fewer than three groups has no radar (SWE-bench Verified Mini, two
         repositories): a conditional element, at the explicit request of the human
         directing the UI (CLAUDE.md, "no conditional UI elements"). -->
    <div class="mt-4 grid gap-4 md:grid-cols-2" :data-testid="`agentic-${block.suite}-radars`">
      <figure v-for="radar in block.radars" :key="radar.benchmark" class="m-0">
        <h3 class="mb-1 text-xs font-medium">
          {{ radar.displayName }}
          <span v-if="radar.tasksWithoutGroup > 0" class="font-normal text-muted-foreground" :data-testid="`agentic-radar-${radar.name}-without-group`">
            · {{ radar.tasksWithoutGroup }} {{ radar.tasksWithoutGroup === 1 ? 'task' : 'tasks' }} without a group
          </span>
        </h3>
        <BenchmarkRadar
          :axes="radar.axes"
          :caption="`Pass rate of ${radar.displayName} by group`"
          group-header="Group"
          count-header="Passed of tasks"
          share-header="Pass rate"
          :test-id="`agentic-radar-${radar.name}`"
        />
      </figure>
    </div>
  </section>

  <!-- Depth one step away: the outcomes, the efficiency, the settings and every task. -->
  <Dialog :open="detailsBlock !== null" @update:open="(open: boolean) => { if (!open) detailsSuite = null }">
    <DialogContent v-if="detailsBlock !== null" class="max-h-[calc(100vh-4rem)] max-w-5xl overflow-y-auto">
      <div class="flex min-w-0 flex-col gap-4" data-testid="agentic-details">
      <DialogHeader>
        <DialogTitle>Agentic benchmarks: {{ detailsBlock.suite }}</DialogTitle>
        <DialogDescription>
          {{ detailsBlock.routingModelId }} · {{ detailsBlock.subjectText }}
        </DialogDescription>
      </DialogHeader>

      <!-- The run facts follow the benchmark selected below: in a section that takes its
           results from several runs, each benchmark ran with its own run's settings. -->
      <p v-if="detailsRun !== null && detailsBlock.runs.length > 1" class="text-xs font-medium" data-testid="agentic-details-run">
        Run of {{ filterBenchmark }}: measured on {{ formatMeasuredOn(detailsRun.measured_on) }} · tokens from the {{ detailsRun.run.token_source }}
      </p>

      <dl v-if="detailsRun !== null" class="grid grid-cols-2 gap-x-4 gap-y-1 text-xs sm:grid-cols-4" data-testid="agentic-details-settings">
        <div><dt class="text-muted-foreground">Temperature</dt><dd>{{ value(detailsRun.run.settings.temperature) }}</dd></div>
        <div><dt class="text-muted-foreground">top_p</dt><dd>{{ value(detailsRun.run.settings.top_p) }}</dd></div>
        <div><dt class="text-muted-foreground">Reasoning effort</dt><dd>{{ value(detailsRun.run.settings.reasoning_effort) }}</dd></div>
      </dl>

      <!-- How many agents ran at once, as the file states it: the counts, no verdict. -->
      <dl v-if="detailsRun !== null" class="grid grid-cols-2 gap-x-4 gap-y-1 text-xs sm:grid-cols-4" data-testid="agentic-details-concurrency">
        <div><dt class="text-muted-foreground">Agents configured</dt><dd class="tabular-nums">{{ detailsRun.run.concurrency.agents_configured }}</dd></div>
        <div><dt class="text-muted-foreground">Agents of this run at once, at most</dt><dd class="tabular-nums">{{ detailsRun.figures.agents_observed_max }}</dd></div>
        <div><dt class="text-muted-foreground">Agents on the replica at once, at most</dt><dd class="tabular-nums">{{ detailsRun.run.concurrency.replica_agents_observed_max }}</dd></div>
        <div><dt class="text-muted-foreground">Replica request limit</dt><dd class="tabular-nums">{{ detailsRun.run.concurrency.replica_request_limit ?? 'None set by the engine' }}</dd></div>
      </dl>

      <div class="overflow-x-auto">
        <table class="w-full text-xs tabular-nums" data-testid="agentic-details-outcomes">
          <caption class="mb-1 text-left text-xs font-medium">Outcomes and cost per benchmark</caption>
          <thead>
            <tr class="border-b text-left text-muted-foreground">
              <th scope="col" class="py-1 pr-3 font-normal">Benchmark</th>
              <th v-for="outcome in AGENTIC_OUTCOMES" :key="outcome" scope="col" class="py-1 pr-3 font-normal">{{ outcomeLabel(outcome) }}</th>
              <th scope="col" class="py-1 pr-3 font-normal">Input / solved</th>
              <th scope="col" class="py-1 pr-3 font-normal">Output / solved</th>
              <th scope="col" class="py-1 pr-3 font-normal">Reasoning / solved</th>
              <th scope="col" class="py-1 pr-3 font-normal">Calls / task</th>
              <th scope="col" class="py-1 pr-3 font-normal">Agent time / solved</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="result in detailsBlock.entries.map((entry) => entry.figures)" :key="result.benchmark" class="border-b last:border-0">
              <th scope="row" class="py-1 pr-3 text-left font-medium">{{ result.benchmark }}</th>
              <td v-for="outcome in AGENTIC_OUTCOMES" :key="outcome" class="py-1 pr-3">{{ result.outcomes[outcome] }}</td>
              <td class="py-1 pr-3">{{ measure(result.efficiency.input_tokens, 'total_per_passed', result.task_lines, formatTokenCount) }}</td>
              <td class="py-1 pr-3">{{ measure(result.efficiency.output_tokens, 'total_per_passed', result.task_lines, formatTokenCount) }}</td>
              <td class="py-1 pr-3">{{ measure(result.efficiency.reasoning_tokens, 'total_per_passed', result.task_lines, formatTokenCount) }}</td>
              <td class="py-1 pr-3">{{ measure(result.efficiency.model_calls, 'per_task', result.task_lines, (value) => smartRound(value, 100)) }}</td>
              <td class="py-1 pr-3">{{ measure(result.efficiency.agent_seconds, 'total_per_passed', result.task_lines, seconds) }}</td>
            </tr>
          </tbody>
        </table>
      </div>

      <div class="flex flex-wrap items-center gap-2 text-xs">
        <span id="agentic-filter-benchmark-label" class="text-muted-foreground">Benchmark</span>
        <Select v-model="filterBenchmark">
          <SelectTrigger class="h-7 w-auto min-w-[10rem] text-xs" aria-labelledby="agentic-filter-benchmark-label" data-testid="agentic-filter-benchmark">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem v-for="entry in detailsBlock.entries" :key="entry.result.benchmark" :value="entry.result.benchmark" class="text-xs">{{ entry.result.benchmark }}</SelectItem>
          </SelectContent>
        </Select>
        <span id="agentic-filter-outcome-label" class="text-muted-foreground">Outcome</span>
        <Select v-model="filterOutcome">
          <SelectTrigger class="h-7 w-auto min-w-[8rem] text-xs" aria-labelledby="agentic-filter-outcome-label" data-testid="agentic-filter-outcome">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all" class="text-xs">Every outcome</SelectItem>
            <SelectItem v-for="outcome in AGENTIC_OUTCOMES" :key="outcome" :value="outcome" class="text-xs">{{ outcomeLabel(outcome) }}</SelectItem>
          </SelectContent>
        </Select>
        <span id="agentic-filter-group-label" class="text-muted-foreground">Task group</span>
        <Select v-model="filterGroup" :disabled="filterGroups.length === 0">
          <SelectTrigger
            class="h-7 w-auto min-w-[8rem] text-xs"
            aria-labelledby="agentic-filter-group-label"
            :title="filterGroups.length === 0 ? 'The tasks of this benchmark carry no group' : undefined"
            data-testid="agentic-filter-group"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all" class="text-xs">Every group</SelectItem>
            <SelectItem v-for="group in filterGroups" :key="group" :value="group" class="text-xs">{{ group }}</SelectItem>
          </SelectContent>
        </Select>
        <span class="ml-auto text-muted-foreground" data-testid="agentic-task-count">{{ filteredTasks.length }} tasks</span>
      </div>

      <!-- The selected benchmark's groups: the radar's groups with the task groups of the
           file each takes (Terminal-Bench's categories), or the file's task groups. -->
      <div class="overflow-x-auto">
        <table class="w-full text-xs tabular-nums" data-testid="agentic-details-groups">
          <caption class="mb-1 text-left text-xs font-medium">Pass rate by group</caption>
          <thead>
            <tr class="border-b text-left text-muted-foreground">
              <th scope="col" class="py-1 pr-3 font-normal">Group</th>
              <th scope="col" class="py-1 pr-3 font-normal">Passed of tasks</th>
              <th scope="col" class="py-1 pr-3 font-normal">Pass rate</th>
              <th scope="col" class="py-1 pr-3 font-normal">Task groups of the file</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="group in groupRows" :key="group.group" class="border-b last:border-0">
              <th scope="row" class="py-1 pr-3 text-left font-normal">{{ group.group }}</th>
              <td class="py-1 pr-3">{{ group.passed }}/{{ group.tasks_total }}</td>
              <td class="py-1 pr-3">{{ percent(group.pass_rate) }}</td>
              <td class="py-1 pr-3 text-muted-foreground">{{ group.taskGroupsText }}</td>
            </tr>
            <tr v-if="groupRows.length === 0"><td colspan="4" class="py-1 text-muted-foreground">N/A: the tasks of this benchmark carry no group.</td></tr>
          </tbody>
        </table>
      </div>

      <div class="overflow-x-auto">
        <table class="w-full text-xs tabular-nums" data-testid="agentic-details-tasks">
          <caption class="sr-only">Every task of the selected benchmark</caption>
          <thead>
            <tr class="border-b text-left text-muted-foreground">
              <th scope="col" class="py-1 pr-3 font-normal">Task</th>
              <th scope="col" class="py-1 pr-3 font-normal">Group</th>
              <th scope="col" class="py-1 pr-3 font-normal">Outcome</th>
              <th scope="col" class="py-1 pr-3 font-normal">Agent time</th>
              <th scope="col" class="py-1 pr-3 font-normal">Calls</th>
              <th scope="col" class="py-1 pr-3 font-normal">Input</th>
              <th scope="col" class="py-1 pr-3 font-normal">Output</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="task in filteredTasks" :key="`${task.task}-${task.attempt}`" class="border-b last:border-0">
              <th scope="row" class="py-1 pr-3 text-left font-mono font-normal">{{ task.task }}</th>
              <td class="py-1 pr-3">{{ task.group ?? 'N/A' }}</td>
              <td class="py-1 pr-3">
                <span class="inline-flex items-center gap-1">
                  <CircleCheck v-if="task.outcome === 'passed'" class="h-3.5 w-3.5 text-primary" aria-hidden="true" />
                  <CircleX v-else class="h-3.5 w-3.5 text-muted-foreground" aria-hidden="true" />
                  {{ outcomeLabel(task.outcome) }}
                </span>
              </td>
              <td class="py-1 pr-3">{{ seconds(task.agent_seconds) }}</td>
              <td class="py-1 pr-3">{{ task.model_calls ?? 'N/A' }}</td>
              <td class="py-1 pr-3">{{ formatTokenCount(task.input_tokens) }}</td>
              <td class="py-1 pr-3">{{ formatTokenCount(task.output_tokens) }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { AlertTriangle, CircleCheck, CircleX, Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import BenchmarkRadar, { type RadarAxis } from '@/components/BenchmarkRadar.vue'
import type { DeployProfileBenchmarkFiles } from '@/composables/useDeployProfileBenchmarkFiles'
import type { ApiFailure } from '@/utils/error'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { formatTokenCount, smartRound } from '@/utils/formatTokenCount'
import {
  AGENTIC_OUTCOMES,
  formatMeasuredOn,
  type AgenticBenchmarkResult,
  type AgenticMeasureFigures,
  type AgenticOutcome,
  type AgenticResultFigures,
  type AgenticTaskGroupFigures,
  type DeployProfileAgenticBenchmark,
  type ShownAgenticResult,
} from '@/utils/deployProfileOverview'

const props = defineProps<{
  /** The results the page shows for each suite, by suite: the newest of each benchmark,
   * each with the file that holds it (the profile record's
   * `shown_agentic_results_by_suite`). */
  shownResultsBySuite: Record<string, ShownAgenticResult[]>
  /** The page's benchmark files: each file a suite shows is read in full once. */
  benchmarkFiles: DeployProfileBenchmarkFiles
}>()

// Every file a suite shows a result of, read in full: one request per file.
watch(
  [() => props.shownResultsBySuite, () => props.benchmarkFiles.cacheGeneration.value],
  ([bySuite]) => {
    for (const path of new Set(Object.values(bySuite).flat().map((shown) => shown.path))) {
      props.benchmarkFiles.request('agentic', path)
    }
  },
  { immediate: true },
)

/** The suites whose files have not all answered: still loading, or failed with the
 * first failure's reason. */
const pendingSuites = computed(() =>
  Object.entries(props.shownResultsBySuite)
    .map(([suite, shown]) => {
      const states = shown.map((entry) => props.benchmarkFiles.stateOf('agentic', entry.path))
      const failed = states.find((state) => state.state === 'failed')
      if (failed !== undefined && failed.state === 'failed') return { suite, failure: failed.failure as ApiFailure | null }
      if (states.some((state) => state.state === 'loading')) return { suite, failure: null as ApiFailure | null }
      return null
    })
    .filter((pending): pending is { suite: string; failure: ApiFailure | null } => pending !== null),
)

/** A shown result with its file (its run) and the figures the control plane computed. */
interface ShownEntry {
  file: DeployProfileAgenticBenchmark
  result: AgenticBenchmarkResult
  figures: AgenticResultFigures
}

function shownEntry(shown: ShownAgenticResult): ShownEntry | null {
  const file = props.benchmarkFiles.fileOf('agentic', shown.path)
  if (file === null) return null
  const index = file.results.findIndex((result) => result.benchmark === shown.benchmark)
  if (index < 0) return null
  return { file, result: file.results[index], figures: file.figures.results[index] }
}

/** What a run is, in a line: its GPUs, when it ran and where its tokens came from. */
function runText(file: DeployProfileAgenticBenchmark): string {
  return `measured on ${formatMeasuredOn(file.measured_on)} · tokens from the ${file.run.token_source}`
}

function gpuText(file: DeployProfileAgenticBenchmark): string {
  return `${file.subject.hardware.gpu.count} x ${file.subject.hardware.gpu.product}`
}

const blocks = computed(() =>
  Object.entries(props.shownResultsBySuite)
    .filter(([suite]) => !pendingSuites.value.some((pending) => pending.suite === suite))
    .map(([suite, shown]) => {
      const entries = shown.map(shownEntry).filter((entry): entry is ShownEntry => entry !== null)
      if (entries.length === 0) return null
      // The runs the results come from, newest first, as the control plane orders them.
      const runs = [...new Map(entries.map((entry) => [entry.file.path, entry.file])).values()]
      const gpus = [...new Set(runs.map(gpuText))].join(', ')
      return {
        suite,
        entries,
        runs,
        routingModelId: runs[0].model.routing_model_id,
        subjectText:
          runs.length === 1
            ? `${gpus} · ${runText(runs[0])}`
            : `${gpus} · newest result of each benchmark, from ${runs.length} runs (${runs.map((run) => formatMeasuredOn(run.measured_on)).join(', ')})`,
        // Each file's checker problems, for the results shown from it.
        problems: runs.flatMap((run) =>
          run.figures.problems.filter((problem) =>
            entries.some((entry) => entry.file === run && entry.result.benchmark === problem.benchmark),
          ),
        ),
        radars: entries
          .map((entry) => entry.figures)
          .filter((figures) => figures.radar_axes.length > 0)
          .map((figures) => ({
            benchmark: figures.benchmark,
            name: figures.benchmark.split('/')[0],
            displayName: figures.display_name,
            axes: figures.radar_axes.map(radarAxis),
            tasksWithoutGroup: figures.tasks_without_group,
          })),
        lines: entries.map(({ file, result, figures }) => {
          const name = result.benchmark.split('/')[0]
          return {
            runText: runs.length > 1 ? runText(file) : null,
            benchmark: result.benchmark,
            name,
            displayName: figures.display_name,
            passRate: figures.pass_rate,
            passedText:
              figures.attempts_per_task === 1
                ? `${figures.passed} / ${figures.tasks_total} passed`
                : `${figures.passed} passed of ${figures.tasks_total} tasks x ${figures.attempts_per_task} attempts`,
            inputPerPassed: figures.efficiency.input_tokens.total_per_passed,
            outputPerPassed: figures.efficiency.output_tokens.total_per_passed,
            secondsPerPassed: figures.efficiency.agent_seconds.total_per_passed,
            incomplete:
              figures.attempts_without_line > 0
                ? `incomplete (${figures.task_lines_expected - figures.attempts_without_line} of ${figures.task_lines_expected} task lines)`
                : null,
            inlineGroups:
              figures.radar_axes.length === 0 && figures.groups.length > 0
                ? figures.groups.map((group) => `${group.group} ${group.passed}/${group.tasks_total}`).join(' · ')
                : null,
            deviation:
              result.settings_deviation == null
                ? null
                : `This benchmark's requests did not use the run's settings: ${result.settings_deviation.reason}. ` +
                  `They sent temperature ${sent(result.settings_deviation.temperature)}, ` +
                  `top_p ${sent(result.settings_deviation.top_p)}, ` +
                  `reasoning effort ${sent(result.settings_deviation.reasoning_effort)}. ` +
                  'It does not compare with results that used the run settings.',
          }
        }),
      }
    })
    .filter((block): block is NonNullable<typeof block> => block !== null),
)

/** A radar axis from the control plane's figures; the label carries the count. */
function radarAxis(axis: AgenticTaskGroupFigures): RadarAxis {
  return {
    key: axis.group,
    label: axis.label,
    shortLabel: axis.group,
    share: axis.pass_rate,
    count: `${axis.passed}/${axis.tasks_total}`,
  }
}

/** A sent value, or what null means in a settings deviation: not sent, so the engine's
 * default applied. */
function sent(entry: number | string | null | undefined): string {
  return entry === null || entry === undefined ? "not sent (the engine's default applied)" : String(entry)
}

function percent(share: number): string {
  return `${Math.round(share * 100)} %`
}

function seconds(value: number | null): string {
  if (value === null) return 'N/A'
  return value >= 60 ? `${smartRound(value / 60, 100)} min` : `${Math.round(value)} s`
}

function value(entry: number | string | null | undefined): string {
  return entry === null || entry === undefined ? 'not sent' : String(entry)
}

/** A measurement of the task lines as the table writes it: "not reported" where no line
 * has it, and how many lines it covers where some lack it ("2.1K (38 of 40)"). */
function measure(
  figures: AgenticMeasureFigures,
  field: 'per_task' | 'total_per_passed',
  taskLines: number,
  format: (value: number) => string,
): string {
  if (figures.tasks_counted === 0) return 'not reported'
  const value = figures[field]
  if (value === null) return 'N/A'
  const shown = format(value)
  return figures.tasks_counted < taskLines ? `${shown} (${figures.tasks_counted} of ${taskLines})` : shown
}

function outcomeLabel(outcome: AgenticOutcome): string {
  return outcome.replaceAll('_', ' ')
}

const detailsSuite = ref<string | null>(null)
const detailsBlock = computed(() => blocks.value.find((block) => block.suite === detailsSuite.value) ?? null)
const filterBenchmark = ref<string>('')
const filterOutcome = ref<string>('all')
const filterGroup = ref<string>('all')

watch(detailsBlock, (block) => {
  filterBenchmark.value = block?.entries[0]?.result.benchmark ?? ''
  filterOutcome.value = 'all'
  filterGroup.value = 'all'
})
watch(filterBenchmark, () => {
  filterGroup.value = 'all'
})

const selectedEntry = computed(
  () => detailsBlock.value?.entries.find((entry) => entry.result.benchmark === filterBenchmark.value) ?? null,
)
/** The run (file) of the selected benchmark: its settings and concurrency. */
const detailsRun = computed(() => selectedEntry.value?.file ?? null)
const selectedResult = computed(() => selectedEntry.value?.result ?? null)
const filterGroups = computed(() =>
  [...new Set((selectedResult.value?.tasks ?? []).map((task) => task.group).filter((group): group is string => !!group))].sort((left, right) => left.localeCompare(right)),
)
const selectedFigures = computed(() => selectedEntry.value?.figures ?? null)
/** The selected benchmark's groups as the dialog lists them: its radar's groups, or its
 * task groups when it has no radar; each with the file's task groups it takes. */
const groupRows = computed(() => {
  const figures = selectedFigures.value
  if (figures === null) return []
  const byName = new Map(figures.groups.map((group) => [group.group, group]))
  const rows = figures.radar_axes.length > 0 ? figures.radar_axes : figures.groups
  return rows.map((row) => ({
    ...row,
    taskGroupsText: row.task_groups
      .map((name) => {
        const group = byName.get(name)
        return group === undefined ? name : `${name} ${group.passed}/${group.tasks_total}`
      })
      .join(', '),
  }))
})
const filteredTasks = computed(() =>
  (selectedResult.value?.tasks ?? []).filter(
    (task) =>
      (filterOutcome.value === 'all' || task.outcome === filterOutcome.value) &&
      (filterGroup.value === 'all' || task.group === filterGroup.value),
  ),
)
</script>
