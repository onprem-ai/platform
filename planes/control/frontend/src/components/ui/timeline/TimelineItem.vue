<script setup lang="ts">
import type { HTMLAttributes } from "vue"
import { cn } from "@/lib/utils"

const props = defineProps<{
  class?: HTMLAttributes["class"]
}>()
</script>

<template>
  <!-- ms-* reserves the rail gutter; TimelineIndicator and TimelineSeparator
       position themselves absolutely into it via negative left offsets.
       "group/timeline-item" lets child parts react to item position/hover. -->
  <li :class="cn('group/timeline-item relative flex flex-col gap-0.5 ms-8 not-last:pb-6', props.class)">
    <slot />
  </li>
</template>
