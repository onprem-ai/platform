<template>
  <div
    v-if="configurationError"
    class="rounded-md border border-destructive/50 bg-destructive/10 p-6 text-sm text-destructive"
  >
    <p class="font-medium">MiniMax H3 playground configuration is incomplete</p>
    <p class="mt-1 font-mono text-xs">{{ configurationError }}</p>
  </div>

  <div v-else class="grid gap-4 xl:grid-cols-2">
    <div class="space-y-4">
      <div class="flex items-center justify-between gap-3">
        <p class="font-mono text-xs text-muted-foreground">{{ passthroughSmokeTest?.method }} {{ passthroughSmokeTest?.path }}</p>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          class="h-7 shrink-0 text-xs text-muted-foreground"
          :disabled="isRunning"
          @click="examplePickerOpen = true"
        >
          <BookOpen class="mr-1.5 h-3.5 w-3.5" />
          Examples
        </Button>
      </div>

      <!-- A smoke test that sends a multipart form: this panel sends JSON, so the form
           is shown as it is, read-only. -->
      <PlaygroundSmokeTestParts :parts="passthroughSmokeTest?.multipart ?? null" />

      <div class="space-y-1.5">
        <label for="h3-prompt" class="text-xs font-medium text-muted-foreground">Prompt</label>
        <textarea
          id="h3-prompt"
          v-model="prompt"
          rows="6"
          :disabled="isRunning"
          placeholder="Describe the scene, motion, and synchronized sound..."
          class="w-full resize-y rounded-md border border-input bg-background p-3 text-sm placeholder:text-muted-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-60"
        />
      </div>

      <div class="grid grid-cols-2 gap-3 sm:grid-cols-3">
        <label class="space-y-1 text-xs text-muted-foreground">
          <span>Width</span>
          <Input
            v-model="widthText"
            type="number"
            min="32"
            max="2048"
            step="32"
            :disabled="isRunning"
          />
        </label>
        <label class="space-y-1 text-xs text-muted-foreground">
          <span>Height</span>
          <Input
            v-model="heightText"
            type="number"
            min="32"
            max="2048"
            step="32"
            :disabled="isRunning"
          />
        </label>
        <label class="space-y-1 text-xs text-muted-foreground">
          <span>Frames</span>
          <Input
            v-model="numFramesText"
            type="number"
            min="124"
            max="345"
            step="17"
            :disabled="isRunning"
          />
        </label>
        <label class="space-y-1 text-xs text-muted-foreground">
          <span>Sigma points</span>
          <Input
            v-model="numInferenceStepsText"
            type="number"
            min="2"
            max="100"
            step="1"
            :disabled="isRunning"
          />
        </label>
        <label class="space-y-1 text-xs text-muted-foreground">
          <span>Seed</span>
          <Input
            v-model="seedText"
            type="number"
            min="0"
            step="1"
            :disabled="isRunning"
          />
        </label>
        <div class="space-y-1 text-xs text-muted-foreground">
          <span>Output</span>
          <div class="flex h-9 items-center rounded-md border border-input px-3 font-mono text-xs">
            24 FPS + stereo audio
          </div>
        </div>
      </div>

      <p class="text-xs text-muted-foreground">
        Width and height must be multiples of 32. The released H3 checkpoint targets a
        768-pixel short edge and aspect ratios from 1:4 through 4:1; custom dimensions can
        change quality and VRAM use.
      </p>

      <div
        v-if="requestValidationError"
        class="rounded-md border border-destructive/50 bg-destructive/10 px-3 py-2 text-xs text-destructive"
      >
        {{ requestValidationError }}
      </div>

      <div class="flex items-center gap-2">
        <span class="text-xs text-muted-foreground">
          {{ durationLabel }}
        </span>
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
          title="Generate video"
          :disabled="requestValidationError !== null"
          @click="runGeneration"
        >
          <Play class="mr-1.5 h-4 w-4" />
          Generate video
        </Button>
      </div>
    </div>

    <div class="space-y-3">
      <PlaygroundErrorMessage v-if="errorMessage" :message="errorMessage" />

      <Tabs v-model="activeOutputTab" class="w-full">
        <div class="flex items-center justify-between gap-2">
          <TabsList class="grid w-48 grid-cols-2">
            <TabsTrigger value="video">Video</TabsTrigger>
            <TabsTrigger value="request">Request</TabsTrigger>
          </TabsList>
          <span v-if="isRunning" class="animate-pulse text-xs text-muted-foreground">
            Generating...
          </span>
        </div>

        <TabsContent value="video" class="mt-2">
          <div class="overflow-hidden rounded-md border bg-black/95">
            <video
              v-if="mediaUrl"
              :src="mediaUrl"
              controls
              playsinline
              class="h-[45vh] min-h-[240px] w-full object-contain"
            />
            <div
              v-else
              class="flex h-[45vh] min-h-[240px] items-center justify-center px-6 text-center text-sm text-muted-foreground"
            >
              {{ isRunning ? 'Generating video and synchronized audio...' : 'Generated MP4 appears here...' }}
            </div>
          </div>
          <div v-if="mediaUrl" class="mt-2 flex items-center justify-between gap-3">
            <span class="text-xs text-muted-foreground">
              {{ responseSummary }}
            </span>
            <Button as-child type="button" variant="outline" size="sm">
              <a :href="mediaUrl" download="minimax-h3.mp4">
                <Download class="mr-1.5 h-4 w-4" />
                Download MP4
              </a>
            </Button>
          </div>
        </TabsContent>

        <TabsContent value="request" class="mt-2 h-[45vh] min-h-[240px] overflow-y-auto">
          <CodeBlock :value="requestJson" />
        </TabsContent>
      </Tabs>

      <PlaygroundMetricsBar :stats="metricStats" :cancelled="runState.cancelled" />
    </div>
  </div>

  <PlaygroundExamplePromptsPicker
    v-model:open="examplePickerOpen"
    :prompts="PLAYGROUND_H3_VIDEO_PROMPTS"
    title="MiniMax H3 example prompts"
    description="Audiovisual T2VA prompts following MiniMax H3's official prompt structure. Pick one to fill the prompt field."
    @selected="prompt = $event"
  />
