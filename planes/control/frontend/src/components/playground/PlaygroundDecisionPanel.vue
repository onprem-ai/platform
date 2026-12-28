<template>
  <div class="grid gap-4 xl:grid-cols-2">
    <!-- Controls: one question of the Decisions API -->
    <div class="space-y-3">
      <p class="text-sm text-muted-foreground">
        Ask a typed question and get a calibrated probability for every answer
        (<code class="font-mono text-xs">POST /v1/decisions</code>).
      </p>

      <div class="space-y-1">
        <label class="text-xs font-medium text-muted-foreground" for="decision-question-type">
          Question type
        </label>
        <select
          id="decision-question-type"
          v-model="questionType"
          class="h-8 w-full rounded-md border border-input bg-transparent px-2 text-sm"
          :disabled="isRunning"
        >
          <option value="predicate">Yes or no (predicate)</option>
          <option value="choice">Choice</option>
          <option value="score">Score</option>
        </select>
      </div>

      <div class="space-y-1">
        <label class="text-xs font-medium text-muted-foreground" for="decision-input">Input</label>
        <Textarea id="decision-input" v-model="inputText" rows="4" :disabled="isRunning" />
      </div>

      <!-- Images: attached in order after the input text -->
      <div class="space-y-2">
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
            :disabled="isRunning || !model.visionCapable"
            :title="model.visionCapable ? 'Attach an image to the input' : 'This model takes text input only'"
            @click="imageFileInput?.click()"
          >
            <ImagePlus class="mr-1.5 h-4 w-4" />
            Attach image
          </Button>
          <span class="text-xs text-muted-foreground">
            {{ pendingImages.length === 0 ? 'No images' : `${pendingImages.length} image(s)` }}
          </span>
        </div>
        <div class="flex flex-wrap gap-2">
          <div v-for="(imageDataUri, imageIndex) in pendingImages" :key="imageIndex" class="relative">
            <img :src="imageDataUri" alt="Attached image" class="h-14 w-14 rounded border object-cover" />
            <button
              type="button"
              class="absolute -right-1 -top-1 rounded-full border bg-background p-0.5"
              title="Remove image"
              @click="pendingImages.splice(imageIndex, 1)"
            >
              <X class="h-3 w-3" />
            </button>
          </div>
        </div>
      </div>

      <div class="space-y-1">
        <label class="text-xs font-medium text-muted-foreground" for="decision-instructions">
          Question
        </label>
        <Input id="decision-instructions" v-model="instructions" :disabled="isRunning" />
      </div>

      <!-- Values or levels: always drawn, disabled for a yes-or-no question -->
      <div class="space-y-1">
        <label class="text-xs font-medium text-muted-foreground" for="decision-options">
          {{ questionType === 'score' ? 'Levels, low to high, one per line (2 to 6)' : 'Values, one per line (2 to 16)' }}
        </label>
        <Textarea
          id="decision-options"
          v-model="optionsText"
          rows="4"
          :disabled="isRunning || questionType === 'predicate'"
          :title="questionType === 'predicate' ? 'A yes or no question has no values' : undefined"
        />
      </div>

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
        <Button v-else type="button" class="ml-auto" title="Run" @click="runDecision">
          <Play class="mr-1.5 h-4 w-4" />
          Run
        </Button>
      </div>
    </div>

    <!-- Output: one bar per answer, the selected one highlighted; the raw JSON below -->
    <div class="space-y-3">
      <div class="rounded-md border p-3">
        <p class="mb-2 text-xs font-medium text-muted-foreground">Answer</p>
        <div v-if="isRunning" class="flex h-16 items-center justify-center">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" />
        </div>
        <p v-else-if="answerBars === null" class="text-sm text-muted-foreground">
          Run a question against {{ model.aiModelId }}.
        </p>
        <div v-else class="space-y-1.5">
          <div v-for="bar in answerBars" :key="bar.label" class="space-y-0.5">
            <div class="flex justify-between text-xs">
              <span :class="bar.selected ? 'font-semibold' : ''">{{ bar.label }}</span>
              <span class="font-mono">{{ (bar.probability * 100).toFixed(1) }} %</span>
            </div>
            <div class="h-2 w-full rounded bg-muted">
              <div
                class="h-2 rounded"
                :class="bar.selected ? 'bg-primary' : 'bg-primary/40'"
                :style="{ width: `${Math.max(bar.probability * 100, 0.5)}%` }"
              />
            </div>
          </div>
          <p v-if="scoreValue !== null" class="pt-1 text-xs text-muted-foreground">
            Score {{ scoreValue.toFixed(2) }} (expected level, from 0)
          </p>
        </div>
      </div>
      <PlaygroundOutputPane
        :text-content="responseText"
        :is-busy="isRunning"
        :error-message="errorMessage"
        default-tab="code"
        :empty-placeholder="`Run a question against ${model.aiModelId}...`"
      />
      <PlaygroundMetricsBar :stats="elapsedStats" :cancelled="runState.cancelled" />
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * The decision playground panel: one question of the OpenAI Decisions API
 * (`POST /v1/decisions`) to a model whose deploy profile declares decisions.
 * The API gateway builds the model's decision prompt and computes the
 * probabilities; the panel sends what the operator typed and draws the
 * answer the API returned, one bar per value or level.
 */
