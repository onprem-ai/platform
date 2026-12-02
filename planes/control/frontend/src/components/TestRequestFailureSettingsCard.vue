<!-- src/components/TestRequestFailureSettingsCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <MessageSquareWarning class="h-5 w-5" />
        Test request failures
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        The status page keeps the error message of every failed test request, within these
        limits. Empty means the default, shown in the field.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <div v-if="loading" class="flex items-center gap-2 text-sm text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" /> Loading...
      </div>
      <template v-else>
        <div class="space-y-2">
          <Label for="test-request-failure-retention-days">Keep failures for</Label>
          <div class="flex items-center gap-2">
            <Input
              id="test-request-failure-retention-days"
              v-model="retentionDays"
              type="number"
              data-testid="test-request-failure-retention-days"
              :placeholder="placeholders.retentionDays"
            />
            <span class="text-sm text-muted-foreground">days</span>
          </div>
        </div>
        <div class="space-y-2">
          <Label for="test-request-failure-error-message-max-characters">
            Longest error message kept
          </Label>
          <div class="flex items-center gap-2">
            <Input
              id="test-request-failure-error-message-max-characters"
              v-model="errorMessageMaxCharacters"
              type="number"
              data-testid="test-request-failure-error-message-max-characters"
              :placeholder="placeholders.errorMessageMaxCharacters"
            />
            <span class="text-sm text-muted-foreground">characters</span>
          </div>
        </div>
        <div class="space-y-2">
          <Label for="test-request-failure-max-count">Failures kept in total</Label>
          <div class="flex items-center gap-2">
            <Input
              id="test-request-failure-max-count"
              v-model="maxCount"
              type="number"
              data-testid="test-request-failure-max-count"
              :placeholder="placeholders.maxCount"
            />
            <span class="text-sm text-muted-foreground">failures</span>
          </div>
        </div>
        <div class="space-y-2">
          <Label for="test-request-failure-max-count-per-routing-model">
            Failures kept per model
          </Label>
          <div class="flex items-center gap-2">
            <Input
              id="test-request-failure-max-count-per-routing-model"
              v-model="maxCountPerRoutingModel"
              type="number"
              data-testid="test-request-failure-max-count-per-routing-model"
              :placeholder="placeholders.maxCountPerRoutingModel"
            />
            <span class="text-sm text-muted-foreground">failures</span>
          </div>
        </div>

        <!-- The control plane's refusal, or this card's own validation, complete and
             selectable. -->
        <ApiFailureMessage
          v-if="errorMessage !== null"
          :failure="errorMessage"
          data-testid="test-request-failure-settings-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />

        <div class="flex flex-wrap items-center justify-end gap-2">
          <!-- Saving from fields the GET never actually populated would silently
               overwrite whatever the control plane already has stored. -->
          <span
            v-if="!loaded"
            data-testid="test-request-failure-settings-blocked"
            class="text-xs text-muted-foreground"
          >The current settings could not be loaded, so saving is disabled to avoid overwriting them.</span>
          <Button
            data-testid="save-test-request-failure-settings"
            :disabled="saving || !loaded"
            @click="save"
          >
            <Loader2 v-if="saving" class="h-4 w-4 mr-2 animate-spin" />
            Save test request failure settings
          </Button>
        </div>
      </template>
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Test request failures" section: how long, how long each,
 * and how many of the failed test requests' error messages the control plane keeps.
 *
 * An empty field means the default, which is why the defaults are placeholders and
 * never values: typing the default in would store it, and the control plane would stop
 * following its own default if that ever changed. The defaults come from the control
 * plane's answer (`default_*`), never from a copy here; the ranges and the per-model
 * versus total check are the control plane's too, and its refusal is shown as it came.
 */
