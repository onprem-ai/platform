<template>
  <div class="grid gap-4 xl:grid-cols-2">
    <!-- Controls: audio file + optional language -->
    <div class="space-y-3">
      <input
        ref="audioFileInput"
        type="file"
        aria-label="Audio file"
        accept="audio/*"
        class="hidden"
        @change="onAudioFileSelected"
      />
      <div class="flex flex-wrap items-center gap-2">
        <Button
          type="button"
          variant="outline"
          size="sm"
          class="h-8"
          :disabled="isRunning"
          @click="audioFileInput?.click()"
        >
          <FileAudio class="mr-1.5 h-4 w-4" />
          Select audio file
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          class="h-8 text-muted-foreground"
          :disabled="isRunning"
          @click="samplePickerOpen = true"
        >
          <Music class="mr-1.5 h-4 w-4" />
          or pick a sample
        </Button>
        <span v-if="selectedAudioFile" class="text-xs text-muted-foreground">
          {{ selectedAudioFile.name }} ({{ formatSize(selectedAudioFile.size) }}<template
            v-if="audioDurationSeconds !== null"
          >, {{ audioDurationSeconds.toFixed(1) }}s</template>)
        </span>
      </div>
      <div
        v-if="fileSelectError"
        class="rounded-md border border-destructive/50 bg-destructive/10 px-3 py-2 text-xs text-destructive"
      >
        {{ fileSelectError }}
      </div>
      <!-- Mic recording is deliberately out of scope for this batch. -->
      <p class="text-xs text-muted-foreground">
        Microphone recording is not available yet -- upload an audio file.
      </p>

      <!-- The form's text fields: the smoke test's own, pre-filled and editable; a
           profile whose smoke test sends no form gets the optional language field. -->
      <div class="flex flex-wrap items-center gap-3">
        <label
          v-for="(field, index) in textFields"
          :key="`${index}-${field.name}`"
          class="flex items-center gap-1.5 text-xs text-muted-foreground"
        >
          {{ field.name }}{{ formParts === null ? ' (optional)' : '' }}
          <input
            v-model="field.value"
            type="text"
            :placeholder="formParts === null ? 'e.g. en, de' : undefined"
            :data-testid="`transcription-field-${field.name}`"
            class="h-7 w-32 rounded-md border border-input bg-background px-2 text-xs focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
          />
        </label>
      </div>

      <PlaygroundSmokeTestParts :parts="formParts" />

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
          title="Run transcription"
          :disabled="selectedAudioFile === null"
          @click="runTranscription"
        >
          <Play class="mr-1.5 h-4 w-4" />
          Run
        </Button>
      </div>
    </div>

    <!-- Output (transcript text -> Text tab, full JSON -> Code tab) + metrics -->
    <div class="space-y-3">
      <PlaygroundOutputPane
        :text-content="transcriptText"
        :code-content="responseText"
        :is-busy="isRunning"
        :error-message="errorMessage"
        default-tab="text"
        :empty-placeholder="`Transcribe an audio file with ${model.aiModelId}...`"
      />
      <PlaygroundMetricsBar :stats="transcriptionStats" :cancelled="runState.cancelled" />
    </div>

    <PlaygroundSamplePicker
      v-model:open="samplePickerOpen"
      :kinds="['audio']"
      @selected="onSampleSelected"
    />
  </div>
</template>

<script setup lang="ts">
/**
 * Transcription playground panel (whisper-style passthrough APIs): sends the
 * multipart request directly to the model's AI Gateway passthrough
 * API. When the deploy profile's smoke test sends a multipart form, the form's
 * text fields start from its parts and the operator's chosen file takes its file
 * part; the parts themselves are shown read-only. Metrics: elapsed + realtime factor (audio
 * duration read via the browser Audio API; shown as "-" when unreadable,
 * never a fake number).
 */
import { computed, ref, watch } from 'vue'
import { FileAudio, Music, Play, Square } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import PlaygroundOutputPane from '@/components/playground/PlaygroundOutputPane.vue'
import PlaygroundMetricsBar from '@/components/playground/PlaygroundMetricsBar.vue'
import PlaygroundSamplePicker from '@/components/playground/PlaygroundSamplePicker.vue'
import PlaygroundSmokeTestParts from '@/components/playground/PlaygroundSmokeTestParts.vue'
import type { PlaygroundSampleSelection } from '@/components/playground/playground-sample-assets'
import { DEFAULT_AUDIO_SAMPLE } from '@/components/playground/playground-defaults'
import { fetchUrlAsFile } from '@/utils/fetchUrlAsFile'
import {
  buildElapsedStat,
  buildRealtimeFactorStat,
} from '@/components/playground/playground-metric-stats'
import {
  usePlaygroundPassthroughRequest,
  type PlaygroundMultipartField,
} from '@/composables/usePlaygroundPassthroughRequest'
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

// Mirror of the backend limit (~50 MiB) so oversized files fail fast with a
// clear message; the backend's 413 remains the authoritative check.
const MAX_AUDIO_FILE_BYTES = 50 * 1024 * 1024

const {
  responseText,
  responseJson,
  runState,
  isRunning,
  errorMessage,
  postMultipartForm,
  cancelRequest,
} = usePlaygroundPassthroughRequest()

const audioFileInput = ref<HTMLInputElement | null>(null)
const selectedAudioFile = ref<File | null>(null)
/** null = the browser could not read the duration (codec not decodable etc.). */
const audioDurationSeconds = ref<number | null>(null)
const fileSelectError = ref<string | null>(null)
const samplePickerOpen = ref(false)

