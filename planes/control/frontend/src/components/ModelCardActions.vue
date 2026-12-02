<template>
  <!-- A model's three actions on the Models page: Deploy, Download, and Edit, which
       opens the profile's definition page with the rest of its actions. Shown while the
       pointer is over the card or row (the parent's `group` class), and whenever one of
       them has keyboard focus or the device has no hover; always in the page, so a
       keyboard or a screen reader reaches them. -->
  <ButtonGroup
    :label="`Actions for ${modelName}`"
    class="transition-opacity duration-150 opacity-0 group-hover:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100"
  >
    <Button
      variant="outline"
      size="icon"
      class="h-7 w-7 flex-shrink-0"
      :title="`Deploy ${modelName}`"
      :aria-label="`Deploy ${modelName}`"
      data-testid="model-action-deploy"
      @click="emit('deploy')"
    >
      <Rocket class="h-3.5 w-3.5" />
    </Button>
    <Button
      variant="outline"
      size="icon"
      class="h-7 w-7 flex-shrink-0"
      :title="`Download ${modelName} to an inference node`"
      :aria-label="`Download ${modelName}`"
      data-testid="model-action-download"
      @click="emit('download')"
    >
      <Download class="h-3.5 w-3.5" />
    </Button>
    <Button
      v-if="editRoute !== null"
      variant="outline"
      size="icon"
      class="h-7 w-7 flex-shrink-0"
      as-child
    >
      <router-link
        :to="editRoute"
        :title="`Edit ${modelName}: its definition and the rest of its actions`"
        :aria-label="`Edit ${modelName}`"
        data-testid="model-action-edit"
      >
        <Info class="h-3.5 w-3.5" />
      </router-link>
    </Button>
    <Button
      v-else
      variant="outline"
      size="icon"
      class="h-7 w-7 flex-shrink-0"
      disabled
      title="This profile was listed without its catalog, so its definition cannot be opened"
      :aria-label="`Edit ${modelName}`"
      data-testid="model-action-edit"
    >
      <Info class="h-3.5 w-3.5" />
    </Button>
  </ButtonGroup>
</template>

<script setup lang="ts">
import type { RouteLocationRaw } from 'vue-router'
import { Download, Info, Rocket } from 'lucide-vue-next'
import ButtonGroup from '@/components/ButtonGroup.vue'
import { Button } from '@/components/ui/button'

defineProps<{
  modelName: string
  /** The profile's definition page; null when it cannot be addressed. */
  editRoute: RouteLocationRaw | null
}>()

const emit = defineEmits<{ deploy: []; download: [] }>()
</script>
