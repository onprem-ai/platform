<script setup lang="ts">
import type { HTMLAttributes } from "vue"
import { cn } from "@/lib/utils"

const props = defineProps<{
  class?: HTMLAttributes["class"]
}>()
</script>

<template>
  <!-- The rail line segment: starts just below the indicator (translate-y)
       and stops just short of the next item's indicator (the height calc
       subtracts the indicator diameter plus a small gap). Hidden on the
       last item so the line ends at the final station. Height percentage
       resolves against the TimelineItem (the nearest positioned ancestor). -->
  <div
    aria-hidden="true"
    :class="
      cn(
        'absolute -left-6 h-[calc(100%-1rem-0.25rem)] w-0.5 -translate-x-1/2 translate-y-4.5 self-start bg-primary/10 group-last/timeline-item:hidden',
        props.class,
      )
    "
  />
</template>
