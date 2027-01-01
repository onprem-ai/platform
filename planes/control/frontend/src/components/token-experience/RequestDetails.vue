<script setup lang="ts">
import { computed } from 'vue'
import { format, type RequestTiming } from './measurements'

const props = defineProps<{ row: RequestTiming; now: number }>()
const duration = computed(() =>
  ((props.row.ended_at ? Date.parse(props.row.ended_at) : props.now) - Date.parse(props.row.started_at)) / 1000,
)
</script>

<template>
  <div role="tooltip" class="pointer-events-none absolute z-10 w-60 max-w-full rounded-md border bg-popover p-3 text-xs text-popover-foreground shadow-lg">
    <div class="flex justify-between gap-2">
      <b class="break-all">{{ row.routing_model_id ?? 'Model unavailable' }}</b>
      <span class="font-mono">#{{ row.request_id.slice(0, 7) }}</span>
    </div>
    <div class="mt-1 flex justify-between text-muted-foreground">
      <span>Service {{ row.inference_service_id?.slice(0, 8) ?? 'N/A' }}</span>
      <span>Replica {{ row.inference_service_replica_id?.slice(0, 8) ?? 'N/A' }}</span>
    </div>
    <div class="my-1">{{ new Date(row.started_at).toISOString().replace('T', ' ').replace('Z', ' UTC') }}</div>
    <div class="flex justify-between border-t pt-1"><span class="capitalize">{{ row.outcome }}</span>
      <span class="font-mono">{{ row.http_status ? 'HTTP ' + row.http_status : 'N/A' }}</span></div>
    <div v-if="row.failure" class="break-all font-mono text-destructive">{{ row.failure }}</div>
    <div class="flex justify-between">Duration <span class="font-mono">{{ format(duration) }} s</span></div>
    <div class="flex justify-between">First token <span class="font-mono">{{ format(row.time_to_first_token_seconds) }} s</span></div>
    <div class="flex justify-between">Output tokens <span class="font-mono">{{ row.output_tokens?.toLocaleString() ?? 'N/A' }}</span></div>
    <div class="flex justify-between">Decode speed <span class="font-mono">{{ format(row.decode_tokens_per_second) }} tok/s</span></div>
  </div>
</template>
