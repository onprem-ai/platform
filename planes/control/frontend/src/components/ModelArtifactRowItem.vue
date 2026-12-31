<template>
  <!-- One artifact on one line: name, state, size and actions menu in fixed
       columns, so sizes align down a list. A downloaded row is one line; an
       active download adds its progress below its line, across the full
       width; its error opens in a dialog from the alert icon in its state
       pill. No row carries a border; hover marks it. -->
  <div
    data-testid="model-artifact-row"
    class="rounded-md px-2 py-0.5 transition-colors hover:bg-accent/50"
  >
    <div class="flex items-center gap-3">
      <div class="flex min-w-0 flex-1 items-center gap-2">
        <!-- What kind of thing the row is: a model weight directory (a
             folder) or a container image (a box). -->
        <Box
          v-if="row.kind === 'model_image'"
          class="h-3.5 w-3.5 flex-shrink-0 text-muted-foreground"
          data-testid="model-artifact-kind-icon-image"
          aria-label="Container image"
        />
        <ClipboardList
          v-else-if="row.kind === 'benchmark_file_set'"
          class="h-3.5 w-3.5 flex-shrink-0 text-muted-foreground"
          data-testid="model-artifact-kind-icon-benchmark"
          aria-label="Benchmark files directory"
        />
        <Folder
          v-else
          class="h-3.5 w-3.5 flex-shrink-0 text-muted-foreground"
          data-testid="model-artifact-kind-icon-weight"
          aria-label="Cached file set directory"
        />
        <!-- Regular weight in the muted colour: a stored artifact is a fact
             about the node, not a title, so it reads quieter than a deployed
             model's name. -->
        <span
          class="truncate text-sm text-muted-foreground"
          :class="row.kind === 'model_image' ? 'font-mono' : ''"
          :title="row.displayIdTitle"
        >{{ row.displayId }}</span>
        <!-- The state pill. When the row carries an error, the shared alert
             icon (InfoHint) rides inside the pill and opens the complete error,
             its error report id and, where allowed, its dismissal in a dialog
             (DEVELOPMENT.md, UI: compact inline, depth in a dialog). -->
        <span
          v-if="row.state.active"
          class="inline-flex items-center gap-1 whitespace-nowrap rounded-full py-0.5 pl-2 pr-1 text-xs font-semibold"
          :class="row.pillClass"
          data-testid="model-artifact-state"
        >
          <span>{{ row.state.label }}</span>
          <!-- The inference node's own status line ("Checking for a new
               snapshot ...", "Downloading 4 of 12 files") opens in a dialog
               from this icon, so the row stays one short line. Always drawn
               with the pill; the absence text when the node sent no line. -->
          <InfoHint
            :title="`${row.state.label}: ${row.displayId}`"
            :text="statusMessageText"
            data-testid="model-artifact-status-open"
          />
          <InfoHint
            v-if="visibleErrorMessage !== null"
            tone="alert"
            :title="`${row.state.label}: ${row.displayId}`"
            :text="visibleErrorMessage"
            data-testid="model-artifact-error-open"
          >
            <div class="flex flex-col gap-3" data-testid="model-artifact-error">
              <div class="whitespace-pre-wrap break-words font-mono text-xs">{{ visibleErrorMessage }}</div>
              <!-- The error report the inference node wrote for this error: what
                   an operator opens, or copies and sends to support. Always drawn
                   with the error; the absence marker when it names no report. -->
              <p class="text-xs" data-testid="model-artifact-error-report">
                Error report ID:
                <ShortUuid
                  v-if="row.state.error_report_id !== null"
                  :uuid="row.state.error_report_id"
                  :to="errorReportDetailPath(row.state.error_report_id)"
                  :link-title="`Error report ${row.state.error_report_id}: an error report was generated for this failure; open it, or copy the id and send it to support`"
                />
                <span
                  v-else
                  class="font-mono"
                  title="No error report id was recorded with this error"
                >N/A</span>
              </p>
              <!-- Hides the error only on this page and only for an error the
                   node has already moved past (the control plane's
                   `error_dismissible`): the control plane and the inference node
                   keep it, and the same leftover on a row that fails again is
                   shown again. The icon, and with it the dialog, then goes. -->
              <div v-if="row.state.error_dismissible" class="flex justify-end">
                <DialogClose as-child>
                <Button
                  data-testid="dismiss-model-artifact-error"
                  variant="outline"
                  size="sm"
                  title="Dismiss this error from this row; the download keeps running and the control plane keeps the error"
                  aria-label="Dismiss error details"
                  @click="emit('dismiss-error')"
                >Dismiss error</Button>
                </DialogClose>
              </div>
            </div>
          </InfoHint>
        </span>
        <!-- Where the artifact is, what it is related to and what uses it now,
             behind one info icon (always drawn; its tooltip says "none" when
             so): its directory or image reference, every deploy profile it is
             related to, and the inference services that run it. -->
        <Tooltip>
          <TooltipTrigger as-child>
            <span
              data-testid="model-artifact-usage"
              class="inline-flex flex-shrink-0 cursor-help text-muted-foreground"
              :aria-label="usageSummary"
              tabindex="0"
            >
              <Info class="h-3.5 w-3.5" />
            </span>
          </TooltipTrigger>
          <TooltipContent class="max-w-sm">
            <div data-testid="model-artifact-usage-details" class="flex flex-col gap-1.5 text-xs">
              <!-- Where the artifact is on the node: a weight's directory (its
                   model weights cache key), an image's reference. -->
              <div>
                <div class="font-semibold">{{ row.kind === 'model_image' ? 'Image' : 'Directory' }}</div>
                <div class="break-all font-mono" data-testid="model-artifact-location">
                  {{ row.kind === 'model_image' ? row.image?.image_reference : row.kind === 'benchmark_file_set' ? row.benchmarkFileSet?.cache_key : row.weight?.model_weights_cache_key }}
                </div>
              </div>
              <div>
                <div class="font-semibold">Related to</div>
                <div v-if="row.usage.deploy_profiles.length === 0">No deploy profile is recorded for it</div>
                <div v-for="profile in row.usage.deploy_profiles" v-else :key="`${profile.model_catalog_id}/${profile.deploy_profile_path}`">
                  {{ profileLabel(profile) }}
                </div>
              </div>
              <div>
                <div class="font-semibold">In use by</div>
                <div v-if="row.usage.inference_services.length === 0">No deployed model uses it on this inference node</div>
                <div v-for="service in row.usage.inference_services" v-else :key="service.inference_service_id">
                  {{ service.routing_model_id ?? service.inference_service_id }}
                  <span class="opacity-70">({{ profileName(service) }})</span>
                </div>
              </div>
            </div>
          </TooltipContent>
        </Tooltip>
      </div>
      <template v-if="row.state.active">
        <!-- A download that is not finished can be paused, to give another one the
             node's bandwidth; a paused one is resumed from what the node kept. -->
        <Button
          v-if="PAUSABLE_KINDS.includes(row.state.kind)"
          variant="ghost"
          size="icon-sm"
          class="size-6 flex-shrink-0"
          :title="downloadControlUnavailableReason ?? 'Pause download'"
          aria-label="Pause download"
          data-testid="model-artifact-pause"
          :disabled="pendingAction !== null || downloadControlUnavailableReason !== null"
          @click="emit('pause')"
        >
          <RefreshCw v-if="pendingAction === 'pause'" class="h-4 w-4 animate-spin" />
          <Pause v-else class="h-4 w-4" />
        </Button>
        <Button
          v-if="row.state.kind === 'paused'"
          variant="ghost"
          size="icon-sm"
          class="size-6 flex-shrink-0"
          :title="downloadControlUnavailableReason ?? 'Resume download'"
          aria-label="Resume download"
          data-testid="model-artifact-resume"
          :disabled="pendingAction !== null || downloadControlUnavailableReason !== null"
          @click="emit('resume')"
        >
          <RefreshCw v-if="pendingAction === 'resume'" class="h-4 w-4 animate-spin" />
          <Play v-else class="h-4 w-4" />
        </Button>
        <!-- A failed row and a waiting one both offer the retry: a failed
             download starts again from its terminal state, and a waiting one's
             backoff is skipped so the next attempt starts now (the operator
             pressed Retry after fixing the cause the error named). -->
        <Button
          v-if="row.state.kind === 'failed' || row.state.kind === 'retry_wait'"
          variant="ghost"
          size="icon-sm"
          class="size-6 flex-shrink-0"
          :title="downloadControlUnavailableReason ?? 'Retry download'"
          aria-label="Retry download"
          :disabled="pendingAction !== null || downloadControlUnavailableReason !== null"
          @click="emit('retry')"
        >
          <RefreshCw v-if="pendingAction === 'retry'" class="h-4 w-4 animate-spin" />
          <RotateCw v-else class="h-4 w-4" />
        </Button>
        <Button
          v-if="row.state.kind === 'failed'"
          variant="ghost"
          size="icon-sm"
          class="size-6 flex-shrink-0"
          :title="downloadControlUnavailableReason ?? 'Dismiss failed download'"
          aria-label="Dismiss failed download"
          :disabled="pendingAction !== null || downloadControlUnavailableReason !== null"
          @click="emit('dismiss')"
        >
          <RefreshCw v-if="pendingAction === 'dismiss'" class="h-4 w-4 animate-spin" />
          <X v-else class="h-4 w-4" />
        </Button>
        <Button
          v-else
          variant="ghost"
          size="icon-sm"
          class="size-6 flex-shrink-0"
          :title="downloadControlUnavailableReason ?? 'Cancel download'"
          aria-label="Cancel download"
          :disabled="pendingAction !== null || row.state.kind === 'cancelling' || row.state.kind === 'removing' || downloadControlUnavailableReason !== null"
          @click="emit('cancel')"
        >
          <RefreshCw v-if="pendingAction === 'cancel'" class="h-4 w-4 animate-spin" />
          <X v-else class="h-4 w-4" />
        </Button>
      </template>
      <span class="w-16 flex-shrink-0 whitespace-nowrap text-right text-sm tabular-nums text-muted-foreground">
        {{ row.state.size_bytes !== null ? formatSize(row.state.size_bytes) : '' }}
      </span>
      <DropdownMenu>
        <DropdownMenuTrigger as-child>
          <Button
            variant="ghost"
            size="icon-sm"
            class="size-6 flex-shrink-0"
            :title="`Actions for ${row.displayId}`"
            :aria-label="`Actions for ${row.displayId}`"
            :disabled="pendingAction === 'remove'"
          >
            <RefreshCw v-if="pendingAction === 'remove'" class="h-4 w-4 animate-spin" />
            <MoreHorizontal v-else class="h-4 w-4" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" class="min-w-[160px]">
          <DropdownMenuItem class="cursor-pointer text-xs" @click="emit('details')">
            <FileJson class="h-3.5 w-3.5" />
            Show details
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          <!-- Always drawn (DEVELOPMENT.md, UI: actions are never hidden). While
               a download runs or a deployed model uses the artifact, Delete is
               disabled with an info icon saying why; the icon takes the pointer
               back from the disabled item so its reason can be read. -->
          <DropdownMenuItem
            data-testid="model-artifact-delete"
            class="cursor-pointer text-xs text-destructive focus:text-destructive"
            :disabled="deleteBlockedReason !== null"
            @click="emit('remove')"
          >
            <Trash2 class="h-3.5 w-3.5" />
            Delete
            <Tooltip v-if="deleteBlockedReason !== null">
              <TooltipTrigger as-child>
                <span
                  class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                  :aria-label="deleteBlockedReason"
                  data-testid="model-artifact-delete-unavailable"
                >
                  <Info class="h-3.5 w-3.5" />
                </span>
              </TooltipTrigger>
              <TooltipContent class="max-w-xs">{{ deleteBlockedReason }}</TooltipContent>
            </Tooltip>
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>

    <template v-if="row.state.active">
      <!-- Progress. Shown for every non-failed row that has a transfer; a
           failed row keeps the last known progress as plain text below the
           error so the operator sees how far it got. The node's status
           message opens from the info icon in the state pill. -->
      <div v-if="row.transfer && row.state.kind !== 'failed'" class="mb-1 mt-1">
        <div class="mb-1 flex flex-wrap justify-between gap-x-4 text-xs">
          <span class="min-w-0">
            <!-- When the next attempt starts, so a waiting row answers
                 "when will it retry" beside the error that explains why
                 it waits. Null on rows that are not waiting. -->
            <span v-if="row.nextRetryText" class="text-muted-foreground">{{ row.nextRetryText }} · </span>
            {{ Math.round(row.transfer.progress_percent) }}%
            <span v-if="row.transfer.total_bytes > 0" class="text-muted-foreground">
              - {{ formatSize(row.transfer.completed_bytes) }} / {{ formatSize(row.transfer.total_bytes) }}
            </span>
          </span>
          <span v-if="row.transfer.bytes_per_second > 0" class="whitespace-nowrap">
            {{ formatSpeed(row.transfer.bytes_per_second) }}
            <span v-if="row.transfer.eta_seconds !== null && row.transfer.eta_seconds > 0" class="text-muted-foreground">
              - {{ formatEta(row.transfer.eta_seconds) }}
            </span>
          </span>
        </div>
        <div class="h-1 w-full overflow-hidden rounded-[1px] bg-secondary">
          <div
            class="h-full rounded-[1px] bg-primary transition-all"
            :style="{ width: `${Math.min(Math.max(row.transfer.progress_percent, 0), 100)}%` }"
          ></div>
        </div>
      </div>
      <div v-else-if="!row.transfer && row.state.kind !== 'failed'" class="mb-1 text-xs text-muted-foreground">
        <template v-if="row.state.kind === 'waiting_for_inference_node'">
          Requested {{ formatRequestedAt(row.requestedAt) }}; the inference node has not reported this download yet.
        </template>
        <template v-else>
          Requested {{ formatRequestedAt(row.requestedAt) }}
        </template>
      </div>

      <!-- The failed transfer's status message repeats the error, which the
           error dialog shows in full; only the progress reached is added
           here. -->
      <div v-if="row.transfer && row.state.kind === 'failed'" class="mb-1 text-xs text-muted-foreground">
        Progress: {{ Math.round(row.transfer.progress_percent) }}%
        <span v-if="row.transfer.total_bytes > 0">
          - {{ formatSize(row.transfer.completed_bytes) }} / {{ formatSize(row.transfer.total_bytes) }}
        </span>
      </div>
    </template>

  </div>
