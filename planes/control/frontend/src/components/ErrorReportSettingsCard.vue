<!-- src/components/ErrorReportSettingsCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Bug class="h-5 w-5" />
        Error reports
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        Where the debugging material for a failure is kept, and how much room it may take.
        Empty means the default, 2 GiB under the plane's own data directory.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <div v-if="loading" class="flex items-center gap-2 text-sm text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" /> Loading...
      </div>
      <template v-else>
        <div class="space-y-2">
          <Label for="error-report-package-cap-gib">Control plane maximum package storage</Label>
          <div class="flex items-center gap-2">
            <Input
              id="error-report-package-cap-gib"
              v-model="packageCapGibibytes"
              data-testid="error-report-package-cap-gib"
              :placeholder="DEFAULT_CAP_GIBIBYTES"
            />
            <span class="text-sm text-muted-foreground">GiB</span>
          </div>
        </div>
        <div class="space-y-2">
          <Label for="inference-node-error-report-package-directory">
            Inference node folder
          </Label>
          <Input
            id="inference-node-error-report-package-directory"
            v-model="inferenceNodePackageDirectory"
            data-testid="inference-node-error-report-package-directory"
            :placeholder="DEFAULT_ERROR_REPORT_PACKAGE_DIRECTORY"
          />
        </div>
        <div class="space-y-2">
          <Label for="inference-node-error-report-package-cap-gib">
            Inference node maximum package storage
          </Label>
          <div class="flex items-center gap-2">
            <Input
              id="inference-node-error-report-package-cap-gib"
              v-model="inferenceNodePackageCapGibibytes"
              data-testid="inference-node-error-report-package-cap-gib"
              :placeholder="DEFAULT_CAP_GIBIBYTES"
            />
            <span class="text-sm text-muted-foreground">GiB</span>
          </div>
        </div>

        <!-- The control plane's refusal, or this card's own validation, complete and
             selectable. -->
        <ApiFailureMessage
          v-if="errorMessage !== null"
          :failure="errorMessage"
          data-testid="error-report-settings-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />

        <div class="flex flex-wrap items-center justify-end gap-2">
          <!-- Saving from fields the GET never actually populated would silently
               overwrite whatever the control plane already has stored. -->
          <span
            v-if="!loaded"
            data-testid="error-report-settings-blocked"
            class="text-xs text-muted-foreground"
          >The current settings could not be loaded, so saving is disabled to avoid overwriting them.</span>
          <Button
            data-testid="save-error-report-settings"
            :disabled="saving || !loaded"
            @click="save"
          >
            <Loader2 v-if="saving" class="h-4 w-4 mr-2 animate-spin" />
            Save error report settings
          </Button>
        </div>
      </template>
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Error reports" section: the package folder and the storage
 * cap, on the control plane and on every inference node.
 *
 * An empty field means the default, which is why the defaults are placeholders and
 * never values: typing the default in would store it, and the plane would stop
 * following its own default if that ever changed. Caps are edited in whole GiB, the
 * unit the design states the 2 GiB default in, and stored in bytes.
 *
 * The node values reach the nodes as `DesiredState.error_reports`; this card only talks
 * to the control plane.
 */
import { onMounted, ref } from 'vue'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { Bug, Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'
import {
  DEFAULT_ERROR_REPORT_PACKAGE_CAP_BYTES,
  DEFAULT_ERROR_REPORT_PACKAGE_DIRECTORY,
} from '@/utils/errorReports'

/** Mirrors the control-plane Pydantic settings model; null means "use the default". */
interface ErrorReportSettings {
  error_report_package_cap_bytes: number | null
  inference_node_error_report_package_directory: string | null
  inference_node_error_report_package_cap_bytes: number | null
}

const ERROR_REPORT_SETTINGS_PATH = '/api/config/error-reports'
const BYTES_PER_GIBIBYTE = 1024 ** 3
const INVALID_CAP_MESSAGE =
  'Maximum package storage must be a whole positive number of GiB, or empty for the default.'

/** A stored cap in bytes, as GiB. This form saves whole GiB, but the API takes any
 * positive number of bytes (PUT /api/config/error-reports), so a cap that is not a whole
 * number of GiB is shown with its decimals rather than rounded away.
 */
function gibibytesText(bytes: number | null): string {
  if (bytes === null) return ''
  return String(Number((bytes / BYTES_PER_GIBIBYTE).toFixed(2)))
}

const DEFAULT_CAP_GIBIBYTES = gibibytesText(DEFAULT_ERROR_REPORT_PACKAGE_CAP_BYTES)

const loading = ref(true)
const saving = ref(false)
// False until the GET actually returns; a failed load leaves the fields at their
// initial blanks, and saving those would overwrite whatever is really stored.
const loaded = ref(false)
const errorMessage = ref<ApiFailure | null>(null)
const packageCapGibibytes = ref('')
const inferenceNodePackageDirectory = ref('')
const inferenceNodePackageCapGibibytes = ref('')

function textOrNull(value: string): string | null {
  const trimmed = value.trim()
  return trimmed === '' ? null : trimmed
}

/** `undefined` means the operator typed something that is not a whole positive number
 * of GiB; the save then stops and says so rather than storing a guess.
 */
function bytesFromGibibytes(value: string): number | null | undefined {
  const trimmed = value.trim()
  if (trimmed === '') return null
  const gibibytes = Number(trimmed)
  if (!Number.isInteger(gibibytes) || gibibytes <= 0) return undefined
  return gibibytes * BYTES_PER_GIBIBYTE
}

function apply(settings: ErrorReportSettings): void {
  packageCapGibibytes.value = gibibytesText(settings.error_report_package_cap_bytes)
  inferenceNodePackageDirectory.value =
    settings.inference_node_error_report_package_directory ?? ''
  inferenceNodePackageCapGibibytes.value =
    gibibytesText(settings.inference_node_error_report_package_cap_bytes)
}

onMounted(async () => {
  try {
    const response = await axios.get<ErrorReportSettings>(ERROR_REPORT_SETTINGS_PATH)
    apply(response.data)
    loaded.value = true
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(
      error,
      'The control plane did not return the error report settings',
    )
  } finally {
    loading.value = false
  }
})

async function save(): Promise<void> {
  if (!loaded.value) return
  errorMessage.value = null
  const capBytes = bytesFromGibibytes(packageCapGibibytes.value)
  const inferenceNodeCapBytes = bytesFromGibibytes(inferenceNodePackageCapGibibytes.value)
  if (capBytes === undefined || inferenceNodeCapBytes === undefined) {
    errorMessage.value = localFailure(INVALID_CAP_MESSAGE)
    return
  }
  saving.value = true
  try {
    const response = await axios.put<ErrorReportSettings>(ERROR_REPORT_SETTINGS_PATH, {
      error_report_package_cap_bytes: capBytes,
      inference_node_error_report_package_directory:
        textOrNull(inferenceNodePackageDirectory.value),
      inference_node_error_report_package_cap_bytes: inferenceNodeCapBytes,
    })
    apply(response.data)
    toast.success('Error report settings saved.')
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(
      error,
      'The control plane did not accept the error report settings',
    )
  } finally {
    saving.value = false
  }
}
</script>
