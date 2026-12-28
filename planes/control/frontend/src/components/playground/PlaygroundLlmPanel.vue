<template>
  <div class="space-y-4">
    <div class="grid gap-4 xl:grid-cols-2">
      <!-- Controls (single-shot lab form: each Run sends system + one user prompt) -->
      <div class="space-y-3">
        <div class="rounded-md border">
          <button
            type="button"
            class="flex w-full items-center gap-1 px-3 py-2 text-xs text-muted-foreground hover:text-foreground"
            @click="systemPromptOpen = !systemPromptOpen"
          >
            <ChevronDown v-if="systemPromptOpen" class="h-3.5 w-3.5" />
            <ChevronRight v-else class="h-3.5 w-3.5" />
            System prompt
            <span
              v-if="systemPrompt.trim()"
              class="h-1.5 w-1.5 rounded-full bg-primary"
              title="System prompt is set"
            />
          </button>
          <div v-show="systemPromptOpen" class="border-t px-3 py-2">
            <Textarea
              v-model="systemPrompt"
              aria-label="System prompt"
              placeholder="Optional system prompt, sent as the first message of the request..."
              class="min-h-[60px] text-sm"
            />
          </div>
        </div>

        <div class="space-y-1">
          <label class="text-xs font-medium text-muted-foreground" for="playground-prompt">
            Prompt
          </label>
          <textarea
            id="playground-prompt"
            ref="promptInput"
            v-model="promptText"
            :placeholder="'Prompt... (Ctrl/Cmd+Enter to run)'"
            rows="6"
            class="min-h-[140px] w-full resize-y rounded-md border border-input bg-background px-3 py-2 text-sm placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            @keydown.enter="onPromptEnterKey"
          />
        </div>

        <!-- Image attach: only for multimodal models (catalog capabilities) -->
        <div v-if="model.visionCapable" class="space-y-2">
          <input
            ref="imageFileInput"
            type="file"
            aria-label="Images"
            accept="image/*"
            multiple
            class="hidden"
            @change="onImageFilesSelected"
          />
          <div class="flex flex-wrap items-center gap-2">
            <Button
              type="button"
              variant="outline"
              size="sm"
              class="h-8"
              :disabled="isStreaming"
              @click="imageFileInput?.click()"
            >
              <ImagePlus class="mr-1.5 h-4 w-4" />
              Attach image
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              class="h-8 text-muted-foreground"
              :disabled="isStreaming"
              @click="samplePickerOpen = true"
            >
              <Images class="mr-1.5 h-4 w-4" />
              or pick a sample
            </Button>
            <div v-for="(imageDataUri, imageIndex) in pendingImages" :key="imageIndex" class="relative">
              <button
                type="button"
                class="block rounded border transition-shadow hover:ring-2 hover:ring-ring"
                title="Preview image"
                @click="openImagePreview(imageDataUri)"
              >
                <img
                  :src="imageDataUri"
                  alt="pending attachment"
                  class="h-14 w-14 rounded object-cover"
                />
              </button>
              <button
                type="button"
                class="absolute -right-1.5 -top-1.5 rounded-full border bg-background p-0.5 text-muted-foreground hover:text-foreground"
                title="Remove attachment"
                @click="pendingImages.splice(imageIndex, 1)"
              >
                <X class="h-3 w-3" />
              </button>
            </div>
          </div>
        </div>

        <div class="flex flex-wrap items-center gap-3">
          <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
            max_tokens
            <input
              v-model="maxTokensText"
              type="number"
              min="1"
              :max="MAX_TOKENS_UPPER_BOUND"
              step="1"
              placeholder="default"
              class="h-7 w-24 rounded-md border border-input bg-background px-2 text-xs tabular-nums focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
            />
          </label>
          <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
            temperature
            <input
              v-model="temperatureText"
              type="number"
              min="0"
              max="2"
              step="0.1"
              placeholder="default"
              class="h-7 w-20 rounded-md border border-input bg-background px-2 text-xs tabular-nums focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
            />
          </label>
          <!-- Stream: deltas as they arrive (on) or one complete answer (off).
               The code examples below follow the same choice, so what the
               operator copies is what the operator ran. -->
          <label class="flex items-center gap-1.5 text-xs text-muted-foreground" for="playground-stream">
            stream
            <Switch id="playground-stream" v-model="streamResponses" />
          </label>

          <!-- Run morphs into Cancel while streaming (never a dead disabled button) -->
          <Button
            v-if="isStreaming"
            type="button"
            variant="outline"
            class="ml-auto"
            title="Cancel the running request"
            @click="cancelStream"
          >
            <Square class="mr-1.5 h-4 w-4 fill-current" />
            Cancel
          </Button>
          <Button
            v-else
            type="button"
            class="ml-auto"
            title="Run (Ctrl/Cmd+Enter)"
            :disabled="!canRun"
            @click="runCurrentPrompt"
          >
            <Play class="mr-1.5 h-4 w-4" />
            Run
          </Button>
        </div>
      </div>

      <!-- Output + metrics -->
      <div class="space-y-3">
        <PlaygroundOutputPane
          :text-content="outputText"
          :reasoning-content="reasoningText"
          :is-busy="isStreaming"
          :error-message="errorMessage"
          default-tab="text"
          :empty-placeholder="`Run a prompt against ${model.aiModelId}...`"
        />
        <PlaygroundMetricsBar
          :stats="chatStats"
          :cancelled="metrics.cancelled"
          :show-estimated-note="metrics.tokenCountsAreEstimated && hasAnyMeasurement"
        />
      </div>
    </div>

    <PlaygroundCodePanel
      :model-id="model.aiModelId"
      :system-prompt="systemPrompt"
      :prompt-text="promptText"
      :max-tokens="parsedMaxTokens ?? undefined"
      :temperature="parsedTemperature ?? undefined"
      :stream="streamResponses"
      :gateway-base-url="codeExampleGatewayBaseUrl"
    />

    <PlaygroundSamplePicker
      v-if="model.visionCapable"
      v-model:open="samplePickerOpen"
      :kinds="['image']"
      @selected="onSampleSelected"
    />

    <ImagePreviewDialog ref="imagePreviewRef" />
  </div>
