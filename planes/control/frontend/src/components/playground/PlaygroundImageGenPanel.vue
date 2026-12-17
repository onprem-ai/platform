<template>
  <!-- An image model without an endpoint to call: an explicit state, never an empty editor -->
  <div
    v-if="paths.generationsPath === null"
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
    <!-- Controls: mode, prompt, references, size, seed, extra fields -->
    <div class="space-y-3">
      <div class="flex items-center justify-between gap-2">
        <div class="inline-flex rounded-md border p-0.5" role="group" aria-label="Request kind">
          <Button
            type="button"
            size="sm"
            :variant="mode === 'generate' ? 'secondary' : 'ghost'"
            class="h-7 text-xs"
            :aria-pressed="mode === 'generate'"
            @click="mode = 'generate'"
          >
            Generate
          </Button>
          <Button
            type="button"
            size="sm"
            :variant="mode === 'edit' ? 'secondary' : 'ghost'"
            class="h-7 text-xs"
            :aria-pressed="mode === 'edit'"
            :disabled="paths.editsPath === null"
            :title="paths.editsPath === null ? EDIT_UNAVAILABLE_REASON : 'Edit reference images'"
            @click="mode = 'edit'"
          >
            Edit
          </Button>
          <span
            class="ml-1 inline-flex items-center text-muted-foreground"
            :title="editInfo"
            role="img"
            :aria-label="editInfo"
          >
            <Info class="h-3.5 w-3.5" />
          </span>
        </div>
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

      <p class="font-mono text-xs text-muted-foreground">POST {{ requestPath }}</p>

      <textarea
        v-model="prompt"
        rows="4"
        aria-label="Prompt"
        :placeholder="mode === 'edit' ? 'Describe the change to make...' : 'Describe the image to generate...'"
        class="w-full resize-none rounded-md border border-input bg-background p-3 text-sm placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
      />

      <!-- Reference images: drawn in both modes, used by Edit only -->
      <div class="space-y-1.5">
        <label class="flex items-center gap-2 text-xs text-muted-foreground">
          Reference images
          <input
            type="file"
            accept="image/*"
            multiple
            :disabled="mode !== 'edit'"
            class="text-xs file:mr-2 file:rounded file:border file:border-input file:bg-background file:px-2 file:py-0.5 file:text-xs"
            @change="onReferencesChosen"
          />
        </label>
        <p class="text-xs text-muted-foreground">
          {{ referenceSummary }}
        </p>
      </div>

      <div class="flex flex-wrap items-center gap-3">
        <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
          size
          <input
            v-model="size"
            list="playground-image-sizes"
            aria-label="Image size"
            class="h-7 w-28 rounded-md border border-input bg-background px-2 text-xs focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
          />
          <datalist id="playground-image-sizes">
            <option v-for="option in SUGGESTED_IMAGE_SIZES" :key="option" :value="option" />
          </datalist>
        </label>
        <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
          seed
          <input
            v-model="seed"
            inputmode="numeric"
            placeholder="random"
            aria-label="Seed"
            class="h-7 w-24 rounded-md border border-input bg-background px-2 text-xs focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
          />
        </label>
      </div>

      <label class="block space-y-1 text-xs text-muted-foreground">
        <span>Extra fields, sent with every request (from the model's example request)</span>
        <textarea
          v-model="extraFieldsText"
          rows="3"
          spellcheck="false"
          aria-label="Extra fields as JSON"
          class="w-full resize-y rounded-md border border-input bg-background p-2 font-mono text-xs focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
        />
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
          data-testid="playground-image-run"
          :title="mode === 'edit' ? 'Edit' : 'Generate'"
          @click="runRequest"
        >
          <Play class="mr-1.5 h-4 w-4" />
          {{ mode === 'edit' ? 'Edit' : 'Generate' }}
        </Button>
      </div>
    </div>

    <!-- Output: image preview + the prompt the model received + raw JSON/error + elapsed -->
    <div class="space-y-3">
      <div class="overflow-hidden rounded-md border">
        <img
          v-if="imageUrl"
          :src="imageUrl"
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
      <p class="text-xs text-muted-foreground">
        <span class="font-medium text-foreground">Prompt the model received:</span>
        {{ revisedPrompt ?? '-' }}
      </p>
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
 * Image playground panel for models that speak the OpenAI Images API: it generates
 * (`POST .../v1/images/generations`, JSON) and, when the deploy profile declares the
 * endpoint, edits reference images (`POST .../v1/images/edits`, multipart, one `image`
 * part per reference). The paths, the default size and the extra fields come from the
 * deploy profile (playground-image-requests.ts). The browser posts directly to the
 * model's API gateway passthrough API and shows the answer's first image.
 * response_format is always b64_json: servers without a persistent output directory
 * refuse 'url'.
 */
import { computed, ref, watch } from 'vue'
import { BookOpen, Info, Play, Square } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import PlaygroundOutputPane from '@/components/playground/PlaygroundOutputPane.vue'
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
import {
  MAX_REFERENCE_IMAGES,
  SUGGESTED_IMAGE_SIZES,
  buildEditFields,
  buildGenerationBody,
  extraFieldsOfExample,
  imageApiPaths,
  imageUrlOfAnswer,
  initialImageSize,
  isImageSize,
  parseExtraFields,
  revisedPromptOfAnswer,
} from '@/components/playground/playground-image-requests'

const props = defineProps<{
  model: PlaygroundModel
  gatewayContext: PlaygroundGatewayContext | null
}>()

const EDIT_UNAVAILABLE_REASON =
  "This model's deploy profile declares no POST /v1/images/edits endpoint, so it cannot edit images."

const { responseText, responseJson, runState, isRunning, errorMessage, postPassthroughJson, postMultipartForm, cancelRequest } =
  usePlaygroundPassthroughRequest()

const paths = computed(() => imageApiPaths(props.model))

const mode = ref<'generate' | 'edit'>('generate')
const prompt = ref(DEFAULT_IMAGE_PROMPT)
const size = ref<string>(initialImageSize(props.model))
const seed = ref('')
const extraFieldsText = ref(extraFieldsOfExample(props.model))
const references = ref<File[]>([])
const examplePickerOpen = ref(false)

const editInfo = computed(() =>
  paths.value.editsPath === null
    ? EDIT_UNAVAILABLE_REASON
    : `Edit sends 1 to ${MAX_REFERENCE_IMAGES} reference images to POST ${paths.value.editsPath}.`,
)

const requestPath = computed(() =>
  mode.value === 'edit' ? paths.value.editsPath : paths.value.generationsPath,
)

const referenceSummary = computed(() => {
  if (mode.value !== 'edit') return 'Used in Edit mode: 1 to 10 images the edit starts from.'
  if (references.value.length === 0) return 'No reference image chosen yet.'
  return references.value.map((file) => file.name).join(', ')
})

const imageUrl = computed(() => imageUrlOfAnswer(responseJson.value))
const revisedPrompt = computed(() => revisedPromptOfAnswer(responseJson.value))

const elapsedStats = computed(() => [
  buildElapsedStat(runState.value.elapsedMs, runState.value.isRunning || runState.value.elapsedMs > 0),
])

function onReferencesChosen(event: Event): void {
  const files = Array.from((event.target as HTMLInputElement).files ?? [])
  if (files.length > MAX_REFERENCE_IMAGES) {
    toast.error(`Choose at most ${MAX_REFERENCE_IMAGES} reference images`, {
      description: `${files.length} were chosen; the first ${MAX_REFERENCE_IMAGES} are used.`,
    })
  }
  references.value = files.slice(0, MAX_REFERENCE_IMAGES)
}

function runRequest(): void {
  if (isRunning.value) return
  const trimmedPrompt = prompt.value.trim()
  if (trimmedPrompt === '') {
    toast.error('Enter a prompt before sending the request')
    return
  }
  if (!isImageSize(size.value.trim())) {
    toast.error('Enter the size as <width>x<height>, such as 1024x1024')
    return
  }
  if (seed.value.trim() !== '' && !/^\d+$/.test(seed.value.trim())) {
    toast.error('Enter the seed as a whole number, or leave it empty for a random one')
    return
  }
  const extra = parseExtraFields(extraFieldsText.value)
  if ('error' in extra) {
    toast.error('The request was not sent', { description: extra.error })
    return
  }
  const path = requestPath.value
  if (props.gatewayContext === null || path === null) {
    toast.error('Select a gateway endpoint and key, and ensure the model has a passthrough API')
    return
  }
  const input = {
    prompt: trimmedPrompt,
    size: size.value.trim(),
    seed: seed.value,
    extraFields: extra.fields,
  }
  const requestUrl = buildPassthroughRequestUrl(props.gatewayContext, path)
  if (mode.value === 'edit') {
    if (references.value.length === 0) {
      toast.error('Choose at least one reference image to edit')
      return
    }
    void postMultipartForm(requestUrl, props.gatewayContext.apiKey.key, buildEditFields(input, references.value))
    return
  }
  void postPassthroughJson(requestUrl, props.gatewayContext.apiKey.key, buildGenerationBody(input))
}

// Errors surface twice by design: inline banner (verbatim detail, in the
// output pane) plus a toast so a scrolled-away failure is still noticed.
watch(errorMessage, (message) => {
  if (message) toast.error('Playground request failed', { description: message })
})
</script>
