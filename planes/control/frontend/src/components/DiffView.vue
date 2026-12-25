<template>
  <!-- One file's unified diff. Each line keeps its sign, so the change does not depend on
       the colour. -->
  <pre
    class="min-h-0 min-w-0 flex-1 select-text overflow-auto bg-card py-2 font-mono text-[13px] leading-[1.4]"
    tabindex="0"
    :aria-label="label"
    data-testid="diff-view"
  ><span
    v-for="(line, index) in lines"
    :key="index"
    class="block min-w-max whitespace-pre px-3"
    :class="lineClass(line)"
  >{{ line === '' ? ' ' : line }}</span></pre>
</template>

<script setup lang="ts">
import { computed } from 'vue'

const props = defineProps<{
  /** A unified diff without its two file name lines. */
  diff: string
  /** What the diff shows, for a screen reader. */
  label: string
}>()

const lines = computed(() => props.diff.split('\n'))

function lineClass(line: string): string {
  if (line.startsWith('@@')) return 'bg-muted text-muted-foreground'
  if (line.startsWith('+')) return 'bg-emerald-500/15'
  if (line.startsWith('-')) return 'bg-red-500/15'
  return ''
}
</script>
