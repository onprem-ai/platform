<template>
  <!-- The last item of a filter's menu: puts the filter back to its default. Always
       drawn; disabled, with the reason, while the filter already is at its default. -->
  <DropdownMenuSeparator />
  <DropdownMenuItem
    class="cursor-pointer text-xs"
    :disabled="atDefault"
    :data-testid="testId"
    @click="emit('reset')"
  >
    <RotateCcw class="mr-2 h-3.5 w-3.5" />
    Reset to default
    <DisabledReason :reason="atDefault ? 'This filter is already at its default.' : null" />
  </DropdownMenuItem>
</template>

<script setup lang="ts">
import { RotateCcw } from 'lucide-vue-next'
import DisabledReason from '@/components/DisabledReason.vue'
import { DropdownMenuItem, DropdownMenuSeparator } from '@/components/ui/dropdown-menu'

defineProps<{
  /** Whether the filter already shows its default selection. */
  atDefault: boolean
  testId?: string
}>()

const emit = defineEmits<{ reset: [] }>()
</script>
