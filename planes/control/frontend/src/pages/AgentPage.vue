<template>
  <!-- The full viewport height less the app's own padding around the page (py-8: 2rem
       above and below), so the composer sits at the bottom of the window. md:hidden's
       menu bar takes more on a narrow screen; dvh follows the mobile browser's bars. -->
  <div class="flex flex-col h-[calc(100dvh-4rem)] max-md:h-[calc(100dvh-7.25rem)] min-h-[24rem]">
    <div class="flex justify-between items-center mb-4">
      <div class="flex items-center gap-2">
        <Bot class="h-[22px] w-[22px] text-muted-foreground" />
        <h1 class="text-2xl font-semibold">DevOps Agent</h1>
      </div>

      <div class="flex items-center gap-3">
        <div class="flex items-center gap-1.5">
          <label for="devops-agent-model" class="text-xs text-muted-foreground">Model</label>
          <Loader2
            v-if="modelGroups === null"
            data-testid="agent-models-loading"
            class="h-3.5 w-3.5 animate-spin text-muted-foreground"
          />
          <select
            v-else
            id="devops-agent-model"
            v-model="selectedModel"
            data-testid="agent-model-select"
            class="h-8 rounded-md border border-input bg-background px-2 text-xs font-mono focus:outline-none focus:ring-2 focus:ring-ring"
            :disabled="modelGroups.length === 0"
            :title="modelGroups.length === 0 ? 'No model is deployed. Deploy a model on the Deploy page.' : undefined"
          >
            <option value="" disabled>{{ modelGroups.length === 0 ? 'No model deployed' : 'Select model...' }}</option>
            <option v-for="group in modelGroups" :key="group.routingModelId" :value="group.routingModelId">
              {{ group.routingModelId }}{{ group.availability === 'SERVING' ? '' : ` (${group.availability.toLowerCase().replace('_', ' ')})` }}
            </option>
          </select>
        </div>
        <!-- What the agent may do: the operator's whole session, or one of their own
             control plane API keys, which narrows the agent to the key's scopes. -->
        <div class="flex items-center gap-1.5">
          <label for="devops-agent-access" class="text-xs text-muted-foreground">Acts with</label>
          <Loader2
            v-if="accessKeys === null"
            data-testid="agent-access-loading"
            class="h-3.5 w-3.5 animate-spin text-muted-foreground"
          />
          <select
            v-else
            id="devops-agent-access"
            v-model="selectedAccessKeyId"
            data-testid="agent-access-select"
            class="h-8 max-w-[14rem] rounded-md border border-input bg-background px-2 text-xs focus:outline-none focus:ring-2 focus:ring-ring"
            :title="accessKeysFailure ?? 'What the agent may do with each message you send. Your session gives it all your permissions; a control plane API key gives it only that key\'s scopes, and the audit log names the key. A key is usable here when it was created with Store API key value (MCP access page).'"
          >
            <option
              v-for="key in accessKeys"
              :key="key.control_plane_api_key_id"
              :value="key.control_plane_api_key_id"
              :disabled="key.secret_unavailable_reason !== null"
              :title="key.secret_unavailable_reason ?? keyScopesLabel(key)"
            >
              {{ key.name }} ({{ keyScopesLabel(key) }}){{ key.secret_unavailable_reason !== null ? ' - not usable' : '' }}
            </option>
            <!-- Last on purpose: a usable key is the default, the whole session the
                 exception. -->
            <option value="">My session (all my permissions)</option>
            <option :value="CREATE_KEY_CHOICE">Create a key for the agent...</option>
          </select>
        </div>
        <!-- Export the open conversation: the control plane builds the file
             (threads/download), the browser saves it. -->
        <DropdownMenu>
          <DropdownMenuTrigger as-child :disabled="!activeThreadId">
            <button
              type="button"
              class="h-8 w-8 flex items-center justify-center rounded-md border border-input bg-background text-muted-foreground hover:text-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:cursor-not-allowed disabled:opacity-50"
              :title="activeThreadId ? 'Export conversation' : 'Open a conversation to export it'"
              aria-label="Export conversation"
              data-testid="agent-export"
              :disabled="!activeThreadId"
            >
              <Download class="h-4 w-4" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="min-w-[180px]">
            <DropdownMenuItem as-child class="cursor-pointer text-xs">
              <a :href="exportHref('markdown')" download data-testid="agent-export-markdown">Export as Markdown</a>
            </DropdownMenuItem>
            <DropdownMenuItem as-child class="cursor-pointer text-xs">
              <a :href="exportHref('json')" download data-testid="agent-export-json">Export as JSON</a>
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
        <button
          type="button"
          class="h-8 w-8 flex items-center justify-center rounded-md border border-input bg-background text-muted-foreground hover:text-foreground focus:outline-none focus:ring-2 focus:ring-ring"
          :title="isThreadListVisible ? 'Hide conversations' : 'Show conversations'"
          @click="isThreadListVisible = !isThreadListVisible"
        >
          <PanelRightClose v-if="isThreadListVisible" class="h-4 w-4" />
          <PanelRight v-else class="h-4 w-4" />
        </button>
      </div>
    </div>

    <div class="flex flex-1 min-h-0 gap-0">
      <!-- Capped at max-w-4xl so lines stay readable on wide screens. -->
      <div class="flex-1 min-w-0 w-full max-w-4xl mx-auto">
        <AgentChat
          ref="chatRef"
          :routing-model-id="selectedModel"
          :control-plane-api-key-id="selectedAccessKeyId && selectedAccessKeyId !== CREATE_KEY_CHOICE ? selectedAccessKeyId : null"
          :thread-id="activeThreadId"
          :initial-message="initialAgentMessage"
          @thread-created="handleThreadCreated"
          @thread-title-updated="handleThreadTitleUpdated"
          @run-state-changed="handleRunStateChanged"
        />
      </div>
      <!-- The conversations panel, right of the chat, open by default; the header button
           toggles it. AgentThreadList reads the threads on mount, so reopening it shows
           a fresh list. -->
      <div v-if="isThreadListVisible" class="ml-4 w-[22rem] shrink-0">
        <AgentThreadList
          ref="threadListRef"
          :active-thread-id="activeThreadId"
          :live-run-state="liveRunState"
          @select-thread="handleSelectThread"
          @new-thread="handleNewThread"
          @thread-deleted="handleThreadDeleted"
        />
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, watch, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { RouteNames } from '@/router/route-names'
import { Bot, Download, Loader2, PanelRight, PanelRightClose } from 'lucide-vue-next'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import AgentChat from '@/components/agent/AgentChat.vue'
import AgentThreadList from '@/components/agent/AgentThreadList.vue'
import { THREADS_PATH, useAgentThreads } from '@/composables/useAgentThreads'
import { useLiveStream } from '@/stores/liveStats'
import { routableModelsView, type RoutableModelGroup } from '@/utils/routableModelGroups'
import {
  KEY_SCOPE_ALL_OF_ACCOUNT,
  listControlPlaneApiKeys,
  type ControlPlaneApiKeyView,
} from '@/utils/controlPlaneApiKeyCommands'
import { formatApiErrorWithReport } from '@/utils/error'

