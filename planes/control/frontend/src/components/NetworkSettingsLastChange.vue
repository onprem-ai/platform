<!-- src/components/NetworkSettingsLastChange.vue -->
<template>
  <div class="space-y-1" data-testid="network-settings-last-change">
    <p class="flex items-center gap-1.5">
      <Loader2 v-if="isOpen" class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
      <Check v-else-if="change.state === 'applied'" class="h-3.5 w-3.5" aria-hidden="true" />
      <TriangleAlert v-else class="h-3.5 w-3.5" aria-hidden="true" />
      <span data-testid="network-settings-last-change-state">{{ CHANGE_STATE_LABELS[change.state] }}</span>
      <span class="text-muted-foreground">{{ formatTimestamp(change.ended_at ?? change.requested_at) }}</span>
    </p>
    <p class="select-text break-all font-mono">{{ change.settings.map(asText).join(', ') }}</p>
    <ApiFailureMessage
      v-if="change.message !== null"
      :failure="{ message: change.message, errorReportId: change.error_report_id }"
      data-testid="network-settings-last-change-message"
      class="text-muted-foreground"
    />
  </div>
</template>

<script setup lang="ts">
/** The last change of one machine's network settings: its state, what was asked for, and
 * the machine's own words on what became of it. */
import { computed } from 'vue'
import { Check, Loader2, TriangleAlert } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import {
  CHANGE_STATE_LABELS,
  isOpenChange,
  type NetworkSettingsChange,
} from '@/utils/networkSettings'

const props = defineProps<{ change: NetworkSettingsChange }>()

const isOpen = computed(() => isOpenChange(props.change))

function asText(line: string): string {
  return line.endsWith('=') ? `${line.slice(0, -1)} (default)` : line
}

function formatTimestamp(value: string): string {
  const parsed = new Date(value)
  return Number.isNaN(parsed.getTime()) ? value : parsed.toLocaleString()
}
</script>
