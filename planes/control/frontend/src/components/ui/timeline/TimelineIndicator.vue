<script setup lang="ts">
import type { HTMLAttributes } from "vue"
import { cn } from "@/lib/utils"

const props = defineProps<{
  class?: HTMLAttributes["class"]
}>()
</script>

<template>
  <!-- The station circle, centered on the rail (-translate-x-1/2 over the
       gutter created by TimelineItem's ms-*). Put an icon in the slot and
       size/color it via class, e.g. "flex size-6 items-center justify-center
       border-none bg-primary text-primary-foreground". -->
  <div
    aria-hidden="true"
    :class="cn('absolute top-0 -left-6 size-4 -translate-x-1/2 rounded-full border-2 border-primary/20', props.class)"
  >
    <slot />
  </div>
</template>
