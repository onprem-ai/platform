<script setup lang="ts">
import type { PrimitiveProps } from "reka-ui"
import { DialogOverlay as DialogOverlayPrimitive, useForwardProps } from "reka-ui"
import { cn } from "@/lib/utils"
import type { HTMLAttributes } from "vue"

interface Props extends PrimitiveProps {
  class?: HTMLAttributes["class"]
}

const props = defineProps<Props>()
const forwarded = useForwardProps(props)
</script>

<template>
  <DialogOverlayPrimitive
    v-bind="forwarded"
    :class="cn(
      'fixed inset-0 z-50 bg-black/80 dark:bg-gray-500/12 overlay-grid backdrop-blur-md data-[state=open]:animate-in data-[state=closed]:animate-out data-[state=closed]:fade-out-0 data-[state=open]:fade-in-0',
      props.class
    )"
  />
</template>

<style>
.dark .overlay-grid {
  background-image:
    linear-gradient(rgba(71, 255, 215, 0.04) 1px, transparent 1px),
    linear-gradient(90deg, rgba(71, 255, 215, 0.04) 1px, transparent 1px);
  background-size: 80px 80px, 80px 80px;
  background-attachment: fixed;
}
</style>