</template>

<script setup lang="ts">
/**
 * One model weight or container image row of `ModelArtifactsPanel`. The panel
 * owns the state (pending actions, dismissed errors, dialogs); this component
 * renders one row and emits what the operator clicked.
 */
import { computed } from 'vue'
import { formatDistanceToNow } from 'date-fns'
import { DialogClose } from 'reka-ui'
import { Box, ClipboardList, FileJson, Folder, Info, MoreHorizontal, Pause, Play, RefreshCw, RotateCw, Trash2, X } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import InfoHint from '@/components/InfoHint.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import { errorReportDetailPath } from '@/utils/errorReports'
import { formatSize } from '@/utils/formatSize'
import { formatEta, formatSpeed } from '@/utils/modelArtifactPhases'
import type { ArtifactInferenceService, DeployProfileKey } from '@/stores/liveStats'
import type { ModelArtifactAction, ModelArtifactRow } from '@/utils/modelArtifactRows'

const props = defineProps<{
  row: ModelArtifactRow
  /** The deploy profile whose group this row is drawn in; null in a list by
   * kind and in the group of artifacts no profile is recorded for. */
  groupDeployProfileKey: string | null
  pendingAction: ModelArtifactAction | null
  visibleErrorMessage: string | null
}>()

const emit = defineEmits<{
  (event: 'retry' | 'pause' | 'resume' | 'dismiss' | 'cancel' | 'remove' | 'details' | 'dismiss-error'): void
}>()

