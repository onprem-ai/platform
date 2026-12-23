<script setup lang="ts">
// The request lines of the LLM and non-LLM charts' tooltips: how many requests, and how
// many at a time.
import { computed } from 'vue'
import { formatTokenCount, smartRound } from '@/utils/formatTokenCount'

const props = defineProps<{
  totalRequests: number
  medianInFlight: number | null
  showInFlight: boolean
}>()

const inFlight = computed(() => {
  if (props.medianInFlight === null) return 'N/A'
  return props.medianInFlight < 10 ? smartRound(props.medianInFlight) : formatTokenCount(props.medianInFlight)
})
</script>

<template>
  <div class="grid grid-cols-[auto_auto] justify-start gap-x-1.5" data-testid="segment-request-figures">
    <span class="text-right font-medium text-foreground">{{ formatTokenCount(totalRequests) }}</span>
    <span class="text-muted-foreground">{{ totalRequests === 1 ? 'request' : 'requests' }}</span>
    <template v-if="showInFlight">
      <span class="text-right font-medium text-foreground">{{ inFlight }}</span>
      <span class="text-muted-foreground">median in flight</span>
    </template>
  </div>
</template>
