<template>
  <div class="flex flex-col h-full">
    <!-- Messages area -->
    <!-- @container makes cqw units below resolve against the chat area width -->
    <div
      ref="messagesContainer"
      class="agent-messages-scroll @container flex-1 overflow-y-auto space-y-4 pb-4 pr-3 pt-10"
      :style="{ overflowAnchor: followOutput ? 'none' : 'auto' }"
      @scroll="onMessagesScroll"
      @wheel.passive="onMessagesWheel"
      @touchstart.passive="onMessagesTouchStart"
      @touchmove.passive="onMessagesTouchMove"
      @keydown="onMessagesKeydown"
    >
      <div v-if="loadingHistory" class="flex items-center justify-center h-full text-muted-foreground">
        <Loader2 data-testid="agent-history-loading" class="h-5 w-5 animate-spin" />
      </div>

      <div v-else-if="messages.length === 0" class="flex items-center justify-center h-full text-muted-foreground">
        <div class="text-center">
          <Bot class="h-10 w-10 mx-auto mb-3 opacity-30" />
          <p class="text-sm">Start a conversation with the agent.</p>
        </div>
      </div>

      <div
        v-for="(msg, idx) in messages"
        :key="idx"
        class="flex gap-3"
        :class="msg.role === 'user' ? 'justify-end' : 'justify-start'"
      >
        <div
          class="max-w-[80%] rounded-lg px-4 py-2.5 text-sm"
          :class="msg.role === 'user'
            ? 'bg-primary text-primary-foreground'
            : 'bg-muted'"
        >
          <!-- User message: plain text -->
          <div v-if="msg.role === 'user'" class="whitespace-pre-wrap break-words">{{ msg.content }}</div>

          <!-- Assistant message: interleaved segments -->
          <template v-else>
            <template v-for="(seg, si) in msg.segments" :key="si">
              <AgentToolCard
                v-if="seg.type === 'tool'"
                :tool-name="seg.name"
                :input="seg.input"
                :output="seg.output"
                :loading="seg.loading"
                :success="seg.success"
                :started-at="seg.startedAt"
                class="my-2"
              />
              <!-- 70cqw = 70% of the chat area (the @container above), independent
                   of how wide the bubble's text content happens to be. max-w-full
                   keeps it inside the bubble's max-w-[80%] on narrow screens. -->
              <!-- A fixed width (70% of the chat area, like a chart), so the bubble does
                   not change width while lines stream in or when the box collapses. -->
              <AgentThinkingBox
                v-else-if="seg.type === 'thinking'"
                :content="seg.content"
                :active="seg.active"
                :started-at="seg.startedAt"
                :ended-at="seg.endedAt"
                class="my-2 w-[70cqw] max-w-full"
              />
              <AgentChartCard
                v-else-if="seg.type === 'chart'"
                :spec="seg.spec"
                class="my-2 w-[70cqw] max-w-full"
              />
              <div
                v-else-if="seg.type === 'text' && seg.content"
                class="agent-markdown prose prose-sm dark:prose-invert max-w-none break-words"
                v-html="renderedSegments[`${idx}-${si}`] || ''"
              />
              <!-- A model call that failed with a retryable error and was made again. -->
              <div
                v-else-if="seg.type === 'retry'"
                class="my-1 text-xs text-muted-foreground"
                data-testid="agent-model-call-retried"
              >
                The model did not answer ({{ seg.reason }}); trying again, attempt {{ seg.attempt }} of {{ seg.maximumAttempts }}.
              </div>
              <!-- A compaction: the agent reads a summary instead of earlier answers and
                   tool results from here on. Every message stays on the page. -->
              <div
                v-else-if="seg.type === 'compaction'"
                class="my-2 text-xs text-muted-foreground"
                data-testid="agent-compaction"
              >
                <div v-if="seg.state === 'running'" class="flex items-center gap-2">
                  <Loader2 class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                  <span>Summarizing the earlier messages for the agent.</span>
                </div>
                <details v-else-if="seg.state === 'compacted'">
                  <summary class="cursor-pointer">
                    The agent reads a summary of the earlier answers and tool results from here on. Your messages and the newest steps stay word for word, and this page keeps every message.
                  </summary>
                  <div class="mt-2 whitespace-pre-wrap break-words" data-testid="agent-compaction-summary">{{ seg.summary }}</div>
                </details>
                <div v-else-if="seg.state === 'nothing-to-compact'">
                  Nothing to summarize: the agent reads every message of this conversation in full.
                </div>
                <ApiFailureMessage
                  v-else
                  :failure="{ message: seg.message, errorReportId: seg.errorReportId }"
                  class="text-destructive"
                  data-testid="agent-compaction-failed"
                />
              </div>
            </template>
            <!-- Streaming indicator -->
            <span v-if="msg.streaming && !msg.content" class="inline-block w-2 h-4 bg-foreground/50 animate-pulse" />
          </template>

          <div
            class="mt-1 text-[10px] leading-none opacity-60"
            :class="msg.role === 'user' ? 'text-right' : ''"
          >
            {{ messageTimestamp(msg.createdAt) }}
          </div>
        </div>
      </div>

      <!-- Error display: the control plane's sentence and, when it wrote one, the
           error report with a link that opens it. -->
      <div v-if="error" class="mx-2">
        <div class="rounded-lg border border-destructive/50 bg-destructive/10 px-4 py-3 text-sm text-destructive">
          <div class="font-medium mb-1">Error</div>
          <ApiFailureMessage :failure="error" data-testid="agent-error" class="text-xs" />
        </div>
      </div>
    </div>

    <!-- The run's state, always drawn: what the agent does now, or that it is idle. A
         waiting run reads as waiting, not as crashed. -->
    <div
      class="flex items-center gap-2 px-2 pb-2 text-xs text-muted-foreground"
      role="status"
      aria-live="polite"
      data-testid="agent-run-status"
    >
      <Loader2 v-if="streaming" class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
      <span class="truncate">{{ runStatus }}</span>
    </div>

    <!-- Composer -->
    <div class="border-t pt-4">
      <AgentComposer
        ref="composerRef"
        :streaming="streaming"
        :disabled-reason="routingModelId ? null : 'Choose a model at the top of the page first.'"
        @send="handleSend"
        @stop="handleStop"
      />
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, computed, nextTick, watch, onMounted, onUnmounted } from 'vue'
import { Bot, Loader2 } from 'lucide-vue-next'
import { format } from 'date-fns'
import { renderMarkdown } from '@/composables/useMarkdown'
import { useAgentThreads, type AgentThreadMessage } from '@/composables/useAgentThreads'
import { useLiveStatsStore, type DevopsAgentEvent } from '@/stores/liveStats'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import AgentComposer from './AgentComposer.vue'
import AgentToolCard from './AgentToolCard.vue'
import AgentThinkingBox from './AgentThinkingBox.vue'
import AgentChartCard from './AgentChartCard.vue'
import type { ChartSpec } from './AgentChartCard.vue'

