<template>
  <div class="space-y-4">
    <div class="flex items-center justify-between">
      <div class="flex items-center gap-2">
        <FlaskConical class="h-[22px] w-[22px] text-muted-foreground" />
        <h1 class="text-2xl font-semibold">Playground</h1>
      </div>
      <button
        type="button"
        class="control inline-flex h-8 cursor-pointer items-center gap-1.5 whitespace-nowrap px-3 text-xs"
        @click="navigateToApis"
      >
        <Network class="h-4 w-4" />
        APIs
      </button>
    </div>

    <PlaygroundGatewaySelector
      v-model:selected-endpoint-type="selectedEndpointType"
      v-model:pasted-api-key="pastedApiKey"
      :endpoint-options="endpointOptions"
      :configuration-error="gatewayConfigurationError"
    />

    <div class="flex items-start gap-6">
      <!-- Left rail: deployed models -->
      <div class="w-72 flex-shrink-0">
        <PlaygroundModelRail
          :models="playgroundModels"
          :selected-model-id="selectedModelId"
          :loading="modelsLoading"
          :error="modelListError"
          @select="selectModel"
        />
      </div>

      <!-- Panel matching the selected model's playground type. Keyed by model
           id so switching models starts from a clean single-shot form. -->
      <div class="min-w-0 flex-1">
        <div
          v-if="!selectedModel"
          class="flex h-64 items-center justify-center rounded-md border border-dashed text-sm text-muted-foreground"
        >
          Select a model on the left to start.
        </div>

        <template v-else-if="selectedModel.playgroundType === 'chat'">
          <!-- Chat and decisions: a model that answers both gets a switch; the
               switch is always drawn and disabled with its reason otherwise. -->
          <div class="mb-3 inline-flex rounded-md border p-0.5 text-xs">
            <button
              type="button"
              class="rounded px-3 py-1"
              :class="chatPlaygroundMode === 'chat' ? 'bg-accent font-medium' : 'text-muted-foreground'"
              @click="chatPlaygroundMode = 'chat'"
            >
              Chat
            </button>
            <button
              type="button"
              class="rounded px-3 py-1 disabled:cursor-not-allowed disabled:opacity-50"
              :class="chatPlaygroundMode === 'decisions' ? 'bg-accent font-medium' : 'text-muted-foreground'"
              :disabled="!selectedModel.decisions"
              :title="selectedModel.decisions ? 'Typed decisions (POST /v1/decisions)' : 'This model does not answer typed decisions'"
              @click="chatPlaygroundMode = 'decisions'"
            >
              Decisions
            </button>
          </div>
          <PlaygroundDecisionPanel
            v-if="chatPlaygroundMode === 'decisions' && selectedModel.decisions"
            :key="`${selectedModel.aiModelId}-decisions`"
            :model="selectedModel"
            :gateway-context="gatewayContext"
          />
          <PlaygroundLlmPanel
            v-else
            :key="selectedModel.aiModelId"
            :model="selectedModel"
            :gateway-context="gatewayContext"
            :code-example-gateway-base-url="codeExampleGatewayBaseUrl"
          />
        </template>

        <PlaygroundPassthroughJsonPanel
          v-else-if="selectedModel.playgroundType === 'passthrough-json'"
          :key="selectedModel.aiModelId"
          :model="selectedModel"
          :gateway-context="gatewayContext"
        />

        <PlaygroundTranscriptionPanel
          v-else-if="selectedModel.playgroundType === 'transcription'"
          :key="selectedModel.aiModelId"
          :model="selectedModel"
          :gateway-context="gatewayContext"
        />

        <PlaygroundH3VideoPanel
          v-else-if="selectedModel.playgroundType === 'h3-video'"
          :key="selectedModel.aiModelId"
          :model="selectedModel"
          :gateway-context="gatewayContext"
        />

        <PlaygroundImageGenPanel
          v-else-if="selectedModel.playgroundType === 'image-gen'"
          :key="selectedModel.aiModelId"
          :model="selectedModel"
          :gateway-context="gatewayContext"
        />

        <PlaygroundEmbeddingsPanel
          v-else-if="selectedModel.playgroundType === 'embeddings'"
          :key="selectedModel.aiModelId"
          :model="selectedModel"
          :gateway-context="gatewayContext"
        />

        <!-- Reachable via ?model= preselect of an unsupported model -->
        <div
          v-else
          class="rounded-md border border-dashed p-6 text-sm text-muted-foreground"
        >
          No playground exists for
          <code class="font-mono text-xs">{{ selectedModel.aiModelId }}</code> yet
          (schemas: {{ selectedModel.schemas.join(', ') || 'none' }}).
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onActivated, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { toast } from 'vue-sonner'
import { FlaskConical, Network } from 'lucide-vue-next'
import { RouteNames } from '@/router/route-names'
import PlaygroundModelRail from '@/components/playground/PlaygroundModelRail.vue'
import PlaygroundLlmPanel from '@/components/playground/PlaygroundLlmPanel.vue'
import PlaygroundDecisionPanel from '@/components/playground/PlaygroundDecisionPanel.vue'
import PlaygroundPassthroughJsonPanel from '@/components/playground/PlaygroundPassthroughJsonPanel.vue'
import PlaygroundTranscriptionPanel from '@/components/playground/PlaygroundTranscriptionPanel.vue'
import PlaygroundH3VideoPanel from '@/components/playground/PlaygroundH3VideoPanel.vue'
import PlaygroundImageGenPanel from '@/components/playground/PlaygroundImageGenPanel.vue'
import PlaygroundEmbeddingsPanel from '@/components/playground/PlaygroundEmbeddingsPanel.vue'
import PlaygroundGatewaySelector from '@/components/playground/PlaygroundGatewaySelector.vue'
import {
  type PlaygroundGatewayContext,
  type PlaygroundGatewayEndpointOption,
  type PlaygroundGatewayEndpointType,
} from '@/components/playground/playground-gateway-context'
import { usePlaygroundModels } from '@/composables/usePlaygroundModels'

