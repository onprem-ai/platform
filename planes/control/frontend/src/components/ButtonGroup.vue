<template>
  <!-- Buttons joined into one segmented control: one border, rounded only at the outer
       ends, a divider between neighbours. Each child stays a button of its own (its own
       label, focus ring and disabled state). -->
  <div
    role="group"
    :aria-label="label"
    class="inline-flex items-center rounded-md shadow-xs [&>*]:rounded-none [&>*]:shadow-none [&>*:first-child]:rounded-l-md [&>*:last-child]:rounded-r-md [&>*:not(:first-child)]:-ml-px [&>*:focus-visible]:z-10"
  >
    <slot />
  </div>
</template>

<script setup lang="ts">
defineProps<{ label: string }>()
</script>