interface TextSegment {
  type: 'text'
  content: string
}

interface ToolSegment {
  type: 'tool'
  name: string
  toolCallId: string | null
  input?: unknown
  output?: string
  loading?: boolean
  success?: boolean
  /** When the call began: the moment its tool_start arrived, or, read back, when the
   * step that asked for it was stored. */
  startedAt?: string
}

interface ChartSegment {
  type: 'chart'
  spec: ChartSpec
}

/** The model's thinking before an answer or a tool call, streamed live; not stored, so
 * a reopened thread has none. */
interface ThinkingSegment {
  type: 'thinking'
  content: string
  active: boolean
  startedAt: string
  endedAt?: string
}

/** A model call that failed with a retryable error and was made again; not stored. */
interface RetrySegment {
  type: 'retry'
  attempt: number
  maximumAttempts: number
  reason: string
}

/** A compaction of the conversation: running, or how it ended. A stored one (a
 * 'compaction_summary' message) is always 'compacted'. */
type CompactionSegment =
  | { type: 'compaction'; state: 'running' }
  | { type: 'compaction'; state: 'compacted'; summary: string }
  | { type: 'compaction'; state: 'nothing-to-compact' }
  | { type: 'compaction'; state: 'failed'; message: string; errorReportId: string | null }

type MessageSegment =
  | TextSegment
  | ToolSegment
  | ChartSegment
  | ThinkingSegment
  | RetrySegment
  | CompactionSegment

