<!-- src/components/ControlPlaneSoftwareUpdateCard.vue -->
<template>
  <Card data-testid="control-plane-software-update">
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <ArrowUpCircle class="h-5 w-5" />
        Control plane software
        <!-- What the table shows, one click away. -->
        <InfoHint :text="CONTROL_PLANE_SOFTWARE_INFO" data-testid="control-plane-software-info" />
      </CardTitle>
    </CardHeader>
    <CardContent class="space-y-4">
      <!-- One row per control-plane machine, with the columns the inference node
           table shares. The control plane updates as one deployment: Update on any
           row starts the same update. -->
      <SoftwareComponentTable
        :rows="machines"
        :row-key="(machine) => machine.control_plane_node_id"
        empty-text="No control plane machine is registered."
        test-id="control-plane-machines"
        @update="confirmOpen = true"
      >
        <template #status="{ row }">
          <span v-if="status?.in_progress" class="inline-flex items-center gap-1">
            <Loader2 class="h-3 w-3 animate-spin" />
            {{ controlPlaneUpdatePhaseLabel(status.in_progress.phase) }}
          </span>
          <template v-else>{{ row.status ?? 'N/A' }}</template>
        </template>
      </SoftwareComponentTable>

      <!-- The running update's message, as the updater wrote it, while one runs. -->
      <p
        v-if="status?.in_progress"
        data-testid="control-plane-update-progress"
        class="text-xs text-muted-foreground"
      >{{ status.in_progress.message }}</p>

      <!-- While an update runs, the control plane restarts and does not answer for about a
           minute: that is the update, not a failure. Shown until it answers again; only a
           silence longer than RESTART_GRACE_MILLISECONDS becomes the failure below. -->
      <p
        v-if="restarting"
        data-testid="control-plane-update-restarting"
        class="flex items-center gap-2 text-xs text-muted-foreground"
      >
        <Loader2 class="h-3 w-3 animate-spin" aria-hidden="true" />
        The control plane is restarting for the update and does not answer for about a minute.
        This page reconnects on its own.
      </p>

      <ApiFailureMessage
        v-if="machinesError !== null"
        :failure="machinesError"
        data-testid="control-plane-machines-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />

      <ApiFailureMessage
        v-if="errorMessage !== null"
        :failure="errorMessage"
        data-testid="control-plane-update-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
    </CardContent>
  </Card>

  <!-- The control plane's update history, opened from the Updates page's menu. -->
  <Dialog v-model:open="historyOpen">
    <DialogContent class="sm:max-w-2xl">
      <DialogHeader>
        <DialogTitle>Control plane update history</DialogTitle>
        <DialogDescription>
          The control plane's recent updates: from which version to which, how each ended,
          and when and by whom it was requested.
        </DialogDescription>
      </DialogHeader>
      <div class="max-h-[60vh] space-y-2 overflow-y-auto">
        <!-- Not answered yet is loading, never "no update yet". -->
        <p
          v-if="status === null"
          data-testid="control-plane-update-history-loading"
          class="flex items-center gap-2 text-xs text-muted-foreground"
        ><Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" /></p>
        <p
          v-else-if="status.attempts.length === 0"
          data-testid="control-plane-update-history-empty"
          class="text-xs text-muted-foreground"
        >No update of the control plane has been requested yet.</p>
        <ul v-else class="space-y-2" data-testid="control-plane-update-history">
          <li
            v-for="attempt in status.attempts"
            :key="attempt.control_plane_software_update_request_id"
            class="rounded border p-2 text-xs"
          >
            <div class="flex flex-wrap items-center gap-2">
              <span class="font-mono">{{ attempt.from_version }} → {{ attempt.target_version }}</span>
              <span class="font-medium">{{ controlPlaneUpdatePhaseLabel(attempt.outcome) }}</span>
              <span class="text-muted-foreground">
                {{ formatTimestamp(attempt.requested_at) }} by {{ attempt.requested_by ?? 'a removed user' }}
              </span>
            </div>
            <p v-if="attempt.outcome_message" class="mt-1 select-text whitespace-pre-wrap break-words text-muted-foreground">
              {{ attempt.outcome_message }}
            </p>
            <RouterLink
              v-if="attempt.error_report_id !== null"
              :to="errorReportDetailPath(attempt.error_report_id)"
              class="mt-1 inline-block font-mono text-primary underline"
              :title="`Error report ${attempt.error_report_id}: open it, or send the id to support`"
            >Error report {{ attempt.error_report_id }}</RouterLink>
          </li>
        </ul>
      </div>
    </DialogContent>
  </Dialog>

  <Dialog v-model:open="confirmOpen">
    <DialogContent>
      <DialogHeader>
        <DialogTitle>
          <template v-if="status?.offered">Update the control plane to {{ status.offered.version }}?</template>
          <template v-else>Update the control plane</template>
        </DialogTitle>
        <DialogDescription v-if="status?.offered">
          The control plane downloads {{ status.offered.version }} while it keeps serving, updates its
          database, and switches over. This page and the API are unavailable for about a minute
          during the switch; inference nodes and the models they serve keep running. If the new
          version does not start, the control plane goes back to {{ status.installed_version }}
          on its own.
        </DialogDescription>
        <DialogDescription v-else-if="status === null">
          <Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" />
        </DialogDescription>
        <DialogDescription v-else>
          {{ status.offer_unavailable_reason ?? 'No release is offered.' }}
        </DialogDescription>
      </DialogHeader>
      <DialogFooter>
        <Button variant="outline" :disabled="starting" @click="confirmOpen = false">Cancel</Button>
        <Button
          data-testid="control-plane-update-confirm"
          :disabled="starting || !status?.offered"
          @click="startUpdate"
        >
          <Loader2 v-if="starting" class="h-4 w-4 mr-2 animate-spin" />
          Update
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Control plane software" section: the version running, the
 * release offered, the update's progress while it runs, and, in a dialog the Updates
 * page's menu opens, the last attempts.
 *
 * While an update runs this page loses its connection for the switch; the status poll
 * keeps asking, and the answer that comes back is the new version's (or the previous
 * one's, after a rollback). When the update ended well, the page is loaded again: this
 * tab still holds the previous release's UI. Whether an update can start, and why not, is the control
 * plane's answer (`update_unavailable_reason`): this card shows it and computes nothing.
 */
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { ArrowUpCircle, Loader2 } from 'lucide-vue-next'
import SoftwareComponentTable from '@/components/SoftwareComponentTable.vue'
import {
  fetchControlPlaneMachineSoftware,
  type ControlPlaneMachineView,
} from '@/utils/softwareComponents'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { apiFailureOf, controlPlaneDidNotAnswer, errorReportIdOf, showFailureToast, type ApiFailure } from '@/utils/error'
import { reloadPage } from '@/utils/loadPage'
import { errorReportDetailPath } from '@/utils/errorReports'
import {
  controlPlaneUpdatePhaseLabel,
  fetchControlPlaneSoftwareUpdateStatus,
  requestControlPlaneSoftwareUpdate,
  type ControlPlaneSoftwareUpdateStatus,
} from '@/utils/controlPlaneUpdateCommands'

