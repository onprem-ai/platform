<template>
  <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs font-mono text-muted-foreground">
    <span title="Share of the prompt tokens the engine took from its prefix cache instead of computing them">
      Prefix cache hit rate:
    </span>
    <span v-if="error" class="text-destructive">failed to load: {{ error }}</span>
    <span v-else-if="!answered" role="status" aria-label="Loading the prefix cache hit rate">
      <Loader2 class="h-3 w-3 animate-spin" aria-hidden="true" />
    </span>
    <template v-else>
      <span class="text-foreground" :title="figures ? undefined : NO_COUNTS">
        {{ formatHitRate(figures?.hit_rate) }}
      </span>
      <span v-if="figures">
        {{ formatTokens(figures.cached_prompt_tokens) }} of {{ formatTokens(figures.prompt_tokens) }} prompt tokens
      </span>
      <span
        v-for="replica in figures?.by_replica ?? []"
        :key="replica.inference_service_replica_id"
        :title="`Replica ${replica.inference_service_replica_id}: ${formatTokens(replica.cached_prompt_tokens)} of ${formatTokens(replica.prompt_tokens)} prompt tokens`"
      >
        | replica {{ replica.inference_service_replica_id.slice(0, 8) }} {{ formatHitRate(replica.hit_rate) }}
      </span>
    </template>
  </div>
</template>

<script setup lang="ts">
import { Loader2 } from 'lucide-vue-next'
import type { RoutingModelPrefixCacheFigures } from '@/composables/useMonitoring'

const NO_COUNTS = 'No counts of cached prompt tokens from this model\'s engine in this time range'

defineProps<{
  /** Undefined once answered: the engine stated no counts, which is not a rate of 0. */
  figures: RoutingModelPrefixCacheFigures | undefined
  answered: boolean
  error: string | null
}>()

function formatHitRate(hitRate: number | null | undefined): string {
  return hitRate == null ? 'N/A' : `${(hitRate * 100).toFixed(1)}%`
}

function formatTokens(count: number): string {
  return Math.round(count).toLocaleString('en-US')
}
</script>
