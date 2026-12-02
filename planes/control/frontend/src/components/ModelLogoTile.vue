<template>
  <!-- Shared logo tile for model listings (/models, /apis, /servers, playground
       rail): the deploy profile's own logo, loaded from the URL the control plane
       gives, or a box icon when it gives none. -->
  <div
    class="flex flex-shrink-0 items-center justify-center rounded"
    :class="tileSizeClass"
    style="background: rgba(224, 224, 224, 0.9);"
  >
    <img
      v-if="logoUrl"
      :src="logoUrl"
      :alt="alt"
      class="h-full w-full object-contain"
    />
    <Box v-else class="text-muted-foreground" :class="fallbackIconSizeClass" />
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Box } from 'lucide-vue-next'

const props = withDefaults(
  defineProps<{
    /** The logo's URL as the control plane gives it (display.logo_url), or null
     *  when the profile has no logo to show. */
    logoUrl?: string | null
    alt: string
    size?: 'sm' | 'md' | 'lg'
  }>(),
  { logoUrl: null, size: 'lg' },
)

// Literal Tailwind class names (no interpolation) so the JIT scanner sees them.
const tileSizeClass = computed(() => {
  if (props.size === 'sm') return 'h-8 w-8 p-1'
  if (props.size === 'md') return 'h-9 w-9 p-1.5'
  return 'h-10 w-10 p-1.5'
})

const fallbackIconSizeClass = computed(() => (props.size === 'lg' ? 'h-5 w-5' : 'h-4 w-4'))
</script>