/** What the control plane's table shows, behind the info icon beside its title. */
const CONTROL_PLANE_SOFTWARE_INFO =
  'The version each control plane machine runs, and the release it is offered: the same '
  + 'release the inference nodes are offered. The control plane updates as one: Update on '
  + 'any machine updates them all.'

/** How often the status is asked for: often while an update runs, rarely otherwise. */
const RUNNING_POLL_MILLISECONDS = 2000
const IDLE_POLL_MILLISECONDS = 30000
/** How long a running update may leave the control plane silent before the silence is
 * shown as a failure. The switch usually takes about a minute, but the new release may
 * take up to 5 minutes to become healthy, and going back (stop, database put back, 5
 * minutes again) writes no status: the same 30 minutes the backend and the updater give
 * the restart (UPDATER_RESTART_DEADLINE, RESTART_DEADLINE). */
const RESTART_GRACE_MILLISECONDS = 30 * 60 * 1000

/** The control-plane machines' table, its own read: null until it answered. */
const machines = ref<ControlPlaneMachineView[] | null>(null)
const machinesError = ref<ApiFailure | null>(null)

async function refreshMachines(): Promise<void> {
  try {
    machines.value = await fetchControlPlaneMachineSoftware()
    machinesError.value = null
  } catch (error) {
    machinesError.value = apiFailureOf(error, 'The control plane machines could not be read.')
  }
}