</template>

<script setup lang="ts">
/**
 * MiniMax H3's deployed API is custom: synchronous JSON POST /generate with a
 * raw MP4 response. It is not OpenAI/vLLM /v1/videos. No shipped deploy profile
 * selects this panel: the deploy profile format has no field that names a playground
 * panel, so the playground gives a model with a passthrough smoke test the
 * transcription, image-generation or passthrough-JSON panel by its capabilities. The
 * request it sends is the passthrough smoke test request's body.
 */
import { computed, ref, watch } from 'vue'
import { BookOpen, Download, Play, Square } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import CodeBlock from '@/components/CodeBlock.vue'
import PlaygroundErrorMessage from '@/components/playground/PlaygroundErrorMessage.vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import PlaygroundMetricsBar from '@/components/playground/PlaygroundMetricsBar.vue'
import PlaygroundSmokeTestParts from '@/components/playground/PlaygroundSmokeTestParts.vue'
import PlaygroundExamplePromptsPicker from '@/components/playground/PlaygroundExamplePromptsPicker.vue'
import { PLAYGROUND_H3_VIDEO_PROMPTS } from '@/components/playground/playground-h3-video-prompts'
import { buildElapsedStat, type MetricStat } from '@/components/playground/playground-metric-stats'
import { usePlaygroundBinaryRequest } from '@/composables/usePlaygroundBinaryRequest'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import {
  buildPassthroughRequestUrl,
  type PlaygroundGatewayContext,
} from '@/components/playground/playground-gateway-context'
import { formatSize } from '@/utils/formatSize'

const props = defineProps<{
  model: PlaygroundModel
  gatewayContext: PlaygroundGatewayContext | null
}>()

interface H3RequestBody extends Record<string, unknown> {
  prompt: string
  seed: number
  height: number
  width: number
  num_frames: number
  num_inference_steps: number
}

function readH3RequestBody(body: Record<string, unknown> | null | undefined): H3RequestBody | null {
  if (body === null || body === undefined) return null
  const requiredKeys: (keyof H3RequestBody)[] = [
    'prompt',
    'seed',
    'height',
    'width',
    'num_frames',
    'num_inference_steps',
  ]
  for (const key of requiredKeys) {
    if (!(key in body)) return null
  }
  if (typeof body.prompt !== 'string') return null
  for (const key of requiredKeys.filter((key) => key !== 'prompt')) {
    if (typeof body[key] !== 'number' || !Number.isInteger(body[key])) return null
  }
  return body as unknown as H3RequestBody
}

function parseInteger(value: string | number): number | null {
  const parsed = typeof value === 'number' ? value : Number(value)
  return Number.isInteger(parsed) ? parsed : null
}

const passthroughSmokeTest = computed(() => props.model.passthroughSmokeTest)
const initialRequest = readH3RequestBody(passthroughSmokeTest.value?.body)
const configurationError = initialRequest === null
  ? 'The smoke test request body (api.passthrough[].smoke_test.request.body) must explicitly provide prompt, seed, height, width, num_frames, and num_inference_steps.'
  : null

