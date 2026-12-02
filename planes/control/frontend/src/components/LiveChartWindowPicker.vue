<script setup lang="ts">
/**
 * How far back a page's live charts reach, picked from a small menu in a chart's
 * own header (the Sparkline `actions` slot), beside the chart's other options.
 * The windows come from the backend's snapshot; before one arrives the menu stays
 * drawn, disabled, with the reason as its tooltip (DEVELOPMENT.md, UI).
 *
 * With `embedded`, the picker renders only its menu items, for a chart that already
 * has a menu of its own (the model chart's metric menu): one menu per chart.
 */
import { Clock } from 'lucide-vue-next'
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'

const props = defineProps<{
  /** The window the charts show now; null before the first snapshot. */
  windowMinutes: number | null
  /** The windows the backend offers; null before the first snapshot. */
  windowMinutesChoices: number[] | null
  /** Why there is nothing to pick yet, in operator words. */
  unavailableReason: string
  testId: string
  /** Render only the menu items, inside a chart menu that already exists. */
  embedded?: boolean
}>()

const emit = defineEmits<{
  (e: 'select', windowMinutes: number): void
}>()

function select(choice: number): void {
  if (choice !== props.windowMinutes) emit('select', choice)
}
</script>

<template>
  <template v-if="embedded">
    <DropdownMenuLabel class="text-xs font-normal text-muted-foreground">Time window</DropdownMenuLabel>
    <template v-if="windowMinutesChoices !== null">
      <DropdownMenuCheckboxItem
        v-for="choice in windowMinutesChoices"
        :key="choice"
        :model-value="choice === windowMinutes"
        :data-testid="`${testId}-${choice}`"
        @update:model-value="select(choice)"
      >
        {{ choice }} min
      </DropdownMenuCheckboxItem>
    </template>
    <DropdownMenuCheckboxItem
      v-else
      disabled
      :title="unavailableReason"
      :data-testid="`${testId}-unavailable`"
    >
      - min
    </DropdownMenuCheckboxItem>
  </template>
  <DropdownMenu v-else>
    <DropdownMenuTrigger as-child>
      <button
        type="button"
        class="text-muted-foreground transition-colors hover:text-foreground disabled:cursor-not-allowed disabled:opacity-50"
        :title="windowMinutesChoices === null ? unavailableReason : 'Chart time window'"
        :aria-label="windowMinutesChoices === null ? unavailableReason : 'Chart time window'"
        :disabled="windowMinutesChoices === null"
        :data-testid="testId"
      >
        <Clock class="h-3 w-3" />
      </button>
    </DropdownMenuTrigger>
    <DropdownMenuContent align="end" class="w-36">
      <DropdownMenuLabel class="text-xs font-normal text-muted-foreground">Time window</DropdownMenuLabel>
      <DropdownMenuCheckboxItem
        v-for="choice in windowMinutesChoices ?? []"
        :key="choice"
        :model-value="choice === windowMinutes"
        :data-testid="`${testId}-${choice}`"
        @update:model-value="select(choice)"
      >
        {{ choice }} min
      </DropdownMenuCheckboxItem>
    </DropdownMenuContent>
  </DropdownMenu>
</template>