const status = ref<ControlPlaneSoftwareUpdateStatus | null>(null)
const errorMessage = ref<ApiFailure | null>(null)
const starting = ref(false)
/** True while a running update leaves the control plane silent within the grace period. */
const restarting = ref(false)
/** When the current silence began (Date.now()), null while the control plane answers. */
let silentSince: number | null = null
const confirmOpen = ref(false)
/** The update history dialog, opened from the Updates page's menu. */
const historyOpen = ref(false)
let pollHandle: number | null = null
let unmounted = false

function formatTimestamp(value: string): string {
  const parsed = new Date(value)
  return Number.isNaN(parsed.getTime()) ? value : parsed.toLocaleString()
}

/** What the machines' rows show of the last update: its phase, and how it ended. */
function lastUpdateOf(value: ControlPlaneSoftwareUpdateStatus | null): string {
  const attempt = value?.attempts[0]
  return JSON.stringify([
    value?.in_progress?.phase ?? null,
    attempt?.control_plane_software_update_request_id ?? null,
    attempt?.outcome ?? null,
  ])
}

/** The release this page's UI is taken to come from: the one installed when it first asked. */
let loadedRelease: string | null = null

/** Loads the page again once an update ended with another release installed: this tab
 * still holds the previous release's UI. While the update runs it waits, because the new
 * release may still go back. */
function reloadForNewRelease(current: ControlPlaneSoftwareUpdateStatus): void {
  if (current.in_progress !== null) return
  const previousRelease = loadedRelease
  loadedRelease = current.installed_version
  if (previousRelease !== null && previousRelease !== loadedRelease) reloadPage()
}

async function refreshStatus(): Promise<void> {
  try {
    const previousUpdate = lastUpdateOf(status.value)
    status.value = await fetchControlPlaneSoftwareUpdateStatus()
    loadedRelease ??= status.value.installed_version
    reloadForNewRelease(status.value)
    // An update started, moved on or ended: the machines' rows changed with it. The
    // first status counts too: reading it may have recorded the end of an update the
    // machines were read without.
    if (lastUpdateOf(status.value) !== previousUpdate) void refreshMachines()
    errorMessage.value = null
    restarting.value = false
    silentSince = null
  } catch (error) {
    // While an update runs the control plane restarts, and the proxy in front of it
    // answers 502 with no explanation (or nothing answers at all) until the new
    // version is up. That silence is the update itself: it shows as restarting, and
    // only a silence longer than the grace period is shown as the failure it then is.
    const updateRunning = status.value?.in_progress !== null && status.value?.in_progress !== undefined
    if (updateRunning && controlPlaneDidNotAnswer(error)) {
      const now = Date.now()
      silentSince ??= now
      if (now - silentSince < RESTART_GRACE_MILLISECONDS) {
        restarting.value = true
        errorMessage.value = null
        schedule()
        return
      }
    }
    restarting.value = false
    errorMessage.value = apiFailureOf(error, 'The control plane did not answer.')
  }
  schedule()
}

function schedule(): void {
  if (unmounted) return
  if (pollHandle !== null) window.clearTimeout(pollHandle)
  const running = status.value?.in_progress !== null && status.value?.in_progress !== undefined
  pollHandle = window.setTimeout(
    () => void refreshStatus(),
    running || starting.value ? RUNNING_POLL_MILLISECONDS : IDLE_POLL_MILLISECONDS,
  )
}

async function startUpdate(): Promise<void> {
  const offered = status.value?.offered
  if (!offered) return
  starting.value = true
  try {
    await requestControlPlaneSoftwareUpdate(offered)
    confirmOpen.value = false
    await refreshStatus()
    void refreshMachines()
  } catch (error) {
    errorMessage.value = {
      message: showFailureToast(
        'The control plane update did not start',
        error,
        'The control plane did not answer.',
      ),
      errorReportId: errorReportIdOf(error),
    }
  } finally {
    starting.value = false
  }
}

// The machines and the update status are two reads: each fills its own part.
onMounted(() => {
  void refreshMachines()
  void refreshStatus()
})

// The offer depends on the update channel: the Updates page asks again after the
// channel was saved.
defineExpose({
  /** The offer changed (the channel was saved): read the machines and the status again. */
  refreshAll: () => {
    void refreshMachines()
    void refreshStatus()
  },
  refreshStatus,
  /** The history comes with the status this card polls, so the card shows it. */
  openHistory: () => { historyOpen.value = true },
})

onBeforeUnmount(() => {
  unmounted = true
  if (pollHandle !== null) window.clearTimeout(pollHandle)
})
</script>
