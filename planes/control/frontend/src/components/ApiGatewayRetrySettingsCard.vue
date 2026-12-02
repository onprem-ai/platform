<!-- src/components/ApiGatewayRetrySettingsCard.vue -->
<template>
  <Card data-testid="card-api-gateway-retries">
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <RefreshCw class="h-5 w-5" />
        Retry on another replica
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        When the replica a request was sent to never took it (it was being removed, or its
        engine refused the connection), the API gateway sends the request to another
        replica of the same model. Never after a replica answered anything, so no answer is
        produced twice.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <label for="api-gateway-retries-enabled" class="flex items-center gap-2 text-sm">
        <input
          id="api-gateway-retries-enabled"
          v-model="enabled"
          type="checkbox"
          class="h-4 w-4"
          data-testid="api-gateway-retries-enabled"
          :disabled="settings === null"
        />
        Retry on another replica
      </label>
      <div class="space-y-2">
        <Label for="api-gateway-retry-max-attempts">Attempts in total</Label>
        <Input
          id="api-gateway-retry-max-attempts"
          v-model="maxAttempts"
          type="number"
          min="1"
          :max="settings?.maximum_api_gateway_retry_max_attempts"
          data-testid="api-gateway-retry-max-attempts"
          :placeholder="settings === null ? '' : String(settings.default_api_gateway_retry_max_attempts)"
          :disabled="settings === null"
        />
      </div>
      <div class="space-y-2">
        <Label for="api-gateway-retry-backoff-milliseconds">Wait before another attempt</Label>
        <div class="flex items-center gap-2">
          <Input
            id="api-gateway-retry-backoff-milliseconds"
            v-model="backoffMilliseconds"
            type="number"
            min="0"
            :max="settings?.maximum_api_gateway_retry_backoff_milliseconds"
            data-testid="api-gateway-retry-backoff-milliseconds"
            :placeholder="settings === null ? '' : String(settings.default_api_gateway_retry_backoff_milliseconds)"
            :disabled="settings === null"
          />
          <span class="text-sm text-muted-foreground">milliseconds</span>
        </div>
      </div>
      <p class="text-xs text-muted-foreground" data-testid="api-gateway-retries-in-effect">
        <template v-if="settings !== null">
          Read by the API gateway:
          {{ settings.api_gateway_retries_enabled_read_by_api_gateway ? 'on' : 'off' }},
          {{ settings.api_gateway_retry_max_attempts_read_by_api_gateway }} attempt(s) in total,
          {{ settings.api_gateway_retry_backoff_milliseconds_read_by_api_gateway }} ms between them.
          Each attempt and each millisecond adds to the time of a request that fails anyway.
        </template>
        <Loader2
          v-else-if="loadFailure === null"
          class="inline h-3 w-3 animate-spin"
          aria-label="Loading"
          data-testid="api-gateway-retries-loading"
        />
        <template v-else>N/A</template>
      </p>

      <ApiFailureMessage
        v-if="loadFailure !== null || saveFailure !== null"
        :failure="(saveFailure ?? loadFailure)!"
        data-testid="api-gateway-retries-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />

      <div class="flex items-center justify-end gap-2">
        <Button
          data-testid="save-api-gateway-retries"
          :disabled="saving || settings === null"
          @click="save"
        >
          <Loader2 v-if="saving || (settings === null && loadFailure === null)" class="mr-2 h-4 w-4 animate-spin" aria-label="Loading" />
          Save retries
        </Button>
        <DisabledReason
          :reason="loadFailure !== null ? 'The current setting could not be read, so saving would overwrite it unseen. Reload the page.' : null"
          test-id="api-gateway-retries-save-disabled-reason"
        />
      </div>
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Retry on another replica" section: whether, how many times
 * and how soon the API gateway sends a request again to another replica of the same
 * model when the first one never took it. An empty number field means the default (a
 * placeholder, never a value). The on/off switch starts from the value read by the API
 * gateway; saving it stores it. Ranges and refusals are the control plane's.
 */
import { onMounted, ref } from 'vue'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { Loader2, RefreshCw } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import DisabledReason from '@/components/DisabledReason.vue'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'

/** Mirrors the control plane's `ApiGatewayRetrySettingsView`. */
interface ApiGatewayRetrySettings {
  api_gateway_retries_enabled: boolean | null
  api_gateway_retry_max_attempts: number | null
  api_gateway_retry_backoff_milliseconds: number | null
  default_api_gateway_retries_enabled: boolean
  default_api_gateway_retry_max_attempts: number
  maximum_api_gateway_retry_max_attempts: number
  default_api_gateway_retry_backoff_milliseconds: number
  maximum_api_gateway_retry_backoff_milliseconds: number
  api_gateway_retries_enabled_read_by_api_gateway: boolean
  api_gateway_retry_max_attempts_read_by_api_gateway: number
  api_gateway_retry_backoff_milliseconds_read_by_api_gateway: number
}

const PATH = '/api/config/api-gateway-retries'

const settings = ref<ApiGatewayRetrySettings | null>(null)
const loadFailure = ref<ApiFailure | null>(null)
const saveFailure = ref<ApiFailure | null>(null)
const saving = ref(false)
const enabled = ref(false)
const maxAttempts = ref<string | number>('')
const backoffMilliseconds = ref<string | number>('')

function apply(answer: ApiGatewayRetrySettings): void {
  settings.value = answer
  enabled.value = answer.api_gateway_retries_enabled_read_by_api_gateway
  maxAttempts.value = answer.api_gateway_retry_max_attempts === null ? '' : String(answer.api_gateway_retry_max_attempts)
  backoffMilliseconds.value =
    answer.api_gateway_retry_backoff_milliseconds === null ? '' : String(answer.api_gateway_retry_backoff_milliseconds)
}

/** `undefined` for text that is not a whole number; the range is the control plane's. */
function numberOrNull(value: string | number): number | null | undefined {
  const trimmed = String(value).trim()
  if (trimmed === '') return null
  const parsed = Number(trimmed)
  return Number.isInteger(parsed) ? parsed : undefined
}

onMounted(async () => {
  try {
    apply((await axios.get<ApiGatewayRetrySettings>(PATH)).data)
  } catch (error: unknown) {
    loadFailure.value = apiFailureOf(error, 'The control plane did not return the API gateway retry settings')
  }
})

async function save(): Promise<void> {
  if (settings.value === null) return
  saveFailure.value = null
  const attempts = numberOrNull(maxAttempts.value)
  const backoff = numberOrNull(backoffMilliseconds.value)
  if (attempts === undefined || backoff === undefined) {
    saveFailure.value = localFailure('Each number must be a whole number, or empty for the default.')
    return
  }
  saving.value = true
  try {
    const response = await axios.put<ApiGatewayRetrySettings>(PATH, {
      api_gateway_retries_enabled: enabled.value,
      api_gateway_retry_max_attempts: attempts,
      api_gateway_retry_backoff_milliseconds: backoff,
    })
    apply(response.data)
    toast.success('Retry settings saved. The API gateway reads them within a second.')
  } catch (error: unknown) {
    saveFailure.value = apiFailureOf(error, 'The control plane did not accept the API gateway retry settings')
  } finally {
    saving.value = false
  }
}
</script>