import { onMounted, ref } from 'vue'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { MessageSquareWarning, Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'

/** Mirrors the control plane's `SmokeTestFailureSettingsView`; null means "use the
 * default", and the `default_*` fields are those defaults.
 */
interface TestRequestFailureSettings {
  smoke_test_failure_retention_days: number | null
  smoke_test_failure_error_message_max_characters: number | null
  smoke_test_failure_max_count: number | null
  smoke_test_failure_max_count_per_routing_model: number | null
  default_retention_days: number
  default_error_message_max_characters: number
  default_max_count: number
  default_max_count_per_routing_model: number
}

const TEST_REQUEST_FAILURE_SETTINGS_PATH = '/api/config/test-request-failures'
const NOT_A_WHOLE_NUMBER_MESSAGE =
  'Each limit must be a whole number, or empty for the default.'

const loading = ref(true)
const saving = ref(false)
// False until the GET actually returns; a failed load leaves the fields at their
// initial blanks, and saving those would overwrite whatever is really stored.
const loaded = ref(false)
const errorMessage = ref<ApiFailure | null>(null)
// An `<input type="number">` bound with v-model hands back a number once the operator
// types, and the empty string when the field is cleared.
const retentionDays = ref<string | number>('')
const errorMessageMaxCharacters = ref<string | number>('')
const maxCount = ref<string | number>('')
const maxCountPerRoutingModel = ref<string | number>('')
const placeholders = ref({
  retentionDays: '',
  errorMessageMaxCharacters: '',
  maxCount: '',
  maxCountPerRoutingModel: '',
})

function valueText(value: number | null): string {
  return value === null ? '' : String(value)
}

/** `undefined` means the operator typed something that is not a whole number; the save
 * then stops and says so rather than storing a guess. Whether the number is in range is
 * the control plane's answer.
 */
function numberOrNull(value: string | number): number | null | undefined {
  const trimmed = String(value).trim()
  if (trimmed === '') return null
  const parsed = Number(trimmed)
  if (!Number.isInteger(parsed)) return undefined
  return parsed
}

function apply(settings: TestRequestFailureSettings): void {
  retentionDays.value = valueText(settings.smoke_test_failure_retention_days)
  errorMessageMaxCharacters.value = valueText(
    settings.smoke_test_failure_error_message_max_characters,
  )
  maxCount.value = valueText(settings.smoke_test_failure_max_count)
  maxCountPerRoutingModel.value = valueText(
    settings.smoke_test_failure_max_count_per_routing_model,
  )
  placeholders.value = {
    retentionDays: String(settings.default_retention_days),
    errorMessageMaxCharacters: String(settings.default_error_message_max_characters),
    maxCount: String(settings.default_max_count),
    maxCountPerRoutingModel: String(settings.default_max_count_per_routing_model),
  }
}

onMounted(async () => {
  try {
    const response = await axios.get<TestRequestFailureSettings>(
      TEST_REQUEST_FAILURE_SETTINGS_PATH,
    )
    apply(response.data)
    loaded.value = true
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(
      error,
      'The control plane did not return the test request failure settings',
    )
  } finally {
    loading.value = false
  }
})

async function save(): Promise<void> {
  if (!loaded.value) return
  errorMessage.value = null
  const body = {
    smoke_test_failure_retention_days: numberOrNull(retentionDays.value),
    smoke_test_failure_error_message_max_characters: numberOrNull(
      errorMessageMaxCharacters.value,
    ),
    smoke_test_failure_max_count: numberOrNull(maxCount.value),
    smoke_test_failure_max_count_per_routing_model: numberOrNull(
      maxCountPerRoutingModel.value,
    ),
  }
  if (Object.values(body).some((value) => value === undefined)) {
    errorMessage.value = localFailure(NOT_A_WHOLE_NUMBER_MESSAGE)
    return
  }
  saving.value = true
  try {
    const response = await axios.put<TestRequestFailureSettings>(
      TEST_REQUEST_FAILURE_SETTINGS_PATH,
      body,
    )
    apply(response.data)
    toast.success('Test request failure settings saved.')
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(
      error,
      'The control plane did not accept the test request failure settings',
    )
  } finally {
    saving.value = false
  }
}
</script>
