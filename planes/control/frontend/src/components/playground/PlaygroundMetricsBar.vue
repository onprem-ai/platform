<template>
  <div class="flex flex-wrap items-center gap-x-5 gap-y-1 rounded-md border bg-muted/30 px-3 py-2">
    <Gauge class="h-4 w-4 flex-shrink-0 text-muted-foreground" />
    <div v-for="stat in stats" :key="stat.label" class="flex items-baseline gap-1.5">
      <span class="text-[10px] uppercase tracking-wide text-muted-foreground">{{ stat.label }}</span>
      <span class="font-mono text-xs tabular-nums" :title="stat.title">{{ stat.value }}</span>
    </div>
    <span
      v-if="cancelled"
      class="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-600"
      title="The run was cancelled; these metrics measure the partial run"
    >
      cancelled
    </span>
    <span
      v-if="showEstimatedNote"
      class="text-[10px] text-muted-foreground"
      title="Token counts are character-based estimates until the API usage numbers arrive"
    >
      ~ = estimated
    </span>
  </div>
</template>

<script setup lang="ts">
// Purely presentational: the panels build their stats with the shared
// builders in playground-metric-stats.ts (chat vs. elapsed-only variants).
import { Gauge } from 'lucide-vue-next'
import type { MetricStat } from '@/components/playground/playground-metric-stats'

defineProps<{
  stats: MetricStat[]
  cancelled?: boolean
  showEstimatedNote?: boolean
}>()
</script>
