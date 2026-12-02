<template>
  <!-- Diffusers model without a smoke test request: an explicit state, never an empty editor -->
  <div
    v-if="!passthroughSmokeTest"
    class="rounded-md border border-dashed p-6 text-sm text-muted-foreground"
  >
    <p class="font-medium text-foreground">No request example available for this model</p>
    <p class="mt-1">
      The deploy profile of <code class="font-mono text-xs">{{ model.aiModelId }}</code>
      declares no smoke test request for its passthrough API, so the playground has no
      example to pre-fill. The profile's publisher adds one under
      <code class="font-mono text-xs">api.passthrough[].smoke_test</code>.
    </p>
  </div>

  <div v-else class="grid gap-4 xl:grid-cols-2">
    <!-- Controls: prompt + size -->
    <div class="space-y-3">
      <div class="flex items-center justify-between">
        <p class="font-mono text-xs text-muted-foreground">{{ passthroughSmokeTest.method }} {{ passthroughSmokeTest.path }}</p>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          class="h-7 shrink-0 text-xs text-muted-foreground"
          @click="examplePickerOpen = true"
        >
          <BookOpen class="mr-1.5 h-3.5 w-3.5" />
          Examples
        </Button>
      </div>

      <textarea
        v-model="prompt"
        rows="4"
        placeholder="Describe the image to generate..."
        class="w-full resize-none rounded-md border border-input bg-background p-3 text-sm placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
      />

      <!-- A smoke test that sends a multipart form: this panel sends JSON, so the form
           is shown as it is, read-only. -->
      <PlaygroundSmokeTestParts :parts="passthroughSmokeTest.multipart" />

      <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
        size
        <select
          v-model="size"
          class="h-7 rounded-md border border-input bg-background px-2 text-xs focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
        >
          <option v-for="option in SUPPORTED_SIZES" :key="option" :value="option">
            {{ option }}
          </option>
        </select>
      </label>

      <div class="flex items-center">
        <Button
          v-if="isRunning"
          type="button"
          variant="outline"
          class="ml-auto"
          title="Cancel the running request"
          @click="cancelRequest"
        >
          <Square class="mr-1.5 h-4 w-4 fill-current" />
          Cancel
        </Button>
        <Button
          v-else
          type="button"
          class="ml-auto"
          title="Generate"
          @click="runGeneration"
        >
          <Play class="mr-1.5 h-4 w-4" />
          Generate
        </Button>
      </div>
    </div>

    <!-- Output: image preview + raw JSON/error (shared pane) + elapsed metrics -->
    <div class="space-y-3">
      <div class="overflow-hidden rounded-md border">
        <img
          v-if="imageDataUrl"
          :src="imageDataUrl"
          alt="Generated image"
          class="w-full object-contain"
        />
        <div
          v-else
          class="flex h-[45vh] min-h-[240px] items-center justify-center text-sm text-muted-foreground"
        >
          {{ isRunning ? 'Generating...' : 'Generated image appears here...' }}
        </div>
      </div>
      <PlaygroundOutputPane
        :text-content="responseText"
        :is-busy="isRunning"
        :error-message="errorMessage"
        default-tab="code"
        :empty-placeholder="`Run the request against ${model.aiModelId}...`"
      />
      <PlaygroundMetricsBar :stats="elapsedStats" :cancelled="runState.cancelled" />
    </div>
  </div>

  <PlaygroundExamplePromptsPicker
    v-model:open="examplePickerOpen"
    @selected="prompt = $event"
  />
</template>

<script setup lang="ts">
/**
 * Image-generation playground panel (diffusers text-to-image models): the
 * deploy profile's passthrough smoke test request body pre-fills the default size; the browser
 * POSTs directly to the model's AI Gateway passthrough API and renders
 * the OpenAI-compatible {data: [{b64_json | url}]} response as an <img>. No file/sample-picker
 * machinery -- this is pure text-to-image, no input file involved.
 * response_format is hardcoded to b64_json: both known servers
 * (flux2-server, z-image-turbo-server) 400 on 'url'.
 */
