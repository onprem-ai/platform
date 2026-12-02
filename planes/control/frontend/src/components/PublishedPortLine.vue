<!-- src/components/PublishedPortLine.vue -->
<template>
  <div data-testid="published-port">
    <div class="flex items-center gap-1">
      <span>port <span class="font-mono">{{ describePortAllocation(port) }}</span></span>
      <span v-if="portAllocationAudience(port)">({{ portAllocationAudience(port) }})</span>
      <Tooltip v-if="!explanationInline">
        <TooltipTrigger as-child>
          <button
            type="button"
            class="text-muted-foreground transition-colors hover:text-foreground"
            aria-label="About this address"
          >
            <Info class="h-3 w-3" />
          </button>
        </TooltipTrigger>
        <TooltipContent class="max-w-xs text-xs">
          {{ explanation }}
        </TooltipContent>
      </Tooltip>
    </div>
    <p
      v-if="explanationInline"
      class="mt-0.5 text-xs text-muted-foreground"
      data-testid="published-port-explanation"
    >
      {{ explanation }}
    </p>
  </div>
</template>

<script setup lang="ts">
/**
 * One published port of an inference service replica: the port, the loopback address
 * it is published on, who it is for, and why no client ever uses that address. The
 * explanation sits behind an info icon on the card, and is written out as text where
 * the line is already inside something opened from an info icon (the container
 * details dialog), so no info icon ever opens from another.
 */
import { computed } from 'vue'
import { Info } from 'lucide-vue-next'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import type { PortAllocationView } from '@/stores/liveStats'
import { describePortAllocation, portAllocationAudience } from '@/utils/inferenceServiceReplicaPhases'

const props = withDefaults(
  defineProps<{
    port: PortAllocationView
    /** Write the explanation out under the line instead of behind an info icon. */
    explanationInline?: boolean
  }>(),
  { explanationInline: false },
)

const explanation = computed(() =>
  `Port ${props.port.container_port} is published on the inference node at `
  + `${props.port.host_address}:${props.port.host_port}, which only the inference node `
  + 'itself can reach. Clients never use this address: they send requests to the API gateway.',
)
</script>