const prompt = ref(initialRequest?.prompt ?? '')
const seedText = ref<string | number>(initialRequest?.seed ?? '')
const heightText = ref<string | number>(initialRequest?.height ?? '')
const widthText = ref<string | number>(initialRequest?.width ?? '')
const numFramesText = ref<string | number>(initialRequest?.num_frames ?? '')
const numInferenceStepsText = ref<string | number>(initialRequest?.num_inference_steps ?? '')
const activeOutputTab = ref<'video' | 'request'>('video')
const examplePickerOpen = ref(false)

const {
  mediaUrl,
  responseMetadata,
  runState,
  isRunning,
  errorMessage,
  postPassthroughBinary,
  cancelRequest,
} = usePlaygroundBinaryRequest()

const requestPayload = computed<H3RequestBody | null>(() => {
  const seed = parseInteger(seedText.value)
  const height = parseInteger(heightText.value)
  const width = parseInteger(widthText.value)
  const numFrames = parseInteger(numFramesText.value)
  const numInferenceSteps = parseInteger(numInferenceStepsText.value)
  if (
    seed === null ||
    height === null ||
    width === null ||
    numFrames === null ||
    numInferenceSteps === null
  ) return null
  return {
    prompt: prompt.value.trim(),
    seed,
    height,
    width,
    num_frames: numFrames,
    num_inference_steps: numInferenceSteps,
  }
})

const requestValidationError = computed<string | null>(() => {
  const request = requestPayload.value
  if (request === null) return 'All numeric parameters must be explicit integers.'
  if (request.prompt === '') return 'Prompt is required.'
  if (request.seed < 0) return 'Seed must be non-negative.'
  if (request.width < 32 || request.width > 2048 || request.width % 32 !== 0) {
    return 'Width must be a multiple of 32 between 32 and 2048.'
  }
  if (request.height < 32 || request.height > 2048 || request.height % 32 !== 0) {
    return 'Height must be a multiple of 32 between 32 and 2048.'
  }
  if (request.num_frames < 124 || request.num_frames > 345 || (request.num_frames - 5) % 17 !== 0) {
    return 'Frames must satisfy 17*n+5 and be between 124 and 345.'
  }
  if (request.num_inference_steps < 2 || request.num_inference_steps > 100) {
    return 'Sigma points must be between 2 and 100.'
  }
  return null
})

const requestJson = computed(() => JSON.stringify(requestPayload.value ?? {}, null, 2))
const durationLabel = computed(() => {
  const frames = requestPayload.value?.num_frames
  return frames === undefined ? 'Duration unavailable' : `${(frames / 24).toFixed(3)} seconds at 24 FPS`
})
const responseSummary = computed(() => {
  const metadata = responseMetadata.value
  if (metadata === null) return ''
  const parts = [formatSize(metadata.contentLengthBytes)]
  if (metadata.generationTimeSeconds !== null) parts.push(`${metadata.generationTimeSeconds.toFixed(1)}s generation`)
  if (metadata.seed !== null) parts.push(`seed ${metadata.seed}`)
  return parts.join(' / ')
})
const metricStats = computed<MetricStat[]>(() => {
  const hasMeasurement = runState.value.isRunning || runState.value.elapsedMs > 0
  const stats = [buildElapsedStat(runState.value.elapsedMs, hasMeasurement)]
  const generationSeconds = responseMetadata.value?.generationTimeSeconds
  if (generationSeconds !== null && generationSeconds !== undefined) {
    stats.push({
      label: 'server generation',
      value: `${generationSeconds.toFixed(1)}s`,
      title: 'Generation time reported by the MiniMax H3 server',
    })
  }
  return stats
})

function runGeneration(): void {
  if (isRunning.value || requestValidationError.value !== null || requestPayload.value === null) return
  const smokeTestPath = props.model.passthroughSmokeTest?.path
  if (props.gatewayContext === null || !smokeTestPath) {
    toast.error('Select a gateway endpoint and key, and ensure the model has a passthrough API')
    return
  }
  activeOutputTab.value = 'video'
  const requestUrl = buildPassthroughRequestUrl(props.gatewayContext, smokeTestPath)
  void postPassthroughBinary(
    requestUrl,
    props.gatewayContext.apiKey.key,
    requestPayload.value,
    'video/mp4',
  )
}

watch(errorMessage, (message) => {
  if (message) toast.error('MiniMax H3 generation failed', { description: message })
})
</script>
