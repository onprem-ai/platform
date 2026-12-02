<!-- src/components/SecretValueField.vue -->
<template>
  <div
    :class="cn(
      'flex h-9 w-full items-stretch overflow-hidden rounded-md border border-input bg-background shadow-sm',
      props.class,
    )"
  >
    <span
      :data-testid="testId"
      :data-visible="visible ? 'true' : 'false'"
      :class="[
        'flex min-w-0 flex-1 items-center overflow-x-auto whitespace-nowrap px-3 font-mono text-xs',
        visible ? 'select-text' : 'select-none tracking-wider text-muted-foreground',
      ]"
    >{{ visible ? value : maskedValue }}</span>
    <button
      type="button"
      class="inline-flex w-9 flex-shrink-0 items-center justify-center border-l border-input text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground"
      :title="visible ? `Hide ${label}` : `Show ${label}`"
      :aria-label="visible ? `Hide ${label}` : `Show ${label}`"
      :aria-pressed="visible"
      :data-testid="`${testId}-toggle`"
      @click="visible = !visible"
    >
      <EyeOff v-if="visible" class="h-4 w-4" />
      <Eye v-else class="h-4 w-4" />
    </button>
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
 * A secret shown the way an operator can hand it on without it ever being on screen:
 * masked by default, with a Show/Hide and a Copy button attached to the field. Copy
 * works while masked. Every value (a new one included) starts masked, so a key
 * appears only when the operator asks for it.
 */
import { computed, ref, watch, type HTMLAttributes } from 'vue'
import { Copy, Eye, EyeOff } from 'lucide-vue-next'
import { cn } from '@/lib/utils'
import { copyToClipboard } from '@/utils/clipboard'

const props = defineProps<{
  value: string
  /** What the value is, in operator words ("API gateway key"): tooltips and toast. */
  label: string
  /** The field's test id; the buttons carry `-toggle` and `-copy` after it. */
  testId: string
  class?: HTMLAttributes['class']
}>()

const visible = ref(false)

// A different secret in the same field starts masked again.
watch(
  () => props.value,
  () => {
    visible.value = false
  },
)

/** One mask character per character of the value: no part of it reaches the screen. */
const maskedValue = computed(() => '\u2022'.repeat(props.value.length))

const capitalizedLabel = computed(
  () => props.label.charAt(0).toUpperCase() + props.label.slice(1),
)
</script>
