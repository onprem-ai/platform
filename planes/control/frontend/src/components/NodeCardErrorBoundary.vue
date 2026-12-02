<script setup lang="ts">
// One server card's error boundary. The Servers list draws one card per
// inference node, and one card that cannot be drawn must never empty the
// list: a real incident emptied the whole page because a snapshot lacked a
// field the card's template read (the control plane's per-node connection
// status), every card's render threw in turn, and the list went silently
// blank. Each card now sits inside this boundary: the failed card keeps its
// place in the list and shows the reason inside it, and the error stops here
// (onErrorCaptured returns false) instead of reaching the app handler.
//
// What the boundary catches is a defect, not a value to paper over: the
// frontend renders what the control plane sends, and a snapshot missing a
// required field means the control plane and this page were built from
// different releases. That is what the box below tells the operator, with
// the next step; the full error goes to the console with the node's id.
// Facts that are individually optional in the contract and absent from an
// older snapshot are not the boundary's business: they render as the page's
// absence marker where they appear (NodeCards.vue).
import { computed, onErrorCaptured, ref } from 'vue'
import { useRouter } from 'vue-router'
import { reportCrash } from '@/utils/crashHandlers'
import { Card, CardContent } from '@/components/ui/card'

const props = defineProps<{
  inferenceNodeId: string
  inferenceNodeDisplayName: string
}>()

// The captured render error's message; null while the card draws normally.
const drawingError = ref<string | null>(null)
// The error report of that failure: a card that cannot be drawn is a defect, and
// support needs the report as for any other.
const errorReportId = ref<string | null>(null)
const router = useRouter()

// The operator sentence, assembled here so the box renders one clean line.
const drawingSentence = computed(() => {
  return (
    `This server's card could not be drawn: ${drawingError.value}. `
    + 'Reload the page; if it stays, the control plane and this page are on '
    + 'different versions: restart the development session or update the control plane. '
    + `Error report ${errorReportId.value}.`
  )
})

onErrorCaptured((error) => {
  drawingError.value = error instanceof Error && error.message !== '' ? error.message : String(error)
  console.error(
    `Server card for inference node ${props.inferenceNodeId} (${props.inferenceNodeDisplayName}) could not be drawn:`,
    error,
  )
  errorReportId.value = reportCrash(
    error,
    { stage: 'render', component: `server card of inference node ${props.inferenceNodeId}` },
    router,
  ).errorReportId
  // Stop the propagation: the boundary has said the error where the operator
  // reads it, and the rest of the list must stay on screen.
  return false
})
</script>

<template>
  <Card
    v-if="drawingError !== null"
    class="relative w-full"
    :data-testid="`node-card-error-${inferenceNodeId}`"
  >
    <CardContent class="p-5">
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <span class="text-lg font-semibold tracking-tight">{{ inferenceNodeDisplayName }}</span>
        <span class="font-mono text-xs text-muted-foreground">Inference node id: {{ inferenceNodeId }}</span>
      </div>
      <div class="mt-3 rounded-md border border-destructive/40 bg-destructive/10 p-3 text-sm text-destructive">
        {{ drawingSentence }}
      </div>
    </CardContent>
  </Card>
  <Card
    v-else
    class="relative w-full"
  >
    <slot />
  </Card>
</template>