</template>

<script setup lang="ts">
/**
 * Single-shot LLM lab form (layout ported from ai-api-lab Text.tsx):
 * prompt + optional system prompt + params on the left, the shared 3-tab
 * output pane and the streaming metrics bar on the right. No multi-turn
 * history -- every Run sends exactly system prompt + one user prompt.
 */
import { computed, ref, watch } from 'vue'
import { ChevronDown, ChevronRight, ImagePlus, Images, Play, Square, X } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import PlaygroundOutputPane from '@/components/playground/PlaygroundOutputPane.vue'
import PlaygroundMetricsBar from '@/components/playground/PlaygroundMetricsBar.vue'
import PlaygroundCodePanel from '@/components/playground/PlaygroundCodePanel.vue'
import PlaygroundSamplePicker from '@/components/playground/PlaygroundSamplePicker.vue'
import ImagePreviewDialog from '@/components/ImagePreviewDialog.vue'
import type { PlaygroundSampleSelection } from '@/components/playground/playground-sample-assets'
import { DEFAULT_CHAT_PROMPT } from '@/components/playground/playground-defaults'
import { fetchUrlAsFile } from '@/utils/fetchUrlAsFile'
import {
  buildChatMetricStats,
  chatMetricsHaveMeasurement,
} from '@/components/playground/playground-metric-stats'
import { MAX_TOKENS_UPPER_BOUND, usePlaygroundChat } from '@/composables/usePlaygroundChat'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import type { PlaygroundGatewayContext } from '@/components/playground/playground-gateway-context'

const props = defineProps<{
  model: PlaygroundModel
  gatewayContext: PlaygroundGatewayContext | null
  codeExampleGatewayBaseUrl: string | null
}>()

const { outputText, reasoningText, metrics, isStreaming, errorMessage, runPrompt, cancelStream } =
  usePlaygroundChat()

const systemPrompt = ref('')
const systemPromptOpen = ref(false)
const promptText = ref(DEFAULT_CHAT_PROMPT)
const maxTokensText = ref('')
const temperatureText = ref('')
// Deltas as they arrive (on, the default) or one complete answer (off). Reset
// with the panel's other parameters on a model switch, exactly like the
// max_tokens and temperature fields beside it.
const streamResponses = ref(true)
const imagePreviewRef = ref<InstanceType<typeof ImagePreviewDialog> | null>(null)

/** Enlarge a pending attachment: the thumbnail below the prompt opens the
 *  reusable image preview instead of leaving the operator squinting at 56px. */