/** The smoke test's multipart form as the control plane renders it, part by part; null
 * when the profile's smoke test sends a JSON body. */
const formParts = computed(() => props.model.passthroughSmokeTest?.multipart ?? null)

/** The form's text fields the operator can edit: the smoke test's text parts with their
 * values, or, without a form, the optional language field, sent only when set. */
const textFields = ref<{ name: string; value: string }[]>(
  formParts.value === null
    ? [{ name: 'language', value: '' }]
    : formParts.value
        .filter((part) => part.file === null)
        .map((part) => ({ name: part.name, value: part.value ?? '' })),
)

/** Text tab shows the transcript when the upstream JSON carries one. */
const transcriptText = computed(() => {
  const body = responseJson.value
  if (body !== null && typeof body === 'object' && 'text' in body) {
    const transcript = (body as Record<string, unknown>).text
    if (typeof transcript === 'string') return transcript
  }
  return responseText.value
})

const transcriptionStats = computed(() => [
  buildElapsedStat(runState.value.elapsedMs, runState.value.isRunning || runState.value.elapsedMs > 0),
  buildRealtimeFactorStat(audioDurationSeconds.value, runState.value.elapsedMs),
])

/** Read the duration via the Audio API; resolves null when not decodable. */
function readAudioDurationSeconds(file: File): Promise<number | null> {
  return new Promise((resolve) => {
    const objectUrl = URL.createObjectURL(file)
    const audioProbe = new Audio()
    const settle = (duration: number | null) => {
      URL.revokeObjectURL(objectUrl)
      resolve(duration)
    }
    audioProbe.addEventListener('loadedmetadata', () => {
      settle(Number.isFinite(audioProbe.duration) ? audioProbe.duration : null)
    })
    audioProbe.addEventListener('error', () => settle(null))
    audioProbe.src = objectUrl
  })
}

/**
 * Single intake for both the manual file input and the sample picker, so
 * the size check, duration probe and multipart upload path stay identical.
 */
function applySelectedAudioFile(file: File): void {
  fileSelectError.value = null
  if (file.size > MAX_AUDIO_FILE_BYTES) {
    fileSelectError.value = `"${file.name}" is ${formatSize(file.size)} -- the limit is ${formatSize(MAX_AUDIO_FILE_BYTES)}.`
    return
  }
  selectedAudioFile.value = file
  audioDurationSeconds.value = null
  void readAudioDurationSeconds(file).then((duration) => {
    audioDurationSeconds.value = duration
  })
}

function onAudioFileSelected(event: Event): void {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = '' // Allow re-selecting the same file.
  if (!file) return
  applySelectedAudioFile(file)
}

/** Sample pick: fetch the wav as a File so it flows through applySelectedAudioFile. */
async function onSampleSelected(sample: PlaygroundSampleSelection): Promise<void> {
  try {
    const file = await fetchUrlAsFile(sample.url, sample.filename, sample.mimeType)
    applySelectedAudioFile(file)
  } catch (err: unknown) {
    fileSelectError.value = err instanceof Error ? err.message : String(err)
  }
}

// The panel opens with the bundled 6-second English speech chosen, so a first Run works.
// It loads in the background: a file the operator chose meanwhile is never replaced.
async function chooseDefaultAudioSample(): Promise<void> {
  try {
    const file = await fetchUrlAsFile(
      DEFAULT_AUDIO_SAMPLE.url,
      DEFAULT_AUDIO_SAMPLE.filename,
      DEFAULT_AUDIO_SAMPLE.mimeType,
    )
    if (selectedAudioFile.value === null) applySelectedAudioFile(file)
  } catch (err: unknown) {
    if (selectedAudioFile.value === null) {
      fileSelectError.value = err instanceof Error ? err.message : String(err)
    }
  }
}
void chooseDefaultAudioSample()

function runTranscription(): void {
  const file = selectedAudioFile.value
  if (!file || isRunning.value) return
  const smokeTestPath = props.model.passthroughSmokeTest?.path
  if (props.gatewayContext === null || !smokeTestPath) {
    toast.error('Select a gateway endpoint and key, and ensure the model has a passthrough API')
    return
  }
  const requestUrl = buildPassthroughRequestUrl(props.gatewayContext, smokeTestPath)
  void postMultipartForm(requestUrl, props.gatewayContext.apiKey.key, formFields(file))
}

/**
 * The form the run sends. With the smoke test's form: its parts in their order, each
 * text part with the value the operator left in its field, and its file part with the
 * file the operator chose (the profile's sample file stays in the control plane).
 * Without one: the model name, the chosen file, and the language when set.
 */
function formFields(file: File): PlaygroundMultipartField[] {
  const parts = formParts.value
  if (parts === null) {
    const language = textFields.value[0]?.value.trim() ?? ''
    return [
      { name: 'model', value: props.model.aiModelId },
      { name: 'file', file },
      ...(language !== '' ? [{ name: 'language', value: language }] : []),
    ]
  }
  let textIndex = 0
  return parts.map((part): PlaygroundMultipartField => {
    if (part.file !== null) return { name: part.name, file }
    const field = textFields.value[textIndex]
    textIndex += 1
    return { name: part.name, value: field?.value ?? '' }
  })
}

// Errors surface twice by design: inline banner (verbatim detail, in the
// output pane) plus a toast so a scrolled-away failure is still noticed.
watch(errorMessage, (message) => {
  if (message) toast.error('Playground request failed', { description: message })
})
</script>