import { computed, ref, watch } from 'vue'
import { ImagePlus, Loader2, Play, Square, X } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import PlaygroundOutputPane from '@/components/playground/PlaygroundOutputPane.vue'
import PlaygroundMetricsBar from '@/components/playground/PlaygroundMetricsBar.vue'
import { buildElapsedStat } from '@/components/playground/playground-metric-stats'
import { usePlaygroundPassthroughRequest } from '@/composables/usePlaygroundPassthroughRequest'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import type { PlaygroundGatewayContext } from '@/components/playground/playground-gateway-context'
import {
  buildDecisionRequest,
  decisionAnswerBars,
  type DecisionQuestionType,
} from '@/components/playground/playground-decisions'

const props = defineProps<{
  model: PlaygroundModel
  gatewayContext: PlaygroundGatewayContext | null
}>()

const { responseText, responseJson, runState, isRunning, errorMessage, postPassthroughJson, cancelRequest } =
  usePlaygroundPassthroughRequest()

const questionType = ref<DecisionQuestionType>('choice')
const inputText = ref('Customer: my card was charged twice for one coffee.')
const instructions = ref('Which team should handle this?')
const optionsText = ref('billing\nshipping\ntech support')
const pendingImages = ref<string[]>([])
const imageFileInput = ref<HTMLInputElement | null>(null)

const elapsedStats = computed(() => [
  buildElapsedStat(runState.value.elapsedMs, runState.value.isRunning || runState.value.elapsedMs > 0),
])

const answerBars = computed(() => decisionAnswerBars(responseJson.value))
const scoreValue = computed(() => {
  const answers = (responseJson.value as { answers?: { type?: string; score?: number }[] } | null)?.answers
  const first = answers?.[0]
  return first?.type === 'score' && typeof first.score === 'number' ? first.score : null
})

function onImageFilesSelected(event: Event): void {
  const input = event.target as HTMLInputElement
  for (const file of Array.from(input.files ?? [])) {
    if (!file.type.startsWith('image/')) {
      toast.error(`"${file.name}" is not an image file`)
      continue
    }
    const fileReader = new FileReader()
    fileReader.onload = () => {
      if (typeof fileReader.result === 'string') pendingImages.value.push(fileReader.result)
    }
    fileReader.onerror = () => toast.error(`Failed to read "${file.name}"`)
    fileReader.readAsDataURL(file)
  }
  input.value = ''
}

function runDecision(): void {
  if (isRunning.value) return
  if (props.gatewayContext === null) {
    toast.error('Select a gateway endpoint and key first')
    return
  }
  const body = buildDecisionRequest({
    model: props.model.aiModelId,
    questionType: questionType.value,
    inputText: inputText.value,
    images: pendingImages.value,
    instructions: instructions.value,
    optionsText: optionsText.value,
  })
  const baseUrl = props.gatewayContext.endpoint.baseUrl.replace(/\/$/, '')
  void postPassthroughJson(`${baseUrl}/v1/decisions`, props.gatewayContext.apiKey.key, body)
}

// The API's refusal reaches the operator twice: in the output pane and as a toast.
watch(errorMessage, (message) => {
  if (message) toast.error('Decision request failed', { description: message })
})
</script>
