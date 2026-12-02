<script setup lang="ts">
// Ported from ReUI's shadcn timeline (MIT, https://reui.io/docs/components/timeline,
// source: github.com/keenthemes/reui public/r/styles/radix-nova/timeline.json),
// translated from React to Vue and reduced to the vertical orientation only.
// The step/activeStep progress context was dropped: our timelines are purely
// presentational; state (e.g. active item) is styled by the consumer via class.
import type { HTMLAttributes } from "vue"
import { cn } from "@/lib/utils"

const props = defineProps<{
  class?: HTMLAttributes["class"]
}>()
</script>

<template>
  <ol :class="cn('flex flex-col', props.class)">
    <slot />
  </ol>
</template>