interface ChatMessage {
  role: 'user' | 'assistant'
  content: string
  // ISO timestamp: the stored time for history, the browser's clock for a live message
  // (replaced by the stored time when the thread is opened again).
  createdAt: string
  streaming?: boolean
  segments: MessageSegment[]
}

const props = defineProps<{
  /** The model the agent runs on: a routing model id of this deployment. */
  routingModelId?: string
  /** The control plane API key the agent acts with; null for the operator's session. */
  controlPlaneApiKeyId?: string | null
  threadId?: string | null
  // A message sent once, as soon as the chat starts without a thread (the
  // "Investigate" hand-over from another page).
  initialMessage?: string | null
}>()

const emit = defineEmits<{
  'thread-created': [threadId: string]
  'thread-title-updated': [threadId: string, title: string]
  /** A run of the shown thread started or ended: the thread list marks it. */
  'run-state-changed': [threadId: string, running: boolean]
}>()

const messages = ref<ChatMessage[]>([])
const renderedSegments = reactive<Record<string, string>>({})
const streaming = ref(false)
const error = ref<ApiFailure | null>(null)
const messagesContainer = ref<HTMLElement | null>(null)
const composerRef = ref<InstanceType<typeof AgentComposer> | null>(null)
const currentThreadId = ref<string | null>(null)
const assistantMsgIndex = ref<number>(-1)
const loadingHistory = ref(false)

const liveStats = useLiveStatsStore()

watch(streaming, (running) => {
  if (currentThreadId.value) emit('run-state-changed', currentThreadId.value, running)
})
const { fetchThread } = useAgentThreads()
const renderSeqByKey = new Map<string, number>()
let stopListening: (() => void) | null = null

// Sent once, when the page opened without a thread; cleared after the first send so a
// later "New" does not send it again.
let pendingInitialMessage: string | null = props.initialMessage || null

const RENDER_CHART_TOOL_NAME = 'render_chart'
const WAIT_TOOL_NAME = 'wait_seconds'
const TOOL_FAILURE_PREFIXES = ['Error ', 'Error:']

/** The failure signal of a tool result, the same one the control plane uses. */
function toolResultFailed(output: string): boolean {
  return TOOL_FAILURE_PREFIXES.some((prefix) => output.startsWith(prefix))
}

// A chart segment is built from the render_chart call: query, step and unit from the
// call's arguments, the window preferably from the "[window: ...]" tail of its result
// (the fixed window the chart was drawn for). The chart card reads the data from
// /api/v1/time-series itself, which is also how a reopened thread draws it again. A
// malformed call gives no chart; its tool card stays visible.
// The model sometimes writes numbers as strings ("1783353400"), so both are read.
function coerceUnixSeconds(value: unknown): number | undefined {
  if (typeof value === 'number' && Number.isFinite(value)) return value
  if (typeof value === 'string' && value.trim() !== '') {
    const parsed = Number(value)
    if (Number.isFinite(parsed)) return parsed
  }
  return undefined
}

const ALL_CHART_TYPES: readonly ChartSpec['chartType'][] = ['line', 'bar', 'donut', 'radar', 'sankey']
const RANGE_CHART_TYPES: readonly ChartSpec['chartType'][] = ['line', 'bar']

function pinnedWindowFromToolOutput(output: string | undefined): { start: number; end: number } | null {
  if (!output) return null
  const match = /\[window: start=(\d+(?:\.\d+)?) end=(\d+(?:\.\d+)?)\]/.exec(output)
  if (!match) return null
  return { start: Number(match[1]), end: Number(match[2]) }
}

