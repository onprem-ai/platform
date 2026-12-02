<script setup lang="ts">
import type { PrimitiveProps } from "reka-ui"
import { DialogTrigger as DialogTriggerPrimitive, useForwardProps } from "reka-ui"

const props = defineProps<PrimitiveProps>()
const forwarded = useForwardProps(props)
</script>

<template>
  <DialogTriggerPrimitive v-bind="forwarded">
    <slot />
  </DialogTriggerPrimitive>
</template>
