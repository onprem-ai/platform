<template>
  <div class="flex flex-col h-full border-l">
    <div class="flex items-center justify-between px-3 py-2 border-b">
      <span class="text-xs font-medium text-muted-foreground uppercase tracking-wide">Conversations</span>
      <button
        class="inline-flex items-center justify-center rounded-md text-xs font-medium h-7 px-2 hover:bg-accent hover:text-accent-foreground transition-colors"
        title="New conversation"
        @click="$emit('new-thread')"
      >
        <Plus class="h-3.5 w-3.5 mr-1" />
        New
      </button>
    </div>

    <div class="flex-1 overflow-y-auto">
      <div v-if="loading" class="flex items-center justify-center py-8 text-muted-foreground">
        <Loader2 data-testid="agent-threads-loading" class="h-4 w-4 animate-spin" />
      </div>

      <div v-else-if="fetchError" class="flex items-center justify-center py-8 text-destructive">
        <ApiFailureMessage :failure="fetchError" class="text-xs" />
      </div>

      <div v-else-if="threads.length === 0" class="flex items-center justify-center py-8 text-muted-foreground">
        <span class="text-xs">No conversations yet</span>
      </div>

      <!-- A vertical timeline, the most recently active conversation on top (the
           control plane orders them). -->
      <Timeline v-else class="px-4 py-4">
        <div v-if="deleteError" class="mb-3 text-destructive" data-testid="agent-thread-delete-error">
          <ApiFailureMessage :failure="deleteError" class="text-xs" />
        </div>
        <TimelineItem
          v-for="(thread, idx) in threads"
          :key="thread.devops_agent_thread_id"
          class="ms-10 cursor-pointer"
          @click="$emit('select-thread', thread.devops_agent_thread_id)"
        >
          <TimelineHeader>
            <TimelineSeparator class="bg-input -left-7 h-[calc(100%-1.5rem-0.25rem)] translate-y-6.5" />
            <div class="flex items-start gap-2">
              <!-- The control plane caps titles at 60 characters, so wrapping costs
                   at most a few short lines. -->
              <TimelineTitle class="min-w-0 flex-1 break-words transition-colors group-hover/timeline-item:text-primary">
                {{ threadLabel(thread, idx) }}
              </TimelineTitle>
              <button
                class="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md opacity-0 transition-all group-hover/timeline-item:opacity-100 hover:bg-destructive/10 hover:text-destructive"
                title="Delete conversation"
                @click.stop="handleDelete(thread.devops_agent_thread_id)"
              >
                <Trash2 class="h-3.5 w-3.5" />
              </button>
            </div>
            <!-- Status labels get their own row below the title so long
                 (wrapping) titles are not squeezed by the badges. -->
            <div
              v-if="thread.devops_agent_thread_id === activeThreadId || isRunning(thread)"
              class="mt-0.5 flex flex-wrap items-center gap-1.5"
            >
              <Badge v-if="thread.devops_agent_thread_id === activeThreadId">active</Badge>
              <Badge
                v-if="isRunning(thread)"
                variant="secondary"
                class="gap-1"
                data-testid="agent-thread-running"
              >
                <Loader2 class="h-3 w-3 animate-spin" aria-hidden="true" />
                running
              </Badge>
            </div>
            <TimelineIndicator
              :class="[
                'flex size-6 items-center justify-center border-none -left-7',
                thread.devops_agent_thread_id === activeThreadId
                  ? 'bg-primary text-primary-foreground'
                  : 'bg-muted text-muted-foreground',
              ]"
            >
              <MessageSquare class="size-3.5" />
            </TimelineIndicator>
          </TimelineHeader>
          <TimelineContent>
            <div class="flex items-center gap-3 text-xs text-muted-foreground">
              <span class="font-mono">{{ thread.devops_agent_thread_id.slice(0, 8) }}</span>
              <span>&middot;</span>
              <span>{{ thread.message_count }} messages</span>
            </div>
            <TimelineDate
              class="mt-1 mb-0"
              :datetime="thread.created_at"
              :title="`Ended ${endedAbsoluteTime(thread)}`"
            >
              {{ startedAtFormatted(thread) }}
              <span v-if="chatDuration(thread)"> - {{ chatDuration(thread) }}</span>
            </TimelineDate>
          </TimelineContent>
        </TimelineItem>
      </Timeline>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, onMounted } from 'vue'
import { Loader2, MessageSquare, Plus, Trash2 } from 'lucide-vue-next'
import { format, formatDistanceStrict } from 'date-fns'
import { useAgentThreads, type AgentThreadInfo } from '@/composables/useAgentThreads'
import { Badge } from '@/components/ui/badge'
import {
  Timeline,
  TimelineContent,
  TimelineDate,
  TimelineHeader,
  TimelineIndicator,
  TimelineItem,
  TimelineSeparator,
  TimelineTitle,
} from '@/components/ui/timeline'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'

const props = defineProps<{
  activeThreadId: string | null
  /** The shown thread's run as the chat follows it live; the list's own answer for the
   * other threads. */
  liveRunState?: { threadId: string; running: boolean } | null
}>()

const emit = defineEmits<{
  'select-thread': [threadId: string]
  'new-thread': []
  'thread-deleted': [threadId: string]
}>()

const { fetchThreads: fetchThreadsFromApi, deleteThread } = useAgentThreads()

const threads = ref<AgentThreadInfo[]>([])
const loading = ref(false)
const fetchError = ref<ApiFailure | null>(null)
const deleteError = ref<ApiFailure | null>(null)

async function fetchThreads() {
  loading.value = true
  fetchError.value = null
  try {
    threads.value = await fetchThreadsFromApi()
  } catch (err) {
    fetchError.value = apiFailureOf(err, 'The conversations could not be loaded')
    console.error('Failed to fetch threads:', err)
  } finally {
    loading.value = false
  }
}

async function handleDelete(threadId: string) {
  deleteError.value = null
  try {
    threads.value = await deleteThread(threadId)
    emit('thread-deleted', threadId)
  } catch (err) {
    deleteError.value = apiFailureOf(err, 'The conversation could not be deleted')
  }
}

// A thread without a title yet (its first answer is still running) is named by its place.
function threadLabel(thread: AgentThreadInfo, index: number): string {
  return thread.title ?? `Conversation ${threads.value.length - index}`
}

// The conversation's start in local time, e.g. "2026 07.11. 11:23".
function startedAtFormatted(thread: AgentThreadInfo): string {
  return format(new Date(thread.created_at), 'yyyy MM.dd. HH:mm')
}

function endedAbsoluteTime(thread: AgentThreadInfo): string {
  return new Date(thread.last_activity_at).toLocaleString()
}

// From the first to the last message; under a second says nothing and is not shown.
function chatDuration(thread: AgentThreadInfo): string | null {
  const startedAt = new Date(thread.created_at)
  const endedAt = new Date(thread.last_activity_at)
  if (endedAt.getTime() - startedAt.getTime() < 1000) return null
  return formatDistanceStrict(startedAt, endedAt)
}

/** Whether a run of the thread is in progress: the chat's live state for the shown
 * thread, the control plane's answer for the others. */
function isRunning(thread: AgentThreadInfo): boolean {
  if (props.liveRunState && props.liveRunState.threadId === thread.devops_agent_thread_id) {
    return props.liveRunState.running
  }
  return thread.running
}

function refresh() {
  void fetchThreads()
}

onMounted(fetchThreads)

defineExpose({ refresh })
</script>