function chartSpecFromToolCall(input: unknown, output: string | undefined): ChartSpec | null {
  const args = input as Record<string, unknown> | null
  if (!args || typeof args !== 'object') return null
  const chartType = ALL_CHART_TYPES.find((knownType) => knownType === args.chart_type)
  if (!chartType) return null
  if (typeof args.query !== 'string' || typeof args.title !== 'string') return null
  const pinnedWindow = pinnedWindowFromToolOutput(output)
  const start = pinnedWindow?.start ?? coerceUnixSeconds(args.start)
  const end = pinnedWindow?.end ?? coerceUnixSeconds(args.end)
  const step = typeof args.step === 'string' && args.step.trim() !== '' ? args.step : undefined
  const sourceLabel =
    typeof args.source_label === 'string' && args.source_label !== '' ? args.source_label : undefined
  const targetLabel =
    typeof args.target_label === 'string' && args.target_label !== '' ? args.target_label : undefined
  if (RANGE_CHART_TYPES.includes(chartType) && (start === undefined || end === undefined || step === undefined)) {
    return null
  }
  if (chartType === 'sankey' && (sourceLabel === undefined || targetLabel === undefined)) {
    return null
  }
  return {
    chartType,
    query: args.query,
    title: args.title,
    unit: typeof args.unit === 'string' ? args.unit : undefined,
    start,
    end,
    step,
    sourceLabel,
    targetLabel,
  }
}

// The chat follows new output only while the reader follows it. Any move up by the
// reader (wheel, touch, keys, the scrollbar) stops following at once, by any distance,
// so the output never pulls them back; scrolling down to the end, sending a message or
// opening a thread follows again. Our own scrolling is told apart by the position it
// set, so it never counts as the reader's. While following, the browser's scroll
// anchoring is off, so it does not compete with the follow. This is the pattern of
// use-stick-to-bottom and other chat scrollers.
const AT_END_PIXELS = 4
const followOutput = ref(true)
let lastScrollTop = 0
let programmaticScrollTop: number | null = null
let touchY: number | null = null

function stopFollowing() {
  followOutput.value = false
  programmaticScrollTop = null
}

function onMessagesWheel(event: WheelEvent) {
  if (event.deltaY < 0) stopFollowing()
}

function onMessagesTouchStart(event: TouchEvent) {
  touchY = event.touches[0]?.clientY ?? null
}

function onMessagesTouchMove(event: TouchEvent) {
  const y = event.touches[0]?.clientY
  // A finger moving down drags the content down: the reader scrolls up.
  if (touchY !== null && y !== undefined && y > touchY) stopFollowing()
  touchY = y ?? null
}

function onMessagesKeydown(event: KeyboardEvent) {
  if (['ArrowUp', 'PageUp', 'Home'].includes(event.key)) stopFollowing()
}

function onMessagesScroll() {
  const el = messagesContainer.value
  if (!el) return
  const top = el.scrollTop
  if (programmaticScrollTop !== null && Math.abs(top - programmaticScrollTop) <= 1) {
    lastScrollTop = top
    return
  }
  programmaticScrollTop = null
  // The scrollbar dragged up, or any move up the events above did not see.
  if (top < lastScrollTop - 1) stopFollowing()
  else if (el.scrollHeight - top - el.clientHeight <= AT_END_PIXELS) followOutput.value = true
  lastScrollTop = top
}

function scrollToBottom({ force = false }: { force?: boolean } = {}) {
  if (force) followOutput.value = true
  if (!followOutput.value) return
  nextTick(() => {
    const el = messagesContainer.value
    if (!el || !followOutput.value) return
    el.scrollTop = el.scrollHeight
    programmaticScrollTop = el.scrollTop
    lastScrollTop = el.scrollTop
  })
}

watch(renderedSegments, () => scrollToBottom())
watch(messages, () => scrollToBottom(), { deep: true })

watch(() => props.threadId, async (newThreadId) => {
  if (newThreadId === undefined) return

  if (newThreadId === null) {
    currentThreadId.value = null
    liveStats.followDevopsAgentThread(null)
    messages.value = []
    clearRenderedSegments()
    error.value = null
    // A new conversation: the operator types right away.
    composerRef.value?.focus()
    sendPendingInitialMessage()
    return
  }

  if (newThreadId === currentThreadId.value) return

  await loadThread(newThreadId)
}, { immediate: true })

/** The stored messages as chat bubbles: an assistant message with its tool calls, each
 * call's result joined to it by its call id. */
