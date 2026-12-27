<!-- The URLs of one kind of address on one control-plane machine, each with its copy
     button; the absence marker with the reason when there is none. -->
<template>
  <span v-if="urls.length === 0" class="inline-flex items-center gap-1 text-muted-foreground">
    N/A
    <InfoHint v-if="absentReason !== null" :text="absentReason" />
  </span>
  <ul v-else class="space-y-1">
    <li v-for="url in urls" :key="url" class="flex items-center gap-1">
      <code class="value-pill select-text break-all">{{ url }}</code>
      <Button
        variant="ghost"
        size="icon"
        class="h-6 w-6 flex-shrink-0 text-muted-foreground transition-colors hover:text-foreground"
        :title="`Copy ${label}`"
        :aria-label="`Copy ${label} ${url}`"
        @click="copyToClipboard(url, `${label} copied`)"
      >
        <Copy class="h-3.5 w-3.5" />
      </Button>
    </li>
  </ul>
</template>

<script setup lang="ts">
import { Copy } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import InfoHint from '@/components/InfoHint.vue'
import { copyToClipboard } from '@/utils/clipboard'

defineProps<{
  urls: string[]
  /** The kind of address, in operator words ("API address"): tooltip and toast. */
  label: string
  /** Why there is none; null when the control plane gave no reason. */
  absentReason: string | null
}>()
</script>
