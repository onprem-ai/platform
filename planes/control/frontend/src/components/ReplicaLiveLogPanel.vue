<template>
  <div class="flex min-h-0 flex-1 flex-col gap-2">
    <ApiFailureMessage
      v-if="followError"
      :failure="followError"
      data-testid="replica-live-log-error"
      class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
    />
    <div
      v-else-if="consoleLogStreamId === null"
      class="flex items-center gap-2 text-sm text-muted-foreground"
    >
      <Loader2 class="h-4 w-4 animate-spin" />
      <span>Asking the inference node for the model's output…</span>
    </div>
    <ConsoleLogPanel
      v-else
      :key="consoleLogStreamId"
      :console-log-stream-id="consoleLogStreamId"
      title="Live logs"
      :height-class="heightClass"
      :archived="false"
      :show-header="true"
    />
  </div>
</template>

<script setup lang="ts">
/**
 * One follow of an inference service replica's output, for as long as this
 * component is mounted (docs/proposals/console-log-follow.md).
 *
 * Mounting asks the control plane to follow the replica; the answer is the
 * console log stream the node streams into, which the panel subscribes to
 * like any other. While mounted, the follow's lease is renewed on an interval
 * shorter than the lease; unmounting stops it. A browser that vanishes
 * without unmounting simply stops renewing, and the inference node ends the
 * follow when the lease passes -- nothing has to notice the disconnect.
 */
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import ConsoleLogPanel from '@/components/ConsoleLogPanel.vue'
import {
  CONSOLE_LOG_FOLLOW_RENEW_INTERVAL_MILLISECONDS,
  followInferenceServiceReplicaOutput,
  renewInferenceServiceReplicaOutputFollow,
  stopInferenceServiceReplicaOutputFollow,
} from '@/utils/consoleLogCommands'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, formatApiErrorWithReport, type ApiFailure } from '@/utils/error'

const props = withDefaults(defineProps<{
  inferenceServiceReplicaId: string
  heightClass?: string
}>(), {
  heightClass: 'h-60',
})

const consoleLogStreamId = ref<string | null>(null)
const followError = ref<ApiFailure | null>(null)
let renewTimer: ReturnType<typeof setInterval> | null = null
let unmounted = false

/** The failure, said after what could not be done, with the error report it carried. */
function prefixedFailure(what: string, err: unknown): ApiFailure {
  const failure = apiFailureOf(err, 'the control plane gave no reason')
  return { message: `${what}: ${failure.message}`, errorReportId: failure.errorReportId }
}

async function renew(): Promise<void> {
  const streamId = consoleLogStreamId.value
  if (streamId === null) return
  try {
    await renewInferenceServiceReplicaOutputFollow(streamId)
  } catch (err: unknown) {
    // The stream on screen keeps what it showed; the reason the follow could
    // not be kept alive is said above it, and the renewals stop.
    followError.value = prefixedFailure('The live logs could not be kept open', err)
    stopRenewing()
  }
}

function stopRenewing(): void {
  if (renewTimer !== null) {
    clearInterval(renewTimer)
    renewTimer = null
  }
}

onMounted(async () => {
  try {
    const follow = await followInferenceServiceReplicaOutput(props.inferenceServiceReplicaId)
    if (unmounted) {
      // Closed while the request was in flight: the follow it started is
      // stopped at once rather than left to its lease.
      stopFollow(follow.console_log_stream_id)
      return
    }
    consoleLogStreamId.value = follow.console_log_stream_id
    renewTimer = setInterval(() => { void renew() }, CONSOLE_LOG_FOLLOW_RENEW_INTERVAL_MILLISECONDS)
  } catch (err: unknown) {
    followError.value = prefixedFailure('The live logs could not be opened', err)
  }
})

onBeforeUnmount(() => {
  unmounted = true
  stopRenewing()
  const streamId = consoleLogStreamId.value
  if (streamId !== null) stopFollow(streamId)
})

/** Stop one follow. Best effort by design: the lease ends a follow whose stop
 * never arrives, so a failed stop costs the inference node at most one lease
 * period -- the reason is still logged whole, never dropped. */
function stopFollow(streamId: string): void {
  stopInferenceServiceReplicaOutputFollow(streamId).catch((err: unknown) => {
    console.warn(
      `Stopping the live logs of stream ${streamId} failed; the inference node ends them when their lease passes: ${formatApiErrorWithReport(err, 'the control plane gave no reason')}`,
    )
  })
}
</script>