function chatMessagesFrom(stored: AgentThreadMessage[]): ChatMessage[] {
  const chatMessages: ChatMessage[] = []
  let currentAssistantMsg: ChatMessage | null = null
  for (const msg of stored) {
    if (msg.role === 'user') {
      currentAssistantMsg = null
      chatMessages.push({ role: 'user', content: msg.content, createdAt: msg.created_at, segments: [] })
    } else if (msg.role === 'assistant') {
      const segments: MessageSegment[] = []
      if (msg.content) segments.push({ type: 'text', content: msg.content })
      for (const call of msg.tool_calls) {
        segments.push({
          type: 'tool',
          name: call.tool_name,
          toolCallId: call.tool_call_id,
          input: call.arguments,
          // Running until its result is read below: a call stored without one is still
          // running (the page opened during it), not finished.
          loading: true,
          startedAt: msg.created_at,
        })
      }
      // Consecutive assistant steps of one answer read as one bubble.
      if (currentAssistantMsg !== null) {
        currentAssistantMsg.content += msg.content
        currentAssistantMsg.segments.push(...segments)
      } else {
        currentAssistantMsg = { role: 'assistant', content: msg.content, createdAt: msg.created_at, segments }
        chatMessages.push(currentAssistantMsg)
      }
    } else if (msg.role === 'compaction_summary') {
      // Where it was written: inside the answer in progress, or before the next one.
      if (currentAssistantMsg === null) {
        currentAssistantMsg = { role: 'assistant', content: '', createdAt: msg.created_at, segments: [] }
        chatMessages.push(currentAssistantMsg)
      }
      currentAssistantMsg.segments.push({ type: 'compaction', state: 'compacted', summary: msg.content })
    } else if (msg.role === 'tool' && currentAssistantMsg !== null) {
      const toolSeg = currentAssistantMsg.segments.find(
        (s): s is ToolSegment => s.type === 'tool' && s.toolCallId === msg.tool_call_id,
      )
      if (toolSeg) {
        toolSeg.output = msg.content
        toolSeg.loading = false
        toolSeg.success = !toolResultFailed(msg.content)
        if (toolSeg.name === RENDER_CHART_TOOL_NAME && toolSeg.success) {
          const spec = chartSpecFromToolCall(toolSeg.input, toolSeg.output)
          if (spec) {
            const toolSegIndex = currentAssistantMsg.segments.indexOf(toolSeg)
            currentAssistantMsg.segments.splice(toolSegIndex + 1, 0, { type: 'chart', spec })
          }
        }
      }
    }
  }
  return chatMessages
}

async function loadThread(threadId: string, { follow = true }: { follow?: boolean } = {}) {
  loadingHistory.value = true
  error.value = null
  // The messages are replaced: a live bubble of the old ones is no longer one.
  streaming.value = false
  assistantMsgIndex.value = -1
  messages.value = []
  clearRenderedSegments()
  currentThreadId.value = threadId

  try {
    const detail = await fetchThread(threadId)
    const chatMessages = chatMessagesFrom(detail.messages)
    messages.value = chatMessages
    scrollToBottom({ force: true })
    for (let i = 0; i < chatMessages.length; i++) {
      for (let si = 0; si < chatMessages[i].segments.length; si++) {
        const seg = chatMessages[i].segments[si]
        if (seg.type === 'text' && seg.content) {
          void updateRenderedSegment(i, si, seg.content)
        }
      }
    }
  } catch (err: unknown) {
    error.value = apiFailureOf(err, 'The conversation could not be loaded')
  } finally {
    loadingHistory.value = false
  }
  // After the stored steps are drawn, so a 'following' answer that says a run is in
  // progress continues from them.
  if (follow && currentThreadId.value === threadId) liveStats.followDevopsAgentThread(threadId)
}

// Local time, e.g. "2026 7.11. 12:32".
function messageTimestamp(iso: string): string {
  return format(new Date(iso), 'yyyy M.dd. HH:mm')
}

function clearRenderedSegments() {
  for (const key in renderedSegments) {
    delete renderedSegments[key]
  }
  renderSeqByKey.clear()
}

