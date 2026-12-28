<template>
  <!-- Passthrough API without a smoke test request: an explicit state, never an empty editor -->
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
    <!-- Controls: file -> base64 into the smoke-test-shaped payload -->
    <div class="space-y-3">
      <p class="font-mono text-xs text-muted-foreground">{{ passthroughSmokeTest.method }} {{ passthroughSmokeTest.path }}</p>

      <input
        ref="documentFileInput"
        type="file"
        aria-label="Document"
        accept="image/*,application/pdf"
        class="hidden"
        @change="onDocumentFileSelected"
      />
      <div class="flex flex-wrap items-center gap-2">
        <Button
          type="button"
          variant="outline"
          size="sm"
          class="h-8"
          :disabled="isRunning"
          @click="documentFileInput?.click()"
        >
          <FileUp class="mr-1.5 h-4 w-4" />
          Attach image / PDF
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          class="h-8 text-muted-foreground"
          :disabled="isRunning"
          @click="samplePickerOpen = true"
        >
          <Images class="mr-1.5 h-4 w-4" />
          or pick a sample
        </Button>
        <span v-if="attachedFileName" class="text-xs text-muted-foreground">
          {{ attachedFileName }} ({{ formatSize(attachedFileSize) }}) -> payload "file" field
        </span>
      </div>
      <div
        v-if="fileAttachError"
        class="rounded-md border border-destructive/50 bg-destructive/10 px-3 py-2 text-xs text-destructive"
      >
        {{ fileAttachError }}
      </div>

      <div class="space-y-1">
        <div class="flex items-center justify-between">
          <label class="text-xs font-medium text-muted-foreground">
            Request payload (JSON, from the deploy profile's smoke test request)
          </label>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            class="h-6 px-2 text-xs text-muted-foreground"
            title="Restore the deploy profile's example payload"
            @click="resetPayloadToExample"
          >
            <RotateCcw class="mr-1 h-3 w-3" />
            Reset to example
          </Button>
        </div>
        <!-- CodeEditor is the repo's editable CodeMirror, highlighting JSON here. -->
        <div class="max-h-[40vh] overflow-y-auto">
          <CodeEditor v-model="payloadText" language="json" />
        </div>
      </div>

      <!-- A smoke test that sends a multipart form: this panel sends JSON, so the form
           is shown as it is, read-only. -->
      <PlaygroundSmokeTestParts :parts="passthroughSmokeTest.multipart" />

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
        <Button v-else type="button" class="ml-auto" title="Run" @click="runPassthroughRequest">
          <Play class="mr-1.5 h-4 w-4" />
          Run
        </Button>
      </div>
    </div>

    <!-- Output + elapsed-only metrics (passthrough APIs expose no token usage) -->
    <div class="space-y-3">
      <PlaygroundOutputPane
        :text-content="responseText"
        :is-busy="isRunning"
        :error-message="errorMessage"
        default-tab="code"
        :empty-placeholder="`Run the request against ${model.aiModelId}...`"
      />
      <PlaygroundMetricsBar :stats="elapsedStats" :cancelled="runState.cancelled" />
    </div>

    <PlaygroundSamplePicker
      v-model:open="samplePickerOpen"
      :kinds="['image', 'document']"
      @selected="onSampleSelected"
    />
  </div>
</template>

<script setup lang="ts">
/**
 * Passthrough-JSON playground panel (OCR-style models): the deploy profile's
 * passthrough smoke test request body pre-fills an editable JSON payload; an
 * attached image/PDF lands base64-encoded in the payload's top-level "file" field
 * (the PaddleX convention the OCR profiles' smoke tests follow -- see the
 * smoke_test in deployment-catalog's nvidia-rtx-pro-6000-blackwell/pp-ocrv6/ai-deploy.yaml).
 * The request is sent directly to the model's AI Gateway
 * passthrough path using the endpoint and key selected on the Playground page.
 */
import { computed, ref, watch } from 'vue'
import { FileUp, Images, Play, RotateCcw, Square } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import CodeEditor from '@/components/CodeEditor.vue'
import PlaygroundOutputPane from '@/components/playground/PlaygroundOutputPane.vue'
import PlaygroundMetricsBar from '@/components/playground/PlaygroundMetricsBar.vue'
import PlaygroundSamplePicker from '@/components/playground/PlaygroundSamplePicker.vue'
import PlaygroundSmokeTestParts from '@/components/playground/PlaygroundSmokeTestParts.vue'
import type { PlaygroundSampleSelection } from '@/components/playground/playground-sample-assets'
import { buildElapsedStat } from '@/components/playground/playground-metric-stats'
import { DEFAULT_DOCUMENT_SAMPLE } from '@/components/playground/playground-defaults'
import { fetchUrlAsFile } from '@/utils/fetchUrlAsFile'
import { usePlaygroundPassthroughRequest } from '@/composables/usePlaygroundPassthroughRequest'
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

const { responseText, runState, isRunning, errorMessage, postPassthroughJson, cancelRequest } =
  usePlaygroundPassthroughRequest()

const passthroughSmokeTest = computed(() => props.model.passthroughSmokeTest)

function examplePayloadJson(): string {
  return JSON.stringify(passthroughSmokeTest.value?.body ?? {}, null, 2)
}

const payloadText = ref(examplePayloadJson())
const documentFileInput = ref<HTMLInputElement | null>(null)
const attachedFileName = ref('')
const attachedFileSize = ref(0)
const fileAttachError = ref<string | null>(null)
const samplePickerOpen = ref(false)

const elapsedStats = computed(() => [
  buildElapsedStat(runState.value.elapsedMs, runState.value.isRunning || runState.value.elapsedMs > 0),
])

function resetPayloadToExample(): void {
  payloadText.value = examplePayloadJson()
  attachedFileName.value = ''
  attachedFileSize.value = 0
  fileAttachError.value = null
}

/** Parse the editor content; returns null (with a visible error) when invalid. */
function parsePayloadObject(): Record<string, unknown> | null {
  try {
    const parsed: unknown = JSON.parse(payloadText.value)
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      toast.error('The payload must be a JSON object')
      return null
    }
    return parsed as Record<string, unknown>
  } catch (err: unknown) {
    toast.error('The payload is not valid JSON', {
      description: err instanceof Error ? err.message : String(err),
    })
    return null
  }
}