function openImagePreview(source: string): void {
  imagePreviewRef.value?.openDialog(source, 'Attached image')
}
const pendingImages = ref<string[]>([])
const imageFileInput = ref<HTMLInputElement | null>(null)
const samplePickerOpen = ref(false)
const promptInput = ref<HTMLTextAreaElement | null>(null)

const chatStats = computed(() => buildChatMetricStats(metrics.value))
const hasAnyMeasurement = computed(() => chatMetricsHaveMeasurement(metrics.value))
const canRun = computed(
  () => !isStreaming.value && promptText.value.trim() !== '' && props.gatewayContext !== null,
)

// null = not set (the parameter is then omitted from the request entirely);
// NaN/out-of-range values are rejected at run time, never silently dropped.
const parsedMaxTokens = computed<number | null>(() => {
  const text = maxTokensText.value.trim()
  return text === '' ? null : Number(text)
})
const parsedTemperature = computed<number | null>(() => {
  const text = temperatureText.value.trim()
  return text === '' ? null : Number(text)
})

function validateRequestParams(): boolean {
  const maxTokens = parsedMaxTokens.value
  if (
    maxTokens !== null &&
    (!Number.isInteger(maxTokens) || maxTokens < 1 || maxTokens > MAX_TOKENS_UPPER_BOUND)
  ) {
    toast.error(`max_tokens must be an integer between 1 and ${MAX_TOKENS_UPPER_BOUND}`)
    return false
  }
  const temperature = parsedTemperature.value
  if (temperature !== null && (!Number.isFinite(temperature) || temperature < 0 || temperature > 2)) {
    toast.error('temperature must be a number between 0 and 2')
    return false
  }
  return true
}

function onPromptEnterKey(event: KeyboardEvent): void {
  // Ctrl/Cmd+Enter runs; plain Enter inserts a newline.
  if (!event.ctrlKey && !event.metaKey) return
  event.preventDefault()
  runCurrentPrompt()
}

function runCurrentPrompt(): void {
  const text = promptText.value.trim()
  if (!text || isStreaming.value) return
  if (!validateRequestParams()) return
  if (props.gatewayContext === null) {
    toast.error('Select a gateway endpoint and API gateway key before running')
    return
  }
  void runPrompt(text, [...pendingImages.value], {
    gatewayBaseUrl: props.gatewayContext.endpoint.baseUrl,
    apiKey: props.gatewayContext.apiKey.key,
    model: props.model.aiModelId,
    systemPrompt: systemPrompt.value,
    maxTokens: parsedMaxTokens.value ?? undefined,
    temperature: parsedTemperature.value ?? undefined,
    stream: streamResponses.value,
  })
}

/**
 * Single intake for both the manual file input and the sample picker, so
 * a sample produces the same data-URI content part as a manual attach.
 */
function addPendingImageFile(file: File): void {
  if (!file.type.startsWith('image/')) {
    toast.error(`"${file.name}" is not an image file`)
    return
  }
  const fileReader = new FileReader()
  fileReader.onload = () => {
    if (typeof fileReader.result === 'string') pendingImages.value.push(fileReader.result)
  }
  fileReader.onerror = () => toast.error(`Failed to read "${file.name}"`)
  fileReader.readAsDataURL(file)
}

function onImageFilesSelected(event: Event): void {
  const input = event.target as HTMLInputElement
  for (const file of input.files ?? []) {
    addPendingImageFile(file)
  }
  input.value = '' // Allow re-selecting the same file.
}

/** Sample pick: fetch the image as a File so it flows through addPendingImageFile. */
async function onSampleSelected(sample: PlaygroundSampleSelection): Promise<void> {
  try {
    const file = await fetchUrlAsFile(sample.url, sample.filename, sample.mimeType)
    addPendingImageFile(file)
  } catch (err: unknown) {
    toast.error('Failed to load sample image', {
      description: err instanceof Error ? err.message : String(err),
    })
  }
}

// Errors surface twice by design: inline banner (verbatim detail, in the
// output pane) plus a toast so a scrolled-away failure is still noticed.
watch(errorMessage, (message) => {
  if (message) toast.error('Playground request failed', { description: message })
})

// Re-focus the prompt when streaming ends.
watch(isStreaming, (streamingNow, streamingBefore) => {
  if (streamingBefore && !streamingNow) promptInput.value?.focus()
})
</script>
