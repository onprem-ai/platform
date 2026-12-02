<script setup lang="ts">
import type { PrimitiveProps } from "reka-ui"
import { DialogContent as DialogContentPrimitive, DialogPortal, useForwardProps } from "reka-ui"
import { cn } from "@/lib/utils"
import type { HTMLAttributes } from "vue"
import DialogOverlay from "./DialogOverlay.vue"

interface Props extends PrimitiveProps {
  class?: HTMLAttributes["class"]
}

const props = defineProps<Props>()
const forwarded = useForwardProps(props)
</script>

<template>
  <DialogPortal>
    <DialogOverlay />
    <DialogContentPrimitive
      v-bind="forwarded"
      :class="cn(
        'fixed left-[50%] top-[50%] z-[51] grid max-h-[calc(100vh-20px)] w-full max-w-lg translate-x-[-50%] translate-y-[-50%] gap-4 overflow-y-auto border bg-background dark:bg-[#151517] p-6 shadow-[10px_10px_0_0_rgba(0,0,0,0.15)] duration-200 data-[state=open]:animate-in data-[state=closed]:animate-out data-[state=closed]:fade-out-0 data-[state=open]:fade-in-0 data-[state=closed]:zoom-out-95 data-[state=open]:zoom-in-95 sm:rounded-lg outline-none',
        props.class
      )"
    >
      <slot />
    </DialogContentPrimitive>
  </DialogPortal>
</template>