const route = useRoute()
const router = useRouter()

// The models the agent can run on: every model name the API gateway routes, from the
// live inventory every page shares. Null until the control plane answered.
const liveStats = useLiveStream('inference_service_inventory')
const modelGroups = computed<RoutableModelGroup[] | null>(() =>
  liveStats.inferenceServiceInventory === null
    ? null
    : routableModelsView(liveStats.inferenceServiceInventory).modelGroups,
)

const selectedModel = ref('')

// The control plane API keys the agent may act with: the signed-in user's own active
// keys (an administrator's list also holds other users' keys, which the control plane
// marks not usable). Null until the control plane answered.
const accessKeys = ref<ControlPlaneApiKeyView[] | null>(null)
const accessKeysFailure = ref<string | null>(null)
// '' is the operator's session; otherwise a control_plane_api_key_id.
const selectedAccessKeyId = ref('')
// The last item of the field: not a choice, a way to the page that creates keys, with
// the create dialog open and a stored copy on.
const CREATE_KEY_CHOICE = '__create-key__'
let keptAccessKeyId = ''

watch(selectedAccessKeyId, (choice, previous) => {
  if (choice !== CREATE_KEY_CHOICE) {
    keptAccessKeyId = choice
    return
  }
  selectedAccessKeyId.value = previous ?? keptAccessKeyId
  void router.push({ name: RouteNames.McpAccess, query: { create: 'devops-agent' } })
})

function keyScopesLabel(key: ControlPlaneApiKeyView): string {
  return key.scopes.includes(KEY_SCOPE_ALL_OF_ACCOUNT)
    ? 'all of my account'
    : `${key.scopes.length} permission${key.scopes.length === 1 ? '' : 's'}`
}