/** The states of a download that is not finished and can be paused. */
const PAUSABLE_KINDS: ModelArtifactRow['state']['kind'][] = [
  'queued', 'downloading', 'retry_wait', 'verifying', 'waiting_for_inference_node',
]

/** A related profile as the operator reads it: its name with the subtitle
 * that tells apart profiles sharing a name ("Qwen3.8 27B (NVFP4 · MTP)"). */
function profileLabel(profile: DeployProfileKey): string {
  const name = profile.deploy_profile_display_name ?? profile.deploy_profile_path
  return profile.deploy_profile_display_subtitle ? `${name} (${profile.deploy_profile_display_subtitle})` : name
}

/** The label of the profile a running service was deployed from, from the
 * artifact's related profiles; the profile id when it is not among them. */
function profileName(service: ArtifactInferenceService): string {
  const profile = props.row.usage.deploy_profiles.find(
    (candidate) => candidate.model_catalog_id === service.model_catalog_id
      && candidate.deploy_profile_path === service.deploy_profile_path,
  )
  return profile ? profileLabel(profile) : service.deploy_profile_path
}

/** The icon's accessible name: the same facts, in the same order, in one sentence. */
const usageSummary = computed(() => {
  const inUse = props.row.usage.inference_services
    .map((service) => service.routing_model_id ?? service.inference_service_id)
  const related = props.row.usage.deploy_profiles.map(profileLabel)
  const location = props.row.kind === 'model_image'
    ? `Image: ${props.row.image?.image_reference}. `
    : `Directory: ${props.row.kind === 'benchmark_file_set' ? props.row.benchmarkFileSet?.cache_key : props.row.weight?.model_weights_cache_key}. `
  return location
    + `Related to: ${related.length > 0 ? related.join(', ') : 'none'}. `
    + `In use by: ${inUse.length > 0 ? inUse.join(', ') : 'none'}.`
})

/** The node's status line for the dialog behind the pill's info icon. */
const statusMessageText = computed(() => {
  if (!props.row.transfer) return 'The inference node has not reported this download yet.'
  return props.row.transfer.status_message || 'The inference node reported no status line for this download.'
})

/** Why Delete is unavailable: a running download is cancelled, not deleted, and
 * an artifact a deployed model uses is refused by the control plane with the
 * reason it sent. */
const deleteBlockedReason = computed<string | null>(() => {
  if (props.row.state.active) return 'A download in progress is cancelled with the X on its row, not deleted.'
  return props.row.usage.removal_blocked_reason
})

/** Why the row's download controls (pause, resume, retry, dismiss, cancel) are unavailable: every
 * cached file set, model weights and benchmark files alike, offers them. */
const downloadControlUnavailableReason = computed<string | null>(() => null)

const formatRequestedAt = (requestedAt: string): string => {
  const parsed = new Date(requestedAt)
  if (Number.isNaN(parsed.getTime())) return requestedAt
  return formatDistanceToNow(parsed, { addSuffix: true })
}
</script>
