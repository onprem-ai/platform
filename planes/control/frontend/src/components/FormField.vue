<template>
  <!-- One form field: its label, an info icon with the explanation when there is one,
       and the input below. The explanation lives behind the icon, not under the
       input, so a form stays compact ("compact inline, depth in a dialog",
       DEVELOPMENT.md UI). The label is tied to the input by id: the icon sits outside
       the label, so opening it never moves the focus into the input. -->
  <div class="flex flex-col gap-1.5 text-sm">
    <span class="flex items-center gap-1">
      <label :for="inputId">{{ label }}</label>
      <InfoHint v-if="hint !== undefined" :text="hint" />
    </span>
    <slot :input-id="inputId" />
  </div>
</template>

<script setup lang="ts">
import { useId } from 'vue'

import InfoHint from '@/components/InfoHint.vue'

defineProps<{
  label: string
  /** The explanation behind the info icon; no icon without one. */
  hint?: string
}>()

const inputId = useId()
</script>
