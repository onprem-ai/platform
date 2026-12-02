<template>
  <div class="grid gap-4 xl:grid-cols-2">
    <!-- Controls: one query, the texts to rank, and the vector length -->
    <div class="space-y-3">
      <p class="font-mono text-xs text-muted-foreground">POST /v1/embeddings</p>

      <div class="space-y-1">
        <label class="text-xs font-medium text-muted-foreground" for="playground-embeddings-query">
          Query
        </label>
        <Textarea
          id="playground-embeddings-query"
          v-model="queryText"
          rows="2"
          class="font-mono text-xs"
          :disabled="isRunning"
          placeholder="The text the others are compared with"
        />
      </div>

      <div class="space-y-1">
        <label class="text-xs font-medium text-muted-foreground" for="playground-embeddings-texts">
          Texts to compare, one per line
        </label>
        <Textarea
          id="playground-embeddings-texts"
          v-model="textsField"
          rows="6"
          class="font-mono text-xs"
          :disabled="isRunning"
          placeholder="One text per line"
        />
        <p class="text-xs text-muted-foreground">
          The model's own task prefixes, when it has them, are typed into the texts as they are.
        </p>
      </div>

      <div class="flex flex-wrap items-center gap-2">
        <label class="text-xs font-medium text-muted-foreground" for="playground-embeddings-dimensions">
          Dimensions
        </label>
        <select
          id="playground-embeddings-dimensions"
          v-model="dimensionsChoice"
          class="control h-8 px-2 text-xs"
          :disabled="isRunning"
          title="Ask for a shorter vector; only models trained for it (Matryoshka) accept a value"
        >
          <option value="">Model's own</option>
          <option v-for="dimensions in DIMENSION_CHOICES" :key="dimensions" :value="String(dimensions)">
            {{ dimensions }}
          </option>
        </select>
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
        <Button v-else type="button" class="ml-auto" title="Run" @click="runEmbeddingsRequest">
          <Play class="mr-1.5 h-4 w-4" />
          Run
        </Button>
      </div>
    </div>

    <!-- Result: texts ranked by cosine similarity to the query, then the raw answer -->
    <div class="space-y-3">
      <PlaygroundErrorMessage v-if="errorMessage" :message="errorMessage" />

      <div class="rounded-md border">
        <div class="flex items-center justify-between border-b px-3 py-2">
          <span class="text-xs font-medium">Similarity to the query</span>
          <span class="text-xs text-muted-foreground">{{ resultSummary }}</span>
        </div>
        <div v-if="isRunning" class="flex h-24 items-center justify-center">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Running" />
        </div>
        <p v-else-if="embeddingsResult === null" class="px-3 py-6 text-center text-xs text-muted-foreground">
          Run the request against {{ model.aiModelId }} to rank the texts.
        </p>
        <ol v-else class="divide-y">
          <li
            v-for="(rankedText, rank) in embeddingsResult.rankedTexts"
            :key="rankedText.textIndex"
            class="flex items-center gap-3 px-3 py-2"
          >
            <span class="w-5 text-right font-mono text-xs text-muted-foreground">{{ rank + 1 }}</span>
            <div class="h-1.5 w-20 flex-shrink-0 overflow-hidden rounded bg-muted" aria-hidden="true">
              <div class="h-full bg-primary" :style="{ width: similarityBarWidth(rankedText.similarity) }" />
            </div>
            <span class="w-14 flex-shrink-0 font-mono text-xs tabular-nums">
              {{ rankedText.similarity.toFixed(4) }}
            </span>
            <span class="min-w-0 truncate text-xs" :title="rankedText.text">{{ rankedText.text }}</span>
          </li>
        </ol>
        <p
          v-if="embeddingsResult !== null && !isRunning"
          class="border-t px-3 py-2 font-mono text-[11px] text-muted-foreground"
          :title="'The first values of the query\'s vector'"
        >
          query [{{ embeddingsResult.queryVectorHead.map((component) => component.toFixed(4)).join(', ') }}, ...]
        </p>
      </div>

      <PlaygroundMetricsBar :stats="embeddingsStats" :cancelled="runState.cancelled" />

      <details class="rounded-md border">
        <summary class="cursor-pointer px-3 py-2 text-xs font-medium">Raw answer</summary>
        <pre class="max-h-72 overflow-auto border-t p-3 font-mono text-[11px]">{{ responseText || 'N/A' }}</pre>
      </details>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * Embedding playground panel: sends one query and a list of texts to the API gateway's
 * `POST /v1/embeddings` in one request, then ranks the texts by cosine similarity to
 * the query, the way a search over embeddings would. The raw answer stays one click
 * away. The request goes to the endpoint and key selected on the Playground page.
 */
