<script setup lang="ts">
import type { HTMLAttributes } from "vue"
import { cn } from "@/lib/utils"

const props = defineProps<{
  datetime?: string
  class?: HTMLAttributes["class"]
}>()
</script>

<template>
  <time :datetime="props.datetime" :class="cn('text-muted-foreground mb-1 block text-xs font-medium', props.class)">
    <slot />
  </time>
</template>
