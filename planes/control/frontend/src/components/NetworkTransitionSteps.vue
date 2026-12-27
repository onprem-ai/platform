<!-- src/components/NetworkTransitionSteps.vue -->
<template>
  <ol class="space-y-2" data-testid="network-transition">
    <li v-for="step in transition.steps" :key="step.step" class="space-y-0.5" :data-testid="`network-transition-${step.step}`">
      <p class="flex items-center gap-1.5">
        <Loader2 v-if="step.state === 'in-progress'" class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
        <Check v-else-if="step.state === 'done'" class="h-3.5 w-3.5" aria-hidden="true" />
        <TriangleAlert v-else-if="step.state === 'overdue'" class="h-3.5 w-3.5 text-destructive" aria-hidden="true" />
        <Clock v-else class="h-3.5 w-3.5" aria-hidden="true" />
        <span>{{ TRANSITION_STEP_LABELS[step.step] }}</span>
        <span class="text-muted-foreground">{{ TRANSITION_STATE_LABELS[step.state] }}</span>
      </p>
      <div class="space-y-0.5 pl-5 text-muted-foreground">
        <p class="select-text break-words">Now: {{ step.now }}. Target: {{ step.target }}.</p>
        <p v-if="step.ends_by !== null">Ends {{ formatTimestamp(step.ends_by) }} at the latest</p>
        <template v-if="step.waits_for.length > 0">
          <p>Waits for:</p>
          <ul class="list-disc pl-4">
            <li v-for="cause in step.waits_for" :key="cause" class="select-text break-words">{{ causeText(cause) }}</li>
          </ul>
        </template>
        <p v-if="step.what_to_do !== null" class="select-text break-words text-foreground">{{ step.what_to_do }}</p>
      </div>
    </li>
  </ol>
</template>

<script setup lang="ts">
/** What still moves on one machine until only its settings in effect are in use: each step
 * with where it is, where it goes and what it waits for, in the control plane's words. */
import { Check, Clock, Loader2, TriangleAlert } from 'lucide-vue-next'
import {
  TRANSITION_STATE_LABELS,
  TRANSITION_STEP_LABELS,
  type NetworkTransition,
  type NetworkTransitionStepName,
} from '@/utils/networkSettings'

defineProps<{ transition: NetworkTransition }>()

/** A step that waits for another one names it by its identifier. */
function causeText(cause: string): string {
  return cause in TRANSITION_STEP_LABELS
    ? TRANSITION_STEP_LABELS[cause as NetworkTransitionStepName]
    : cause
}

function formatTimestamp(value: string): string {
  const parsed = new Date(value)
  return Number.isNaN(parsed.getTime()) ? value : parsed.toLocaleString()
}
</script>