async function updateRenderedSegment(msgIdx: number, segIdx: number, content: string) {
  const key = `${msgIdx}-${segIdx}`
  const seq = (renderSeqByKey.get(key) ?? 0) + 1
  renderSeqByKey.set(key, seq)
  const html = await renderMarkdown(content)
  if (renderSeqByKey.get(key) === seq) {
    renderedSegments[key] = html
  }
}

/** Put the cursor in the message field: the page calls it for "New", also when no
 * conversation was open before (the thread id does not change then). */
function focusComposer() {
  composerRef.value?.focus()
}

defineExpose({ focusComposer })

onMounted(() => {
  stopListening = liveStats.onDevopsAgentEvent((payload: DevopsAgentEvent) => {
    handleAgentEvent(payload.event, payload.data)
  })
  if (!props.threadId) sendPendingInitialMessage()
})

onUnmounted(() => {
  liveStats.followDevopsAgentThread(null)
  stopListening?.()
  stopListening = null
})

function sendPendingInitialMessage() {
  if (!pendingInitialMessage) return
  const messageToSend = pendingInitialMessage
  pendingInitialMessage = null
  handleSend(messageToSend)
}

function handleSend(message: string) {
  if (!props.routingModelId) {
    error.value = { message: 'Choose a model at the top of the page first.', errorReportId: null }
    return
  }
  error.value = null
  const sent = liveStats.emitDevopsAgentCommand('devops_agent_chat', {
    message,
    routing_model_id: props.routingModelId,
    devops_agent_thread_id: currentThreadId.value ?? undefined,
    control_plane_api_key_id: props.controlPlaneApiKeyId ?? undefined,
  })
  if (!sent) {
    error.value = {
      message: 'The page is not connected to the control plane right now. Wait until it reconnects, then send the message again.',
      errorReportId: null,
    }
    return
  }
  const sentAt = new Date().toISOString()
  scrollToBottom({ force: true })
  messages.value.push({ role: 'user', content: message, createdAt: sentAt, segments: [] })
  messages.value.push({ role: 'assistant', content: '', createdAt: sentAt, streaming: true, segments: [] })
  assistantMsgIndex.value = messages.value.length - 1
  streaming.value = true
}

// The stop button: the chat stays in its running state until the control plane
// answers with its terminal event ('cancelled', or 'done'/'error' when the run ended
// while the stop travelled).
function handleStop() {
  if (!streaming.value) return
  liveStats.emitDevopsAgentCommand(
    'devops_agent_stop',
    currentThreadId.value ? { devops_agent_thread_id: currentThreadId.value } : {},
  )
}

/** The live thinking box ends: it collapses and says how long the model thought. */
function endThinking(msg: ChatMessage) {
  for (const seg of msg.segments) {
    if (seg.type === 'thinking' && seg.active) {
      seg.active = false
      seg.endedAt = new Date().toISOString()
    }
  }
}

/** The running compaction line becomes its result; a result whose start this page
 * did not see (it opened during the compaction) is added. */
function endCompaction(msg: ChatMessage, result: CompactionSegment) {
  const running = msg.segments.findIndex((seg) => seg.type === 'compaction' && seg.state === 'running')
  if (running >= 0) msg.segments[running] = result
  else msg.segments.push(result)
}

function endRun(msg: ChatMessage) {
  endThinking(msg)
  // A compaction the operator stopped has no result: its line does not stay running.
  msg.segments = msg.segments.filter((seg) => !(seg.type === 'compaction' && seg.state === 'running'))
  msg.streaming = false
  streaming.value = false
  assistantMsgIndex.value = -1
}

/** The thread's run as the page sees it when it opens or comes back: a run in progress
 * that this page did not start or lost track of. Its stored steps are read again
 * (the events sent while the page was away are not repeated), and a live bubble takes
 * the run's next events. */
