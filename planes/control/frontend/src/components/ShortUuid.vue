<!-- src/components/ShortUuid.vue -->
<template>
  <span class="inline-flex min-w-0 items-center gap-1" data-testid="short-uuid">
    <router-link
      v-if="to !== undefined"
      :to="to"
      class="font-mono underline underline-offset-2"
      :title="linkTitle ?? uuid"
      data-testid="short-uuid-link"
    >{{ shortUuid(uuid) }}</router-link>
    <span v-else class="font-mono" :title="uuid">{{ shortUuid(uuid) }}</span>
    <button
      type="button"
      class="flex-shrink-0 text-muted-foreground transition-colors hover:text-foreground"
      :aria-label="`Copy ${uuid}`"
      :title="`Copy ${uuid}`"
      data-testid="short-uuid-copy"
      @click.stop="copyToClipboard(uuid)"
    >
      <Copy class="h-3 w-3" :stroke-width="1.5" />
    </button>
  </span>
</template>

<script setup lang="ts">
/**
 * A UUID shown by its distinguishing part, with a button that copies the whole of it.
 *
 * Which part distinguishes it is `shortUuid`'s answer; hovering the short form shows
 * the complete value, and the copy button puts the complete value on the clipboard.
 * With `to`, the short form is a link to what the id names (an error report), and the
 * copy button beside it still copies the complete id.
 */
import type { RouteLocationRaw } from 'vue-router'
import { Copy } from 'lucide-vue-next'
import { copyToClipboard } from '@/utils/clipboard'
import { shortUuid } from '@/utils/shortUuid'

defineProps<{
  uuid: string
  /** Where the short form links to; a plain short id without it. */
  to?: RouteLocationRaw
  /** The link's hover text; the complete id when omitted. */
  linkTitle?: string
}>()
</script>