import { computed, ref, watch } from 'vue'
import { Loader2, Play, Square } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import { Textarea } from '@/components/ui/textarea'
import PlaygroundMetricsBar from '@/components/playground/PlaygroundMetricsBar.vue'
import PlaygroundErrorMessage from '@/components/playground/PlaygroundErrorMessage.vue'
import { buildElapsedStat, type MetricStat } from '@/components/playground/playground-metric-stats'
import {
  buildEmbeddingsRequestBody,
  readEmbeddingsResult,
  splitTexts,
  type EmbeddingsResult,
} from '@/components/playground/playground-embeddings'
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

/** The vector lengths offered; a model not trained for shorter vectors refuses them. */
const DIMENSION_CHOICES = [1024, 768, 512, 256, 128] as const

const EXAMPLE_QUERY = 'What causes the northern lights?'
const EXAMPLE_TEXTS = [
  'The northern lights are caused by charged particles from the sun hitting the atmosphere.',
  'Zurich is the largest city in Switzerland.',
  'Die Polarlichter entstehen, wenn Teilchen des Sonnenwinds auf die Atmosphaere treffen.',
  'A heat pump moves heat from a cold place to a warm place.',
].join('\n')

const { responseText, responseJson, runState, isRunning, errorMessage, postPassthroughJson, cancelRequest } =
  usePlaygroundPassthroughRequest()

const queryText = ref(EXAMPLE_QUERY)
const textsField = ref(EXAMPLE_TEXTS)
const dimensionsChoice = ref('')

/** The texts of the request whose answer is shown, in the order sent. */
const sentTexts = ref<string[]>([])
const embeddingsResult = ref<EmbeddingsResult | null>(null)

const resultSummary = computed(() => {
  if (embeddingsResult.value === null) return 'N/A'
  return `${embeddingsResult.value.rankedTexts.length} texts, ${embeddingsResult.value.dimension} dimensions`
})

const embeddingsStats = computed<MetricStat[]>(() => {
  const hasMeasurement = runState.value.isRunning || runState.value.elapsedMs > 0
  const promptTokens = embeddingsResult.value?.usage?.prompt_tokens ?? null
  return [
    buildElapsedStat(runState.value.elapsedMs, hasMeasurement),
    {
      label: 'tokens in',
      value: promptTokens === null ? '--' : String(promptTokens),
      title: 'Input tokens of the request, as the model counted them',
    },
    {
      label: 'dims',
      value: embeddingsResult.value === null ? '--' : String(embeddingsResult.value.dimension),
      title: 'Length of the returned vectors',
    },
  ]
})

/** Cosine similarity runs from -1 to 1; the bar shows it from 0 to full width. */
function similarityBarWidth(similarity: number): string {
  const clamped = Math.min(1, Math.max(-1, similarity))
  return `${Math.round(((clamped + 1) / 2) * 100)}%`
}

function runEmbeddingsRequest(): void {
  if (isRunning.value) return
  const query = queryText.value.trim()
  const texts = splitTexts(textsField.value)
  if (query === '' || texts.length === 0) {
    toast.error('Type a query and at least one text to compare')
    return
  }
  if (props.gatewayContext === null) {
    toast.error('Select a gateway endpoint and key')
    return
  }
  const dimensions = dimensionsChoice.value === '' ? null : Number(dimensionsChoice.value)
  sentTexts.value = texts
  embeddingsResult.value = null
  void postPassthroughJson(
    buildPassthroughRequestUrl(props.gatewayContext, '/v1/embeddings'),
    props.gatewayContext.apiKey.key,
    { ...buildEmbeddingsRequestBody(props.model.aiModelId, query, texts, dimensions) },
  )
}

// A finished request with an answer: rank the texts, or say why the answer cannot be read.
watch(responseJson, (answer) => {
  if (answer === null) return
  try {
    embeddingsResult.value = readEmbeddingsResult(answer, sentTexts.value)
  } catch (err: unknown) {
    errorMessage.value = err instanceof Error ? err.message : String(err)
  }
})

// Errors surface twice by design, as on the other panels: inline (verbatim) and a toast.
watch(errorMessage, (message) => {
  if (message) toast.error('Playground request failed', { description: message })
})
</script>