async function followRunningRun(threadId: string) {
  if (streaming.value) {
    // Back after a reconnect: the steps sent meanwhile are only in the store. The
    // connection follows the thread already, so the reload does not follow again.
    await loadThread(threadId, { follow: false })
    if (currentThreadId.value !== threadId) return
  }
  const last = messages.value[messages.value.length - 1]
  if (last?.role === 'assistant') {
    last.streaming = true
    assistantMsgIndex.value = messages.value.length - 1
  } else {
    messages.value.push({ role: 'assistant', content: '', createdAt: new Date().toISOString(), streaming: true, segments: [] })
    assistantMsgIndex.value = messages.value.length - 1
  }
  streaming.value = true
}

/** What the agent does now, in words: the running tool call (a wait with its reason),
 * else that it writes; "Idle" when no run is in progress. */
const runStatus = computed(() => {
  if (!streaming.value) return 'Idle'
  const msg = messages.value[assistantMsgIndex.value]
  if (msg?.segments.some((seg) => seg.type === 'compaction' && seg.state === 'running')) {
    return 'Summarizing the earlier messages'
  }
  const running = msg?.segments
    .filter((seg): seg is ToolSegment => seg.type === 'tool' && !!seg.loading)
    .at(-1)
  if (!running) {
    const thinking = msg?.segments.some((seg) => seg.type === 'thinking' && seg.active)
    return thinking ? 'Thinking' : 'The agent is working'
  }
  if (running.name === WAIT_TOOL_NAME) {
    const reason = (running.input as { reason?: unknown } | undefined)?.reason
    return typeof reason === 'string' && reason ? `Waiting: ${reason}` : 'Waiting'
  }
  const operation = (running.input as { operation?: unknown } | undefined)?.operation
  return typeof operation === 'string' ? `Running ${running.name}: ${operation}` : `Running ${running.name}`
})

function handleAgentEvent(event: string, data: Record<string, unknown>) {
  if (event === 'thread_id') {
    const threadId = data.devops_agent_thread_id as string
    currentThreadId.value = threadId
    liveStats.followDevopsAgentThread(threadId)
    emit('thread-created', threadId)
    return
  }

  // Every run event names its thread; one of another thread (another tab's chat on
  // this connection) is not this page's.
  const eventThreadId = data.devops_agent_thread_id as string | undefined
  if (eventThreadId !== undefined && eventThreadId !== currentThreadId.value) return

  if (event === 'following') {
    if (data.running === true) void followRunningRun(eventThreadId as string)
    return
  }

  if (event === 'thread_title') {
    emit('thread-title-updated', data.thread_id as string, data.title as string)
    return
  }

  if (event === 'error' && assistantMsgIndex.value < 0) {
    // Refused before it ran: no bubble is waiting.
    error.value = {
      message: data.message as string,
      errorReportId: (data.error_report_id as string | null | undefined) ?? null,
    }
    return
  }

  if (event === 'compaction_finished' && assistantMsgIndex.value < 0) {
    // Compacted from another place (the API, another page) while this page shows the
    // thread at rest: the stored messages hold the summary now.
    if (currentThreadId.value) void loadThread(currentThreadId.value, { follow: false })
    return
  }

  const idx = assistantMsgIndex.value
  if (idx < 0 || idx >= messages.value.length) return
  const msg = messages.value[idx]

  // Anything but more thinking ends the thinking: the model answers or calls a tool.
  if (event !== 'thinking_chunk') endThinking(msg)

  switch (event) {
    case 'thinking_chunk': {
      const chunk = (data.content as string) || ''
      const lastSeg = msg.segments[msg.segments.length - 1]
      if (lastSeg?.type === 'thinking' && lastSeg.active) {
        lastSeg.content += chunk
      } else {
        msg.segments.push({ type: 'thinking', content: chunk, active: true, startedAt: new Date().toISOString() })
      }
      break
    }
    case 'message_chunk': {
      const chunk = (data.content as string) || ''
      msg.content += chunk
      const lastSeg = msg.segments[msg.segments.length - 1]
      if (lastSeg?.type === 'text') {
        lastSeg.content += chunk
      } else {
        msg.segments.push({ type: 'text', content: chunk })
      }
      const textSegIdx = msg.segments.length - 1
      void updateRenderedSegment(idx, textSegIdx, (msg.segments[textSegIdx] as TextSegment).content)
      break
    }
    case 'tool_start':
      msg.segments.push({
        type: 'tool',
        name: data.tool as string,
        toolCallId: (data.tool_call_id as string | null) ?? null,
        input: data.input,
        loading: true,
        startedAt: new Date().toISOString(),
      })
      break
    case 'tool_end': {
      const toolSeg = msg.segments.find(
        (s): s is ToolSegment => s.type === 'tool' && !!s.loading && s.toolCallId === data.tool_call_id,
      )
      if (toolSeg) {
        toolSeg.output = data.output as string
        toolSeg.loading = false
        toolSeg.success = data.success as boolean
        if (toolSeg.name === RENDER_CHART_TOOL_NAME && toolSeg.success) {
          const spec = chartSpecFromToolCall(toolSeg.input, toolSeg.output)
          // Appended, not spliced, so the rendered text keys stay where they are.
          if (spec) msg.segments.push({ type: 'chart', spec })
        }
      }
      break
    }
    case 'model_call_retried':
      msg.segments.push({
        type: 'retry',
        attempt: data.attempt as number,
        maximumAttempts: data.maximum_attempts as number,
        reason: data.reason as string,
      })
      break
    case 'compaction_started':
      msg.segments.push({ type: 'compaction', state: 'running' })
      break
    case 'compaction_finished':
      endCompaction(
        msg,
        data.outcome === 'compacted'
          ? { type: 'compaction', state: 'compacted', summary: data.summary as string }
          : { type: 'compaction', state: 'nothing-to-compact' },
      )
      break
    case 'compaction_failed':
      endCompaction(msg, {
        type: 'compaction',
        state: 'failed',
        message: data.message as string,
        errorReportId: (data.error_report_id as string | null | undefined) ?? null,
      })
      break
    case 'done':
      endRun(msg)
      break
    case 'cancelled':
      // The control plane stored a stopped result for every call still running, with
      // the same text, so a reopened thread shows the same.
      for (const seg of msg.segments) {
        if (seg.type === 'tool' && seg.loading) {
          seg.loading = false
          seg.success = false
          seg.output = 'Error: stopped by the operator before it finished'
        }
      }
      endRun(msg)
      break
    case 'error':
      error.value = {
        message: data.message as string,
        errorReportId: (data.error_report_id as string | null | undefined) ?? null,
      }
      endRun(msg)
      break
  }
}
</script>