async function loadAccessKeys() {
  try {
    accessKeys.value = (await listControlPlaneApiKeys(false)).control_plane_api_keys
    // A usable key is the default; the session only when there is none.
    const firstUsable = accessKeys.value.find((key) => key.secret_unavailable_reason === null)
    if (selectedAccessKeyId.value === '' && firstUsable) {
      selectedAccessKeyId.value = firstUsable.control_plane_api_key_id
    }
  } catch (error: unknown) {
    // The session stays usable; the reason shows on the field.
    accessKeys.value = []
    accessKeysFailure.value = `Your control plane API keys could not be read: ${formatApiErrorWithReport(error)}`
  }
}

const activeThreadId = ref<string | null>((route.params.threadId as string) || null)

const isThreadListVisible = ref(true)

// A first message handed over from another page (the "Investigate" actions).
// Read once at setup, before AgentChat mounts; the query parameter is removed in
// onMounted, so a reload or back navigation does not send it again.
const initialAgentMessage = ref<string | null>((route.query.investigatePrompt as string) || null)
const threadListRef = ref<InstanceType<typeof AgentThreadList> | null>(null)
const chatRef = ref<InstanceType<typeof AgentChat> | null>(null)

watch(activeThreadId, (threadId) => {
  const currentParam = route.params.threadId as string | undefined
  if ((threadId || undefined) !== currentParam) {
    router.replace({ name: RouteNames.DevopsAgent, params: threadId ? { threadId } : {} })
  }
})

watch(() => route.params.threadId, (threadId) => {
  activeThreadId.value = (threadId as string) || null
})

function handleSelectThread(threadId: string) {
  activeThreadId.value = threadId
}

/** The download of the open conversation in one format: the control plane builds it. */
function exportHref(format: 'markdown' | 'json'): string {
  const params = new URLSearchParams({ devops_agent_thread_id: activeThreadId.value ?? '', format })
  return `${THREADS_PATH}/download?${params.toString()}`
}

function handleNewThread() {
  activeThreadId.value = null
  chatRef.value?.focusComposer()
}

function handleThreadCreated(threadId: string) {
  activeThreadId.value = threadId
  threadListRef.value?.refresh()
}

// The shown thread's run as the chat follows it; the list marks it without a reload.
const liveRunState = ref<{ threadId: string; running: boolean } | null>(null)

function handleRunStateChanged(threadId: string, running: boolean) {
  liveRunState.value = { threadId, running }
}

function handleThreadTitleUpdated() {
  threadListRef.value?.refresh()
}

function handleThreadDeleted(threadId: string) {
  if (activeThreadId.value === threadId) {
    activeThreadId.value = null
  }
}

const { fetchThreads } = useAgentThreads()

// Opening the page without a thread in the URL resumes the latest conversation, except
// when a thread is named in the URL or a message was handed over (which starts a new
// one). Runs once, so "New" is not overridden afterwards.
async function openLatestThreadByDefault() {
  if (activeThreadId.value || initialAgentMessage.value) return
  try {
    const threads = await fetchThreads()
    if (!activeThreadId.value && threads.length > 0) {
      activeThreadId.value = threads[0].devops_agent_thread_id
    }
  } catch (err) {
    // The thread list panel shows the same failure with its report; the page still
    // works as a new conversation.
    console.error('Failed to load the latest DevOps agent conversation:', err)
  }
}

// The chosen model is remembered across visits; a model no longer deployed is not kept.
const AGENT_MODEL_STORAGE_KEY = 'devops-agent-model'

watch(selectedModel, (model) => {
  if (model) localStorage.setItem(AGENT_MODEL_STORAGE_KEY, model)
})

watch(
  modelGroups,
  (groups) => {
    if (groups === null || groups.length === 0) return
    if (groups.some((group) => group.routingModelId === selectedModel.value)) return
    const storedModel = localStorage.getItem(AGENT_MODEL_STORAGE_KEY)
    const stored = groups.find((group) => group.routingModelId === storedModel)
    const serving = groups.find((group) => group.availability === 'SERVING')
    selectedModel.value = (stored ?? serving ?? groups[0]).routingModelId
  },
  { immediate: true },
)

onMounted(() => {
  if (route.query.investigatePrompt) {
    const preservedQuery = { ...route.query }
    delete preservedQuery.investigatePrompt
    void router.replace({ path: route.path, query: preservedQuery })
  }
  openLatestThreadByDefault()
  void loadAccessKeys()
})
</script>
