<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="max-w-lg">
      <DialogHeader>
        <DialogTitle>Update inference node software</DialogTitle>
        <DialogDescription>
          Pin an exact release for {{ nodeName }}. The node downloads it by its
          digest, installs it beside the running version, and restarts into it;
          the previous version stays for rollback. The version each node reports
          is shown per node on this page.
        </DialogDescription>
      </DialogHeader>

      <div class="space-y-3">
        <div class="rounded-md border p-3 space-y-1">
          <div class="text-xs font-medium text-muted-foreground">Running now</div>
          <div class="font-mono text-xs text-muted-foreground/70">
            {{ currentVersion || 'Not reported' }}
          </div>
        </div>

        <ApiFailureMessage v-if="offerError" :failure="offerError" class="text-xs text-destructive" data-testid="software-update-offer-error" />
        <div v-else-if="offer" class="rounded-md border p-3 space-y-1" data-testid="software-update-offer">
          <div class="text-xs font-medium text-muted-foreground">Available release</div>
          <div class="font-mono text-xs" :title="offer.manifest_sha256">
            {{ offer.version }}
          </div>
          <div v-if="offer.version === currentVersion" class="text-xs text-muted-foreground">
            This node already reports this version.
          </div>
          <!-- A node the release server says is reinstalled, not updated: its sentence
               says why and names the next step. -->
          <div
            v-else-if="offer.reinstall_reason !== null"
            class="flex items-start gap-1 text-xs text-muted-foreground"
            data-testid="software-update-reinstall-reason"
          >
            <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
            <span class="min-w-0 select-text">{{ offer.reinstall_reason }}</span>
          </div>
        </div>
        <div v-else data-testid="software-update-offer-loading">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
        </div>
      </div>

      <!-- The history: loading, failed with the reason, empty, or the attempts. -->
      <div class="space-y-2">
        <div class="text-xs font-medium text-muted-foreground">Update history</div>
        <ApiFailureMessage
          v-if="historyError !== null"
          :failure="historyError"
          class="select-text text-xs text-destructive"
          data-testid="software-update-history-error"
        />
        <p
          v-else-if="history === null"
          class="flex items-center gap-2 text-xs text-muted-foreground"
          data-testid="software-update-history-loading"
        ><Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" /></p>
        <p
          v-else-if="history.length === 0"
          class="text-xs text-muted-foreground"
          data-testid="software-update-history-empty"
        >No update of this inference node has been requested yet.</p>
        <div v-else class="max-h-64 space-y-2 overflow-y-auto pr-1">
          <div
            v-for="attempt in history"
            :key="attempt.requested_at"
            class="rounded-md border p-2 text-xs"
            :data-testid="`software-update-attempt-${attempt.version}`"
          >
            <div class="flex items-baseline justify-between gap-2">
              <span class="font-mono" data-testid="software-update-attempt-versions">
                {{ attempt.from_version ?? 'N/A' }} -> {{ attempt.version }}
              </span>
              <span class="text-muted-foreground" data-testid="software-update-attempt-outcome">
                Outcome: {{ attempt.in_flight ? 'in flight' : (attempt.outcome ?? 'N/A') }}
              </span>
            </div>
            <div class="text-muted-foreground">
              {{ attempt.requested_by ?? 'an operator' }} ·
              {{ new Date(attempt.requested_at).toLocaleString() }} ·
              {{ attempt.phases.length }} phase{{ attempt.phases.length === 1 ? '' : 's' }}
            </div>
            <!-- The outcome's reason and the error report written for it: always
                 drawn, the absence marker when the control plane stored none. -->
            <div
              class="select-text whitespace-pre-wrap break-words"
              data-testid="software-update-attempt-message"
            >Message: {{ attempt.outcome_message ?? 'N/A' }}</div>
            <div data-testid="software-update-attempt-report">
              Error report ID:
              <ShortUuid
                v-if="attempt.error_report_id !== null"
                :uuid="attempt.error_report_id"
                :to="errorReportDetailPath(attempt.error_report_id)"
                :link-title="`Error report ${attempt.error_report_id}: an error report was generated for this failure; open it, or copy the id and send it to support`"
              />
              <span v-else class="font-mono" title="No error report was written for this update">N/A</span>
            </div>
          </div>
        </div>
      </div>

      <!-- Why this node cannot be updated from here, from the control plane:
           the update action stays drawn and disabled, never hidden. -->
      <div
        v-if="unavailableReason"
        class="flex items-start gap-1 text-xs text-muted-foreground"
        data-testid="software-update-unavailable-reason"
      >
        <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
        <span class="min-w-0 select-text">{{ unavailableReason }}</span>
      </div>

      <!-- The control plane's sentence when this update puts the node into
           maintenance first: the update waits for the operator's consent. -->
      <div
        v-if="maintenanceConsent !== null"
        class="flex items-start gap-1 rounded-md border border-sky-500/40 bg-sky-500/10 p-3 text-xs"
        data-testid="software-update-maintenance-consent"
      >
        <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
        <span class="min-w-0 select-text">
          {{ maintenanceConsent }}
          <template v-if="maintenanceConsentReportId !== null">
            Error report ID:
            <router-link
              :to="errorReportDetailPath(maintenanceConsentReportId)"
              class="font-mono underline"
              data-testid="software-update-maintenance-consent-report"
            >{{ maintenanceConsentReportId }}</router-link>
          </template>
        </span>
      </div>
      <div class="flex justify-end gap-2 border-t pt-4">
        <Button variant="outline" @click="emit('update:open', false)">Close</Button>
        <Button
          v-if="offer && offer.version !== currentVersion"
          :disabled="requesting || unavailableReason !== null"
          :title="unavailableReason ?? undefined"
          data-testid="software-update-confirm"
          @click="confirm(maintenanceConsent !== null)"
        >
          <Loader2 v-if="requesting" class="h-4 w-4 animate-spin" />
          {{ maintenanceConsent !== null ? 'Update and enter maintenance' : `Update to ${offer.version}` }}
        </Button>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { Info, Loader2 } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  fetchAvailableSoftwareUpdate,
  fetchSoftwareUpdateHistory,
  maintenanceConsentRequired,
  requestSoftwareUpdate,
  type SoftwareUpdateAttempt,
  type SoftwareUpdateOffer,
} from '@/utils/inferenceNodeApiCommands'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import { errorReportDetailPath } from '@/utils/errorReports'
import { apiFailureOf, showFailureToast, type ApiFailure } from '@/utils/error'

