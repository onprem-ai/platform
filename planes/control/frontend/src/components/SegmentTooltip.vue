<script setup lang="ts">
// The tooltip of a segment bar chart: beside the segment under the mouse, always inside
// the window. The library places it (it shifts at the window's edge and opens below when
// there is no room above); the charts only say where the segment is.
//
// The chart decides when it shows (v-if), so it is always open while it exists.
import { TooltipProvider, Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

defineOptions({ inheritAttrs: false })

defineProps<{
  /** Where the segment's centre is in the chart: `useSegmentBar`'s `tooltipPosition`. */
  position: Record<string, string>
}>()
</script>

<template>
  <TooltipProvider :delay-duration="0">
    <Tooltip :open="true">
      <TooltipTrigger as-child>
        <span aria-hidden="true" class="absolute inset-y-0 w-0 pointer-events-none" :style="position" />
      </TooltipTrigger>
      <TooltipContent
        side="top"
        :side-offset="8"
        :collision-padding="8"
        class="pointer-events-none whitespace-nowrap text-xs"
      >
        <div v-bind="$attrs" data-segment-tooltip>
          <slot />
        </div>
      </TooltipContent>
    </Tooltip>
  </TooltipProvider>
</template>
