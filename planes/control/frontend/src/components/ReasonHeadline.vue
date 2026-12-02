<script setup lang="ts">
// The one way a replica's warning or failure reads at a glance: an alert icon and a
// bold headline of a few words ("Not enough VRAM"), the control plane's words for a
// stable code (control_plane/replica_reasons.py). Operators scan, they do not read: the
// complete message (`Cause:`, `Fix:` lines) and the code are one click away, in a
// dialog ("compact inline, depth in a dialog", DEVELOPMENT.md UI).
//
// - `tone` `warning` (amber) is advice before or beside a deploy; `failure` (red) is a
//   replica that failed.
// - The default slot adds to the dialog's body (log output, an error report link).
import { TriangleAlert } from 'lucide-vue-next'

import InfoHint from '@/components/InfoHint.vue'

defineOptions({ inheritAttrs: false })

withDefaults(defineProps<{
  headline: string
  message: string
  code?: string | null
  tone?: 'warning' | 'failure'
  /** The dialog's heading; the headline when not given. */
  title?: string
}>(), {
  code: null,
  tone: 'warning',
  title: undefined,
})
</script>

<template>
  <span
    class="inline-flex min-w-0 items-start gap-1 font-semibold"
    :class="tone === 'failure' ? 'text-destructive' : 'text-amber-700 dark:text-amber-500'"
    :data-code="code ?? undefined"
    v-bind="$attrs"
  >
    <TriangleAlert class="mt-0.5 h-3.5 w-3.5 flex-shrink-0" aria-hidden="true" />
    <span class="min-w-0 break-words" data-testid="reason-headline">{{ headline }}</span>
    <InfoHint
      tone="info"
      :title="title ?? headline"
      :text="message"
      class="mt-px"
      data-testid="reason-details-open"
    >
      <div class="space-y-2">
        <p class="select-text whitespace-pre-wrap break-words font-mono text-xs" data-testid="reason-message">{{ message }}</p>
        <slot />
        <p v-if="code" class="text-xs text-muted-foreground">
          Code: <code class="select-text font-mono" data-testid="reason-code">{{ code }}</code>
        </p>
      </div>
    </InfoHint>
  </span>
</template>