// KeepAlive include (App.vue cachedPageNames) matches by this component name;
// onActivated below refreshes the model list on every return to the page.
defineOptions({ name: 'PlaygroundPage' })

const router = useRouter()
const currentRoute = useRoute()

const {
  playgroundModels,
  gatewayLanBaseUrl,
  gatewayPublicBaseUrl,
  gatewayLanBaseUrlMode,
  gatewayLanUrlDetection,
  loading: modelsLoading,
  modelListError,
  endpointError,
  refresh: refreshModels,
} = usePlaygroundModels()

const selectedModelId = ref<string | null>(null)
/** Which panel a chat model shows: chat, or typed decisions for a model that answers them. */
const chatPlaygroundMode = ref<'chat' | 'decisions'>('chat')
watch(selectedModelId, () => {
  chatPlaygroundMode.value = 'chat'
})
const selectedEndpointType = ref<PlaygroundGatewayEndpointType | null>(null)
const pastedApiKey = ref('')

const endpointOptions = computed<PlaygroundGatewayEndpointOption[]>(() => {
  const options: PlaygroundGatewayEndpointOption[] = []
  if (gatewayPublicBaseUrl.value) {
    options.push({ type: 'public', label: 'Gateway public endpoint', baseUrl: gatewayPublicBaseUrl.value })
  }
  if (gatewayLanBaseUrl.value) {
    options.push({ type: 'lan', label: 'Gateway LAN endpoint', baseUrl: gatewayLanBaseUrl.value })
  }
  return options
})

// A gateway takes its seat on its own: the first endpoint the control plane
// answers (public before LAN, the order the options build in). The operator
// can still switch; this only fills the empty seat, never a made choice.
watch(endpointOptions, (options) => {
  if (selectedEndpointType.value === null && options.length > 0) {
    selectedEndpointType.value = options[0].type
  }
}, { immediate: true })

const codeExampleGatewayBaseUrl = computed<string | null>(() =>
  gatewayPublicBaseUrl.value
  ?? gatewayLanBaseUrl.value
  ?? null,
)