<style>
.agent-messages-scroll {
  --fade-height: 50px;
  --scrollbar-width: 8px;

  --mask-content: linear-gradient(
    to bottom,
    transparent,
    black var(--fade-height),
    black 100%
  );
  --mask-scrollbar: linear-gradient(black, black);

  mask-image: var(--mask-content), var(--mask-scrollbar);
  mask-size: calc(100% - var(--scrollbar-width)) 100%, var(--scrollbar-width) 100%;
  mask-position: 0 0, 100% 0;
  mask-repeat: no-repeat, no-repeat;

  -webkit-mask-image: var(--mask-content), var(--mask-scrollbar);
  -webkit-mask-size: calc(100% - var(--scrollbar-width)) 100%, var(--scrollbar-width) 100%;
  -webkit-mask-position: 0 0, 100% 0;
  -webkit-mask-repeat: no-repeat, no-repeat;

  scrollbar-width: thin;
  scrollbar-color: currentColor transparent;
}

.agent-markdown pre {
  border-radius: 0.5rem;
  padding: 1rem;
  overflow-x: auto;
  margin: 0.5rem 0;
}

.agent-markdown code {
  font-size: 0.8rem;
  line-height: 1.5;
}

.agent-markdown :not(pre) > code {
  background-color: rgba(110, 118, 129, 0.2);
  padding: 0.15rem 0.35rem;
  border-radius: 0.25rem;
  font-size: 0.85em;
}

.agent-markdown p {
  margin: 0.4rem 0;
}

.agent-markdown ul, .agent-markdown ol {
  margin: 0.4rem 0;
  padding-left: 1.5rem;
}

.agent-markdown h1, .agent-markdown h2, .agent-markdown h3 {
  margin: 0.6rem 0 0.3rem;
}
</style>
