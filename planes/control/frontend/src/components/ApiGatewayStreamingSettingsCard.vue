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
  api_gateway_stream_for_non_streaming_clients: boolean
}

const path = '/api/config/api-gateway-streaming'
const saved = ref<boolean | null>(null)
const enabled = ref(false)
const saving = ref(false)
const failure = ref<ApiFailure | null>(null)

function apply(settings: StreamingSettings) {
  saved.value = enabled.value = settings.api_gateway_stream_for_non_streaming_clients
}

onMounted(async () => {
  try {
    apply((await axios.get<StreamingSettings>(path)).data)
  } catch (error) {
    failure.value = apiFailureOf(error, 'Could not read the engine streaming setting')
  }
})

async function save() {
  if (saved.value === null || saving.value) return
  failure.value = null
  saving.value = true
  try {
    const response = await axios.put<StreamingSettings>(path, {
      api_gateway_stream_for_non_streaming_clients: enabled.value,
    })
    apply(response.data)
    toast.success('Engine streaming setting saved. API gateways read it within a second.')
  } catch (error) {
    failure.value = apiFailureOf(error, 'Could not save the engine streaming setting')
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
        Engine streaming
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        Measure time to first token and decode speed in Experience even when clients
        request one JSON response. The client still receives the complete answer at once.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <label v-if="saved !== null" class="flex items-center gap-2 text-sm">
        <input v-model="enabled" type="checkbox" class="size-4" :disabled="saving" />
        Stream from the engine for non-streaming clients
      </label>
      <p v-else-if="!failure" role="status" class="text-sm text-muted-foreground">Loading setting…</p>
      <p class="text-xs text-muted-foreground">
        Off by default. Applies to new Chat Completions, Completions and Messages requests on all API gateways.
        Engines must support streaming. The gateway buffers up to 32 MiB per stream.
        A broken stream returns an error without repeating the request.
      </p>
      <ApiFailureMessage v-if="failure" :failure="failure" class="text-sm text-destructive" />
      <div class="flex items-center justify-end gap-2">
        <Button :disabled="saved === null || saving" @click="save">
          <Loader2 v-if="saving" class="mr-2 size-4 animate-spin" aria-label="Saving" />
          Save engine streaming
        </Button>
        <DisabledReason
          :reason="failure && saved === null ? 'Reload the page to read the current setting before saving.' : null"
          test-id="api-gateway-streaming-save-disabled-reason"
        />
      </div>
    </CardContent>
  </Card>
</template>