import { computed, ref, watch } from 'vue'
import { BookOpen, Play, Square } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import PlaygroundOutputPane from '@/components/playground/PlaygroundOutputPane.vue'
import PlaygroundSmokeTestParts from '@/components/playground/PlaygroundSmokeTestParts.vue'
import PlaygroundMetricsBar from '@/components/playground/PlaygroundMetricsBar.vue'
import PlaygroundExamplePromptsPicker from '@/components/playground/PlaygroundExamplePromptsPicker.vue'
import { buildElapsedStat } from '@/components/playground/playground-metric-stats'
import { DEFAULT_IMAGE_PROMPT } from '@/components/playground/playground-defaults'
import { usePlaygroundPassthroughRequest } from '@/composables/usePlaygroundPassthroughRequest'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import {
  buildPassthroughRequestUrl,
  type PlaygroundGatewayContext,
} from '@/components/playground/playground-gateway-context'

const props = defineProps<{
  model: PlaygroundModel
  gatewayContext: PlaygroundGatewayContext | null
}>()

// Fixed by the known diffusers servers' own SUPPORTED_SIZES constant (the server.py of the
// onpremai/flux2-server and onpremai/z-image-turbo-server images) -- not something the
// deploy profile declares.
const SUPPORTED_SIZES = [
  '256x256',
  '512x512',
  '768x768',
  '1024x1024',
  '1024x1536',
  '1536x1024',
] as const

const { responseText, responseJson, runState, isRunning, errorMessage, postPassthroughJson, cancelRequest } =
  usePlaygroundPassthroughRequest()

const passthroughSmokeTest = computed(() => props.model.passthroughSmokeTest)

function initialSize(): string {
  const exampleSize = passthroughSmokeTest.value?.body?.size
  if (typeof exampleSize === 'string' && (SUPPORTED_SIZES as readonly string[]).includes(exampleSize)) {
    return exampleSize
  }
  return '1024x1024'
}

const prompt = ref(DEFAULT_IMAGE_PROMPT)
const size = ref<string>(initialSize())
const examplePickerOpen = ref(false)

const imageDataUrl = computed<string | null>(() => extractImageDataUrl(responseJson.value))

function extractImageDataUrl(json: unknown): string | null {
  if (json === null || typeof json !== 'object') return null
  const data = (json as { data?: unknown }).data
  if (!Array.isArray(data) || data.length === 0) return null
  const first = data[0] as { b64_json?: unknown; url?: unknown }
  if (typeof first.b64_json === 'string') return `data:image/png;base64,${first.b64_json}`
  if (typeof first.url === 'string') return first.url
  return null
}

const elapsedStats = computed(() => [
  buildElapsedStat(runState.value.elapsedMs, runState.value.isRunning || runState.value.elapsedMs > 0),
])

function runGeneration(): void {
  if (isRunning.value) return
  const trimmedPrompt = prompt.value.trim()
  if (trimmedPrompt === '') {
    toast.error('Enter a prompt before generating')
    return
  }
  const smokeTestPath = props.model.passthroughSmokeTest?.path
  if (props.gatewayContext === null || !smokeTestPath) {
    toast.error('Select a gateway endpoint and key, and ensure the model has a passthrough API')
    return
  }
  const requestUrl = buildPassthroughRequestUrl(props.gatewayContext, smokeTestPath)
  void postPassthroughJson(
    requestUrl,
    props.gatewayContext.apiKey.key,
    {
      prompt: trimmedPrompt,
      n: 1,
      size: size.value,
      response_format: 'b64_json',
    },
  )
}

// Errors surface twice by design: inline banner (verbatim detail, in the
// output pane) plus a toast so a scrolled-away failure is still noticed.
watch(errorMessage, (message) => {
  if (message) toast.error('Playground request failed', { description: message })
})
</script>
