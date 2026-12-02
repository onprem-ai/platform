<script setup lang="ts">
import { useSlots } from 'vue'

const slots = useSlots()
const hasIcon = () => !!slots.icon
</script>

<template>
  <!-- Two-column if icon provided, full-width otherwise -->
  <div v-if="hasIcon()" class="group flex gap-4">
    <!-- Icon column: 32x32 reserved space, grayscale with color on hover -->
    <div class="w-[32px] h-[32px] flex-shrink-0 flex items-center justify-center grayscale group-hover:grayscale-0 transition-all duration-200">
      <slot name="icon" />
    </div>
    <!-- Content column -->
    <div class="flex-1 min-w-0">
      <slot />
    </div>
  </div>
  <div v-else>
    <slot />
  </div>
</template>
