<!-- src/components/CopyButton.vue -->
<template>
  <button
    type="button"
    class="inline-flex flex-shrink-0 align-middle text-muted-foreground transition-colors hover:text-foreground disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:text-muted-foreground"
    :aria-label="disabled ? disabledReason : `Copy ${label ?? value}`"
    :title="disabled ? disabledReason : `Copy ${label ?? value}`"
    :disabled="disabled"
    data-testid="copy-button"
    @click.stop="!disabled && copyToClipboard(value)"
  >
    <Copy class="h-3 w-3" :stroke-width="1.5" />
  </button>
</template>

<script setup lang="ts">
/**
 * A small button that copies one value to the clipboard, the same icon and look as
 * the copy button beside a short UUID. `label` names what is copied in the tooltip
 * when the value itself is not the words to show. With `disabled`, the button stays
 * drawn and its tooltip gives `disabledReason`: why there is nothing to copy.
 */
import { Copy } from 'lucide-vue-next'
import { copyToClipboard } from '@/utils/clipboard'

withDefaults(
  defineProps<{
    value: string
    label?: string
    disabled?: boolean
    disabledReason?: string
  }>(),
  { label: undefined, disabled: false, disabledReason: 'There is nothing to copy' },
)
</script>
