<template>
  <div class="relative overflow-hidden rounded-md border px-3 py-2 text-xs font-mono"
    :class="borderClass"
  >
    <div
      class="flex items-center gap-2 cursor-pointer select-none"
      @click="expanded = !expanded"
    >
      <component :is="statusIcon" class="h-3.5 w-3.5" :class="statusColor" />
      <span class="text-muted-foreground">{{ toolName }}</span>
      <!-- A wait counts down from its start: the agent is waiting, not stuck. -->
      <span
        v-if="waitText"
        role="timer"
        aria-live="off"
        class="truncate font-sans text-muted-foreground"
        data-testid="agent-wait-countdown"
      >{{ waitText }}</span>
      <ChevronDown
        class="h-3 w-3 ml-auto text-muted-foreground transition-transform"
        :class="{ 'rotate-180': expanded }"
      />
    </div>
    <div v-if="expanded" class="mt-2 space-y-1 text-muted-foreground">
      <div v-if="input">
        <span class="opacity-60">input:</span>
        <pre class="whitespace-pre-wrap break-all mt-0.5">{{ formatData(input) }}</pre>
      </div>
      <div v-if="output">
        <span class="opacity-60">output:</span>
        <pre class="whitespace-pre-wrap break-all mt-0.5">{{ output }}</pre>
      </div>
    </div>
    <!-- A running wait's progress along the card's bottom edge: it fills over the
         wait and stays full until the agent's next step arrives. -->
    <div
      v-if="waitProgress !== null"
      class="absolute inset-x-0 bottom-0 h-0.5 bg-primary/15"
      role="progressbar"
      aria-label="Wait progress"
      :aria-valuenow="Math.round(waitProgress * 100)"
      aria-valuemin="0"
      aria-valuemax="100"
      data-testid="agent-wait-progress"
    >
      <div
        class="h-full bg-primary transition-[width] duration-1000 ease-linear"
        :style="{ width: `${waitProgress * 100}%` }"
      />
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onBeforeUnmount, watch } from 'vue'
import { Loader2, Check, AlertCircle, ChevronDown } from 'lucide-vue-next'

const props = defineProps<{
  toolName: string
  input?: unknown
  output?: string
  loading?: boolean
  success?: boolean
  /** When the call began (ISO 8601): a wait counts down from it. */
  startedAt?: string
}>()

const expanded = ref(false)

/** The agent's wait tool: it pauses the run between checks of a long task. */
const WAIT_TOOL_NAME = 'wait_seconds'

const waitInput = computed(() => {
  if (props.toolName !== WAIT_TOOL_NAME || !props.startedAt || props.output || !props.loading) return null
  const input = props.input as { seconds?: unknown } | undefined
  const seconds = Number(input?.seconds)
  const started = Date.parse(props.startedAt)
  if (!Number.isFinite(seconds) || seconds <= 0 || Number.isNaN(started)) return null
  return { seconds, endsAt: started + seconds * 1000 }
})

const now = ref(Date.now())
let ticker: ReturnType<typeof setInterval> | null = null

function stopTicker() {
  if (ticker !== null) {
    clearInterval(ticker)
    ticker = null
  }
}

watch(waitInput, (wait) => {
  stopTicker()
  if (wait === null) return
  now.value = Date.now()
  ticker = setInterval(() => {
    now.value = Date.now()
    if (now.value >= wait.endsAt) stopTicker()
  }, 1000)
}, { immediate: true })

onBeforeUnmount(stopTicker)

function clock(totalSeconds: number): string {
  const seconds = Math.max(0, Math.ceil(totalSeconds))
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`
}

/** "5:00, countdown: 4:32" while a wait runs; "Checking again" once its time is up and
 * the agent's next step has not arrived. Nothing for any other call. */
const waitText = computed(() => {
  const wait = waitInput.value
  if (wait === null) return ''
  const remaining = (wait.endsAt - now.value) / 1000
  if (remaining <= 0) return 'Checking again'
  return `${clock(wait.seconds)}, countdown: ${clock(remaining)}`
})

/** The share of a running wait that passed, from 0 to 1 (1 once its time is up); null
 * for every other call. */
const waitProgress = computed<number | null>(() => {
  const wait = waitInput.value
  if (wait === null) return null
  const remaining = wait.endsAt - now.value
  return Math.min(1, Math.max(0, 1 - remaining / (wait.seconds * 1000)))
})

const statusIcon = computed(() => {
  if (props.loading) return Loader2
  if (props.success === false) return AlertCircle
  return Check
})

const statusColor = computed(() => {
  if (props.loading) return 'animate-spin text-blue-500'
  if (props.success === false) return 'text-destructive'
  return 'text-green-500'
})

const borderClass = computed(() => {
  if (props.success === false) return 'border-destructive/50 bg-destructive/5'
  return 'border-border/50 bg-muted/30'
})

function formatData(data: unknown): string {
  if (typeof data === 'string') return data
  try {
    return JSON.stringify(data, null, 2)
  } catch {
    return String(data)
  }
}
</script>