const gatewayContext = computed<PlaygroundGatewayContext | null>(() => {
  const endpoint = endpointOptions.value.find(
    (option) => option.type === selectedEndpointType.value,
  )
  const apiKey = pastedApiKey.value.trim()
  if (endpoint === undefined || apiKey === '') return null
  return {
    endpoint,
    apiKey: {
      // The name shown in the playground's output; the key's prefix is enough to
      // recognize which one was used, and no list returns the name for a pasted key.
      name: `pasted (${apiKey.slice(0, 12)}…)`,
      key: apiKey,
    },
  }
})

const gatewayConfigurationError = computed<string | null>(() => {
  if (endpointError.value) return endpointError.value
  if (!gatewayPublicBaseUrl.value && !gatewayLanBaseUrl.value) {
    // Detection that could not verify a URL carries its own actionable reason;
    // everything else is genuinely unconfigured.
    if (
      gatewayLanBaseUrlMode.value === 'automatic'
      && gatewayLanUrlDetection.value?.status === 'unavailable'
    ) {
      return gatewayLanUrlDetection.value.reason
    }
    return 'No API gateway endpoint is configured.'
  }
  return null
})

watch(endpointOptions, (options) => {
  if (selectedEndpointType.value === null && options.length > 0) {
    selectedEndpointType.value = options[0].type
  }
}, { immediate: true })

const selectedModel = computed(
  () => playgroundModels.value.find((model) => model.aiModelId === selectedModelId.value) ?? null,
)

function selectModel(aiModelId: string): void {
  selectedModelId.value = aiModelId
}

function navigateToApis(): void {
  void router.push({ name: RouteNames.Apis })
}

// If a refresh removed the selected model (undeployed elsewhere), deselect
// instead of keeping a stale selection that every run would 404 on.
watch(playgroundModels, (models) => {
  if (
    selectedModelId.value !== null &&
    !models.some((model) => model.aiModelId === selectedModelId.value)
  ) {
    selectedModelId.value = null
  }
})

// With no model selected, the first one the list lets the operator pick takes the
// seat, as the gateway endpoint does: once the list has loaded, and never over a
// ?model= handoff still waiting to apply or a choice the operator made.
function selectFirstModelWhenNoneIsSelected(): void {
  if (selectedModelId.value !== null || pendingPreselectModelId.value !== null) return
  // A ?model= handoff not yet consumed (the page mounts after this first runs).
  if (typeof currentRoute.query.model === 'string' && currentRoute.query.model !== '') return
  if (modelsLoading.value) return
  const first = playgroundModels.value.find((model) => model.playgroundType !== 'unsupported')
  if (first !== undefined) selectedModelId.value = first.aiModelId
}

// --- ?model=<ai_model_id> preselect (handoff from the per-model actions
// menu; works for every playground type). The param is consumed once and
// stripped via router.replace; the selection is applied as soon as the model
// list has loaded. A model that is not served gets an explicit toast instead
// of a silent no-op.
const pendingPreselectModelId = ref<string | null>(null)

function consumeModelPreselectQuery(): void {
  const modelParam = currentRoute.query.model
  if (typeof modelParam !== 'string' || !modelParam) return
  const preservedQuery = { ...currentRoute.query }
  delete preservedQuery.model
  void router.replace({ path: currentRoute.path, query: preservedQuery })
  pendingPreselectModelId.value = modelParam
  applyPendingModelPreselect()
}

function applyPendingModelPreselect(): void {
  const targetModelId = pendingPreselectModelId.value
  if (!targetModelId || modelsLoading.value) return
  if (playgroundModels.value.length === 0 && !modelListError.value) return // fetch not landed yet
  pendingPreselectModelId.value = null
  if (playgroundModels.value.some((model) => model.aiModelId === targetModelId)) {
    selectedModelId.value = targetModelId
  } else {
    toast.error('Model not found', {
      description: `"${targetModelId}" is not served by the gateway.`,
    })
  }
}

watch([playgroundModels, modelsLoading], () => {
  applyPendingModelPreselect()
  selectFirstModelWhenNoneIsSelected()
}, { immediate: true })

onMounted(() => {
  void refreshModels()
  consumeModelPreselectQuery()
})

// KeepAlive: re-sync the model list and keys on every return to the page.
onActivated(() => {
  void refreshModels()
  consumeModelPreselectQuery()
})
</script>
