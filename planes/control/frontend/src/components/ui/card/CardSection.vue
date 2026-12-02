<script setup lang="ts">
defineProps<{
  title: string
}>()
</script>

<template>
  <div class="space-y-1.5 pt-2">
    <!-- Section header -->
    <div class="flex items-center gap-2">
      <span class="text-[10px] font-medium text-muted-foreground uppercase tracking-wider whitespace-nowrap">
        {{ title }}
      </span>
      <div class="flex-1 border-t border-border"></div>
      <slot name="action" />
    </div>

    <!-- Section content -->
    <slot />
  </div>
</template>
