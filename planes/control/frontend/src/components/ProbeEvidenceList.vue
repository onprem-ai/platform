<script setup lang="ts">
import { ref } from 'vue'
import { Button } from '@/components/ui/button'
import type { NodeProbeEvidence } from '@/types'
import { copyToClipboard } from '@/utils/clipboard'

// What the node ran and what came back, for one detection — always shown
// when the detection carries it, so a verdict that looks wrong is
// inspected from the exact raw answer the node read, and an operator can
// copy an entry whole for support.
const props = defineProps<{ evidence: NodeProbeEvidence[] }>()

const copiedIndex = ref<number | null>(null)

const entryText = (entry: NodeProbeEvidence): string => {
  const lines = [`What the node ran: ${entry.probe}`]
  if (entry.error) {
    lines.push(`The run failed: ${entry.error}`)
  }
  lines.push(`What came back:`, entry.output)
  return lines.join('\n')
}

const copyEntry = async (entry: NodeProbeEvidence, index: number) => {
  // The shared copy: the async clipboard API exists only in a secure context,
  // and a plain-http LAN address has none, so the helper falls back there.
  await copyToClipboard(entryText(entry))
  copiedIndex.value = index
  setTimeout(() => {
    if (copiedIndex.value === index) {
      copiedIndex.value = null
    }
  }, 2000)
}
</script>

<template>
  <div
    v-if="props.evidence.length > 0"
    class="mt-4 border-t pt-3"
    data-testid="probe-evidence"
  >
    <div class="mb-2 text-xs font-semibold text-muted-foreground">
      What the node ran and what came back (copy an entry to send it to support):
    </div>
    <div
      v-for="(entry, index) in props.evidence"
      :key="index"
      class="mb-2 rounded-md border p-2"
      :data-testid="`probe-evidence-entry-${index}`"
    >
      <div class="flex items-start justify-between gap-2">
        <div class="min-w-0 break-all font-mono text-xs text-foreground">
          {{ entry.probe }}
        </div>
        <Button
          variant="outline"
          size="sm"
          class="h-6 shrink-0 px-2 text-xs"
          :data-testid="`probe-evidence-copy-${index}`"
          @click="copyEntry(entry, index)"
        >
          {{ copiedIndex === index ? 'Copied' : 'Copy' }}
        </Button>
      </div>
      <pre
        v-if="entry.output"
        class="mt-1 max-h-48 overflow-auto whitespace-pre-wrap break-all rounded bg-muted p-2 font-mono text-xs text-foreground"
        :data-testid="`probe-evidence-output-${index}`"
      >{{ entry.output }}</pre>
      <div
        v-if="entry.error"
        class="mt-1 break-all text-xs text-red-600"
        :data-testid="`probe-evidence-error-${index}`"
      >
        The run failed: {{ entry.error }}
      </div>
    </div>
  </div>
</template>
