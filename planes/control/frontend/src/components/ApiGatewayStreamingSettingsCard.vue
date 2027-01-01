<script setup lang="ts">
import { onMounted, ref } from 'vue'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { Activity, Loader2 } from 'lucide-vue-next'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import DisabledReason from '@/components/DisabledReason.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'

interface StreamingSettings {
  api_gateway_stream_from_engine_return_json: boolean
}

const path = '/api/config/api-gateway-streaming'
const saved = ref<boolean | null>(null)
const enabled = ref(false)
const saving = ref(false)
const failure = ref<ApiFailure | null>(null)

function apply(settings: StreamingSettings) {
  saved.value = enabled.value = settings.api_gateway_stream_from_engine_return_json
}

onMounted(async () => {
  try {
    apply((await axios.get<StreamingSettings>(path)).data)
  } catch (error) {
    failure.value = apiFailureOf(error, 'Could not read the setting for non-streaming clients')
  }
})

async function save() {
  if (saved.value === null || saving.value) return
  failure.value = null
  saving.value = true
  try {
    const response = await axios.put<StreamingSettings>(path, {
      api_gateway_stream_from_engine_return_json: enabled.value,
    })
    apply(response.data)
    toast.success('Setting saved. API gateways apply it to new requests within a second.')
  } catch (error) {
    failure.value = apiFailureOf(error, 'Could not save the setting for non-streaming clients')
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <Card data-testid="card-api-gateway-streaming">
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Activity class="size-5" />
        Stream from engine, return JSON
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        The gateway receives a stream so the Traffic page can show time to first token
        and decode speed. The client still gets one complete JSON response.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <div v-if="saved !== null" class="space-y-1">
        <label class="flex items-center gap-2 text-sm">
          <input v-model="enabled" type="checkbox" class="size-4" :disabled="saving"
            aria-describedby="engine-stream-scope" />
          Stream from the engine for non-streaming clients
        </label>
        <p id="engine-stream-scope" class="pl-6 text-xs text-muted-foreground">
          Existing streaming requests are unaffected.
        </p>
      </div>
      <p v-else-if="!failure" role="status" class="text-sm text-muted-foreground">Loading setting…</p>
      <p class="text-xs text-muted-foreground">
        Off by default. Applies to new Chat Completions, Completions and Messages requests on all API gateways.
        Engines must support streaming. The gateway buffers the answer in memory.
        If the stream breaks or exceeds 32 MiB including framing, the request fails without a retry.
      </p>
      <ApiFailureMessage v-if="failure" :failure="failure" class="text-sm text-destructive" />
      <div class="flex items-center justify-end gap-2">
        <Button :disabled="saved === null || saving" @click="save">
          <Loader2 v-if="saving" class="mr-2 size-4 animate-spin" aria-label="Saving" />
          Save setting
        </Button>
        <DisabledReason
          :reason="failure && saved === null ? 'Reload the page to read the current setting before saving.' : null"
          test-id="api-gateway-streaming-save-disabled-reason"
        />
      </div>
    </CardContent>
  </Card>
</template>
