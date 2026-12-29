<template>
  <div class="space-y-2">
    <div v-if="showHeader" class="flex items-center justify-between text-sm text-muted-foreground">
      <div class="flex items-center gap-2">
        <span
          class="inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium"
          :class="statusPillClass"
          :data-testid="`console-log-status-${statusWord.replace(/\s+/g, '-')}`"
        >
          {{ title ? `${title}: ` : '' }}{{ statusWord }}
        </span>
        <a
          v-if="archiveHref"
          :href="archiveHref"
          download
          data-testid="console-log-archive-download"
          class="text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
          title="Download the archived console log (the complete run)"
        >
          Download full log
        </a>
      </div>
    </div>
    <!-- Why a finished stream has nothing to show: its live window is gone and
         the control plane holds no archive of it, in the control plane's own
         words. -->
    <p
      v-if="archiveMessage"
      data-testid="console-log-archive-message"
      class="text-xs text-muted-foreground"
    >{{ archiveMessage }}</p>
    <div class="relative rounded overflow-hidden" :class="heightClass">
      <XTerminal ref="terminalRef" />
      <div
        v-if="statusWord === 'waiting'"
        class="absolute inset-0 flex items-center justify-center bg-background/60 text-sm text-muted-foreground"
        data-testid="console-log-waiting"
      >
        Waiting for the operation's first line…
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import XTerminal from '@/components/XTerminal.vue'
import { useConsoleLogStream, type ConsoleLogChunkPayload } from '@/stores/liveStats'
import { consoleLogArchiveDownloadUrl, readConsoleLogArchive } from '@/utils/consoleLogCommands'
import { formatApiErrorWithReport } from '@/utils/error'

const props = withDefaults(
  defineProps<{
    /** The console log stream to watch, or null while the operation that
     * mints it has not started -- the panel then shows its waiting state. */
    consoleLogStreamId: string | null
    /** A label for the status pill when the panel stands alone. */
    title?: string
    /** The terminal's height class, in the page's own sizing vocabulary. */
    heightClass?: string
    /** Whether this stream's archive may be read and downloaded: a finished
     * stream whose live window has gone is then rendered from its archive.
     * Off for streams that are never archived (a followed output). */
    archived?: boolean
    showHeader?: boolean
  }>(),
  {
    title: '',
    heightClass: 'h-60',
    archived: false,
    showHeader: true,
  },
)

const { view, connected } = useConsoleLogStream(props.consoleLogStreamId)

const terminalRef = ref<InstanceType<typeof XTerminal> | null>(null)

// The highest sequence this panel has written into its terminal. Idempotent
// against the store's replays (a reconnect re-sends the window) and against
// the view's own bound (it drops the oldest chunks): a chunk already written
// is skipped by number, whatever the arrays did.
let writtenUpToSequence = 0
let hasWrittenAnything = false
let sawDisconnect = false

/** The outcome's operator word -- the contract's enum names never reach the
 * UI, and "was interrupted" is not "failed". */
function outcomeWord(outcome: string): string {
  if (outcome.endsWith('SUCCEEDED')) return 'succeeded'
  if (outcome.endsWith('FAILED')) return 'failed'
  if (outcome.endsWith('INTERRUPTED')) return 'was interrupted'
  if (outcome.endsWith('STOPPED')) return 'stopped'
  return 'finished'
}

// A dim prefix naming the process a line came from, when the operation runs
// more than one: the chunk carries it as structured metadata, never inside
// the text, so the archive and the live view read alike.
const OUTPUT_SOURCE_PREFIX_STYLE = '\x1b[2m'
const ANSI_RESET = '\x1b[0m'

function withOutputSource(outputSource: string, line: string): string {
  if (!outputSource) return line
  return `${OUTPUT_SOURCE_PREFIX_STYLE}[${outputSource}]${ANSI_RESET} ${line}`
}

function noticeColorForOutcome(outcome: string): 'green' | 'yellow' | 'red' {
  if (outcome.endsWith('FAILED')) return 'red'
  if (outcome.endsWith('INTERRUPTED')) return 'yellow'
  return 'green'
}

function writeNewChunks(chunks: ConsoleLogChunkPayload[]): void {
  const terminal = terminalRef.value
  if (!terminal) return
  // Several chunks can arrive before Vue runs this watcher. Walk back to the
  // first unwritten one, then write that batch in order, even across gaps.
  let start = chunks.length
  while (start > 0 && chunks[start - 1].sequence > writtenUpToSequence) start--
  for (let index = start; index < chunks.length; index++) {
    const chunk = chunks[index]
    if (hasWrittenAnything && chunk.sequence > writtenUpToSequence + 1) {
      terminal.writeNotice(
        'some lines were not shown live; the archived console log has the complete output',
        'yellow',
      )
    }
    if (chunk.omitted_line_count > 0) {
      terminal.writeNotice(
        `${chunk.omitted_line_count} lines were not shown live; the archived console log has the complete output`,
        'yellow',
      )
    }
    for (const line of chunk.lines) {
      terminal.writeLine(withOutputSource(chunk.output_source, line))
    }
    hasWrittenAnything = true
    writtenUpToSequence = chunk.sequence
    if (chunk.stream_finished) {
      // Structured metadata, not text smuggled through the log: the terminal
      // chunk carries the outcome, and the marker is rendered from it.
      terminal.writeNotice(
        `--- finished: ${outcomeWord(chunk.stream_finished)} ---`,
        noticeColorForOutcome(chunk.stream_finished),
      )
    }
  }
}