const props = defineProps<{
  open: boolean
  nodeName: string
  inferenceNodeId: string
  currentVersion: string | null
  /** Why this node cannot be updated from the control plane; null when it can. */
  unavailableReason?: string | null
}>()

const emit = defineEmits<{ (event: 'update:open', value: boolean): void }>()

const offer = ref<SoftwareUpdateOffer | null>(null)
const offerError = ref<ApiFailure | null>(null)
const requesting = ref(false)
// The control plane's sentence when the update needs the node in maintenance first;
// null until it asked for consent.
const maintenanceConsent = ref<string | null>(null)
// The error report the consent request wrote, when one was written (the error trace
// policy decides): shown with it, so a written report can be reached.
const maintenanceConsentReportId = ref<string | null>(null)
// The node's update history: who requested each pin and how each attempt
// ended -- read fresh with the offer, shown under it. null until it arrived.
const history = ref<SoftwareUpdateAttempt[] | null>(null)
const historyError = ref<ApiFailure | null>(null)

// The offer is read fresh each time the dialog opens: it names the release the
// distribution service publishes right now, and the pin must match it exactly.
watch(
  () => props.open,
  async (open) => {
    if (!open) return // immediate covers the mounted-open case below
    offer.value = null
    offerError.value = null
    maintenanceConsent.value = null
    maintenanceConsentReportId.value = null
    history.value = null
    historyError.value = null
    try {
      offer.value = await fetchAvailableSoftwareUpdate(props.inferenceNodeId)
      maintenanceConsent.value = offer.value.maintenance_for_update_reason
    } catch (err: unknown) {
      offerError.value = apiFailureOf(err)
    }
    // The history is a separate read: an unreachable distribution service
    // still shows the node's past updates.
    try {
      history.value = (
        await fetchSoftwareUpdateHistory<{ attempts: SoftwareUpdateAttempt[] }>(
          props.inferenceNodeId,
        )
      ).attempts
    } catch (err: unknown) {
      historyError.value = apiFailureOf(err, 'The update history could not be read.')
    }
  },
  { immediate: true },
)

const unavailableReason = computed(() => props.unavailableReason ?? null)

const confirm = async (acceptMaintenance: boolean): Promise<void> => {
  if (!offer.value || unavailableReason.value !== null) return
  requesting.value = true
  try {
    await requestSoftwareUpdate(props.inferenceNodeId, offer.value, acceptMaintenance)
    toast.success(`Software update to ${offer.value.version} pinned for ${props.nodeName}`)
    emit('update:open', false)
  } catch (err: unknown) {
    // An update that puts the node into maintenance first: nothing was changed, and
    // the dialog shows why and asks again, with consent.
    const consent = maintenanceConsentRequired(err)
    if (consent !== null) {
      maintenanceConsent.value = consent.message
      maintenanceConsentReportId.value = consent.errorReportId
      return
    }
    showFailureToast(`Could not pin the software update for ${props.nodeName}`, err)
  } finally {
    requesting.value = false
  }
}
</script>
