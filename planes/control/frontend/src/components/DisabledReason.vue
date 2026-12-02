<template>
  <!-- The info icon of a disabled action: why it is unavailable. Draws nothing when
       the action is available. -->
  <Tooltip v-if="reason !== null">
    <TooltipTrigger as-child>
      <span
        class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
        :aria-label="reason"
        :data-testid="testId"
      >
        <Info class="h-3.5 w-3.5" />
      </span>
    </TooltipTrigger>
    <TooltipContent class="max-w-xs">{{ reason }}</TooltipContent>
  </Tooltip>
</template>

<script setup lang="ts">
import { Info } from 'lucide-vue-next'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

defineProps<{ reason: string | null; testId?: string }>()
</script>