// New chunks land in the view behind the store's lastSequence; write them as
// they arrive, gaps and all.
watch(
  () => view.value?.lastSequence,
  () => {
    if (view.value) writeNewChunks(view.value.chunks)
  },
)

// A frozen pane and a working one must not look alike: the connection's own
// transitions print banners, once the operator has something to lose.
watch(connected, (isConnected) => {
  const terminal = terminalRef.value
  if (!terminal || !hasWrittenAnything) return
  if (!isConnected) {
    terminal.writeNotice(
      'the connection to the control plane was lost; reconnecting…',
      'yellow',
    )
    sawDisconnect = true
  } else if (sawDisconnect) {
    terminal.writeNotice(
      'reconnected; the console log resumes where it stopped',
      'green',
    )
    sawDisconnect = false
  }
})

// A panel that mounts after the replay already landed writes the whole run
// from the view; the terminal mounts with the panel, so its write surface is
// ready by the time this hook runs.
onMounted(() => {
  if (view.value) writeNewChunks(view.value.chunks)
})

const statusWord = computed<string>(() => {
  const state = view.value?.state
  if (state?.outcome) return outcomeWord(state.outcome)
  // A live viewer learns the outcome from the terminal chunk itself -- the
  // registry's state event travels on subscribe and on archive updates, not
  // on the finish -- so the last chunk's outcome is the status when the state
  // has not said one yet.
  if (!view.value?.lastSequence) return 'waiting'
  const outcome = view.value.chunks.at(-1)?.stream_finished
  return outcome ? outcomeWord(outcome) : 'running'
})

const statusPillClass = computed<string>(() => {
  switch (statusWord.value) {
    case 'succeeded':
      return 'bg-green-500/15 text-green-500'
    case 'failed':
      return 'bg-destructive/15 text-destructive'
    case 'was interrupted':
      return 'bg-yellow-500/15 text-yellow-500'
    case 'running':
      return 'bg-blue-500/15 text-blue-400'
    default:
      return 'bg-muted text-muted-foreground'
  }
})

const archiveHref = computed<string | null>(() => {
  if (!props.archived || !props.consoleLogStreamId || !view.value?.state?.archive_object_key) return null
  return consoleLogArchiveDownloadUrl(props.consoleLogStreamId)
})

// A finished, archived stream is rendered from its archive: the archive is
// the whole run, while the live window is bounded and evaporates minutes
// after the finish. The registry state arrives before the replay, so the
// decision is made from the state alone, and the replayed chunks up to the
// final sequence are then skipped by number -- no race between the two. A
// viewer who already watched the stream live keeps what it saw; the download
// link offers the whole run either way.
const archiveProblem = ref<string | null>(null)
let archiveRequested = false

const archiveMessage = computed<string | null>(() => {
  if (archiveProblem.value) return archiveProblem.value
  const state = view.value?.state
  if (!props.archived || !state?.exists || state.outcome === null) return null
  if (state.archive_object_key || (view.value?.lastSequence ?? 0) > 0) return null
  return state.archive_unavailable_reason
    ? `The archived console log is not available: ${state.archive_unavailable_reason}`
    : 'The live console log has expired and its archive has not arrived from the inference node yet.'
})

async function renderFromArchive(): Promise<void> {
  const state = view.value?.state
  const terminal = terminalRef.value
  if (!props.archived || !props.consoleLogStreamId || !state || !terminal) return
  if (!state.exists || state.outcome === null || !state.archive_object_key) return
  if (hasWrittenAnything || archiveRequested) return
  archiveRequested = true
  // Claimed before the read: replayed chunks arriving meanwhile are the same
  // run the archive holds, and must not be written ahead of it.
  const finalSequence = state.final_sequence ?? Number.MAX_SAFE_INTEGER
  writtenUpToSequence = Math.max(writtenUpToSequence, finalSequence)
  hasWrittenAnything = true
  try {
    const archive = await readConsoleLogArchive(props.consoleLogStreamId)
    for (const line of archive.text.split('\n')) {
      terminal.writeLine(line)
    }
    terminal.writeNotice(
      `--- finished: ${outcomeWord(state.outcome)} (from the archived console log) ---`,
      noticeColorForOutcome(state.outcome),
    )
  } catch (err: unknown) {
    archiveProblem.value = `The archived console log could not be read: ${formatApiErrorWithReport(err, 'the control plane gave no reason')}`
  }
}

watch(
  () => view.value?.state,
  () => { void renderFromArchive() },
)
onMounted(() => { void renderFromArchive() })
</script>