/**
 * Single intake for both the manual file input and the sample picker, so
 * a sample lands base64-encoded in the payload "file" field exactly like
 * a manually attached document.
 */
function attachDocumentFile(file: File): void {
  fileAttachError.value = null
  const payload = parsePayloadObject()
  if (payload === null) return
  if (!('file' in payload)) {
    // PaddleX convention: file-based passthrough APIs carry the document in a
    // top-level "file" field. Fail loudly instead of guessing another field.
    fileAttachError.value =
      'The payload has no top-level "file" field to receive the base64 document. ' +
      'Add one, or edit the payload manually.'
    return
  }

  const fileReader = new FileReader()
  fileReader.onload = () => {
    if (typeof fileReader.result !== 'string') return
    // readAsDataURL yields "data:<mime>;base64,<data>"; the smoke test bodies
    // carry raw base64 without the data-URI prefix.
    const base64Data = fileReader.result.replace(/^data:[^;]*;base64,/, '')
    payload.file = base64Data
    // PaddleX requires fileType=0 for PDF and fileType=1 for images. Derive
    // this from the explicitly selected file MIME type so choosing the bundled
    // PDF sample cannot silently retain the image example's fileType=1.
    if (file.type === 'application/pdf') {
      payload.fileType = 0
    } else if (file.type.startsWith('image/')) {
      payload.fileType = 1
    } else {
      fileAttachError.value = `Unsupported document type "${file.type || 'unknown'}"`
      return
    }
    payloadText.value = JSON.stringify(payload, null, 2)
    attachedFileName.value = file.name
    attachedFileSize.value = file.size
  }
  fileReader.onerror = () => {
    fileAttachError.value = `Failed to read "${file.name}"`
  }
  fileReader.readAsDataURL(file)
}

function onDocumentFileSelected(event: Event): void {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = '' // Allow re-selecting the same file.
  if (!file) return
  attachDocumentFile(file)
}

/** Sample pick: fetch the asset as a File so it flows through attachDocumentFile. */
async function onSampleSelected(sample: PlaygroundSampleSelection): Promise<void> {
  try {
    const file = await fetchUrlAsFile(sample.url, sample.filename, sample.mimeType)
    attachDocumentFile(file)
  } catch (err: unknown) {
    fileAttachError.value = err instanceof Error ? err.message : String(err)
  }
}

// A document panel opens with the bundled invoice attached, so a first Run reads a real
// page instead of the smoke test's one-pixel image. Only a payload with a top-level
// "file" field takes a document; any other passthrough payload stays as the profile wrote
// it. It loads in the background: a document the operator attached meanwhile, or a payload
// they edited, is never replaced.
async function attachDefaultDocumentSample(): Promise<void> {
  const payloadAtOpen = payloadText.value
  try {
    const file = await fetchUrlAsFile(
      DEFAULT_DOCUMENT_SAMPLE.url,
      DEFAULT_DOCUMENT_SAMPLE.filename,
      DEFAULT_DOCUMENT_SAMPLE.mimeType,
    )
    if (attachedFileName.value === '' && payloadText.value === payloadAtOpen) attachDocumentFile(file)
  } catch (err: unknown) {
    if (attachedFileName.value === '') {
      fileAttachError.value = err instanceof Error ? err.message : String(err)
    }
  }
}
const examplePayload = passthroughSmokeTest.value?.body ?? null
if (examplePayload !== null && 'file' in examplePayload) {
  void attachDefaultDocumentSample()
}

function runPassthroughRequest(): void {
  if (isRunning.value) return
  const payload = parsePayloadObject()
  if (payload === null) return
  const smokeTestPath = props.model.passthroughSmokeTest?.path
  if (props.gatewayContext === null || !smokeTestPath) {
    toast.error('Select a gateway endpoint and key, and ensure the model has a passthrough API')
    return
  }
  const requestUrl = buildPassthroughRequestUrl(props.gatewayContext, smokeTestPath)
  void postPassthroughJson(
    requestUrl,
    props.gatewayContext.apiKey.key,
    payload,
  )
}

// Errors surface twice by design: inline banner (verbatim detail, in the
// output pane) plus a toast so a scrolled-away failure is still noticed.
watch(errorMessage, (message) => {
  if (message) toast.error('Playground request failed', { description: message })
})
</script>
