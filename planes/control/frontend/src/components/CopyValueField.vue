<template>
  <!-- A value shown whole, with its buttons attached to the field like a secret's
       (SecretValueField): an info icon where a secret has Show/Hide, then Copy. -->
  <div
    :class="cn(
      'flex h-9 w-full items-stretch overflow-hidden rounded-md border border-input bg-background shadow-sm',
      props.class,
    )"
  >
    <span
      :data-testid="testId"
      class="flex min-w-0 flex-1 select-text items-center overflow-x-auto whitespace-nowrap px-3 font-mono text-xs"
    >{{ value }}</span>
    <InfoHint
      v-if="hint !== undefined"
      :text="hint"
      class="w-9 items-center justify-center border-l border-input transition-colors hover:bg-accent"
      :data-testid="`${testId}-hint`"
    />
    <button
      type="button"
      class="inline-flex w-9 flex-shrink-0 items-center justify-center border-l border-input text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground"
      :title="`Copy ${label}`"
      :aria-label="`Copy ${label}`"
      :data-testid="`${testId}-copy`"
      @click="copyToClipboard(value, `${capitalizedLabel} copied`)"
    >
      <Copy class="h-4 w-4" />
    </button>
  </div>
</template>

<script setup lang="ts">
/**
 * A value an operator copies and pastes elsewhere (a command, an address), shown in
 * a field with its buttons attached: an optional info icon with the explanation, and
 * Copy. The sibling of SecretValueField, which masks its value instead.
 */
import { computed, type HTMLAttributes } from 'vue'
import { Copy } from 'lucide-vue-next'

import InfoHint from '@/components/InfoHint.vue'
import { cn } from '@/lib/utils'
import { copyToClipboard } from '@/utils/clipboard'

const props = defineProps<{
  value: string
  /** What the value is, in operator words ("clone command"): tooltip and toast. */
  label: string
  /** The field's test id; the buttons carry `-hint` and `-copy` after it. */
  testId: string
  /** The explanation behind the info icon; no icon without one. */
  hint?: string
  class?: HTMLAttributes['class']
}>()

const capitalizedLabel = computed(
  () => props.label.charAt(0).toUpperCase() + props.label.slice(1),
)
</script>
