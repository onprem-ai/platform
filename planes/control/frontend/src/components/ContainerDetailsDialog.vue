<!-- src/components/ContainerDetailsDialog.vue -->
<template>
  <Dialog :open="container !== null" @update:open="(open: boolean) => { if (!open) emit('close') }">
    <!-- Full height from the start, so it does not jump taller when the
         inspect arrives; the content scrolls inside. content-start keeps the
         rows at their own heights instead of stretching them. -->
    <DialogContent v-if="container !== null" class="h-[90vh] max-h-[90vh] w-[min(96vw,80rem)] max-w-none grid-cols-[minmax(0,1fr)] content-start overflow-y-auto overflow-x-hidden">
      <DialogHeader class="relative pr-8">
        <DialogTitle data-testid="container-details-title">Container: {{ container.name }}</DialogTitle>
        <DialogDescription>{{ describeContainerStatus(container) }}</DialogDescription>
        <DialogClose
          class="absolute right-0 top-0 rounded-sm text-muted-foreground transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
          aria-label="Close"
          title="Close"
          data-testid="container-details-close"
        >
          <X class="h-4 w-4" />
        </DialogClose>
      </DialogHeader>

      <!-- Every fact the control plane joined onto this container, each under the
           name of what it is, so no line has to explain itself. -->
      <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-2 text-sm" data-testid="container-details">
        <template v-if="container.started_at">
          <dt class="text-muted-foreground">Started</dt>
          <dd data-testid="container-details-started">{{ new Date(container.started_at).toLocaleString() }}</dd>
        </template>

        <template v-if="container.status_message">
          <dt class="text-muted-foreground">
            {{ container.state === 'CONTAINER_STATE_RUNNING' ? 'Health check' : 'Status' }}
          </dt>
          <dd class="select-text break-words" data-testid="container-details-status-message">
            {{ container.status_message }}
          </dd>
        </template>

        <template v-if="container.model_image_id">
          <dt class="text-muted-foreground">Image</dt>
          <dd class="select-text break-all font-mono text-xs" data-testid="container-details-image">
            {{ container.model_image_id }}
          </dd>
        </template>

        <template v-if="container.finished_at">
          <dt class="text-muted-foreground">Stopped</dt>
          <dd data-testid="container-details-finished">{{ new Date(container.finished_at).toLocaleString() }}</dd>
        </template>

        <template v-if="container.oom_killed">
          <dt class="text-muted-foreground">Out of memory</dt>
          <dd class="flex items-start gap-1 text-amber-700 dark:text-amber-500" data-testid="container-details-oom">
            <AlertTriangle class="mt-0.5 h-3.5 w-3.5 flex-shrink-0" />
            The kernel killed its process for running out of memory.
          </dd>
        </template>

        <template v-if="container.restart_count > 0">
          <dt class="text-muted-foreground">Restarts</dt>
          <dd data-testid="container-details-restarts">{{ container.restart_count }}</dd>
        </template>

        <template v-if="container.port_allocations.length > 0">
          <dt class="text-muted-foreground">Ports</dt>
          <dd class="space-y-2" data-testid="container-details-ports">
            <PublishedPortLine
              v-for="port in container.port_allocations"
              :key="`${port.container_port}/${port.protocol}`"
              :port="port"
              explanation-inline
            />
          </dd>
        </template>
      </dl>

      <!-- What the container runtime on the node calls it, for an operator on the
           machine: `docker ps`, `docker logs <name>`, `docker inspect <id>`. Always
           drawn; N/A when the node does not report it (not a container, or the
           runtime no longer knows it). -->
      <div class="space-y-2 border-t pt-3">
        <div class="text-xs font-medium text-muted-foreground">On the inference node</div>
        <dl class="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-4 gap-y-2 text-sm" data-testid="container-details-runtime">
          <dt class="text-muted-foreground">Container name</dt>
          <dd class="flex min-w-0 items-center gap-1" data-testid="container-details-runtime-name">
            <template v-if="container.runtime_container_name">
              <span class="select-text break-all font-mono text-xs">{{ container.runtime_container_name }}</span>
              <CopyButton :value="container.runtime_container_name" label="the container name" />
            </template>
            <span v-else class="text-muted-foreground">N/A</span>
          </dd>

          <dt class="text-muted-foreground">Container id</dt>
          <dd class="flex min-w-0 items-center gap-1" data-testid="container-details-runtime-id">
            <template v-if="container.runtime_container_id">
              <span class="select-text break-all font-mono text-xs">{{ container.runtime_container_id }}</span>
              <CopyButton :value="container.runtime_container_id" label="the container id" />
            </template>
            <span v-else class="text-muted-foreground">N/A</span>
          </dd>

          <dt class="text-muted-foreground">Image id</dt>
          <dd class="flex min-w-0 items-center gap-1" data-testid="container-details-runtime-image">
            <template v-if="container.runtime_image_id">
              <span class="select-text break-all font-mono text-xs">{{ container.runtime_image_id }}</span>
              <CopyButton :value="container.runtime_image_id" label="the image id" />
            </template>
            <span v-else class="text-muted-foreground">N/A</span>
          </dd>

        </dl>
      </div>

      <!-- Read from the inference node when the dialog opens, and again on Refresh:
           the container's mounts with the free space of the disk under each, the
           processes running in it, and the runtime's whole inspect. Every part is
           always drawn; while reading it says so, and a failed read says why. -->
      <!-- min-w-0 down to the editor: a grid or flex child grows to its widest
           line otherwise, and the whole dialog scrolls sideways instead of the
           editor. -->
      <div class="min-w-0 space-y-3 border-t pt-3" data-testid="container-inspect">
        <div class="flex items-center justify-between gap-2">
          <div class="text-xs font-medium text-muted-foreground">Read from the inference node</div>
          <Button
            size="sm"
            variant="outline"
            :disabled="inspectState.loading"
            data-testid="container-inspect-refresh"
            @click="readInspect"
          >
            <RefreshCw class="mr-1 h-3.5 w-3.5" :class="inspectState.loading ? 'animate-spin' : ''" />
            Refresh
          </Button>
        </div>
        <p class="text-xs" data-testid="container-inspect-status">
          <span v-if="inspectState.loading" class="inline-flex items-center gap-1 text-muted-foreground">
            <Loader2 class="h-3 w-3 animate-spin" /> Reading from the inference node...
          </span>
          <span v-else-if="inspectState.error !== null" class="select-text break-words text-destructive" data-testid="container-inspect-error">
            {{ inspectState.error }}
            <template v-if="inspectState.errorReportId !== null">
              Error report:
              <RouterLink
                :to="errorReportDetailPath(inspectState.errorReportId)"
                class="font-mono underline underline-offset-2"
                :title="`Error report ${inspectState.errorReportId}: open it, or send the id to support`"
              >{{ inspectState.errorReportId }}</RouterLink>
            </template>
          </span>
          <span v-else-if="inspectState.view !== null" class="text-muted-foreground">
            Read at {{ new Date(inspectState.view.observed_at).toLocaleString() }}
          </span>
          <span v-else class="text-muted-foreground">N/A</span>
        </p>

        <div class="space-y-1">
          <div class="text-sm font-medium">Volumes</div>
          <ul class="space-y-1 text-sm" data-testid="container-inspect-volumes">
            <template v-if="inspectState.view !== null && inspectState.view.mounts.length > 0">
              <li
                v-for="mount in inspectState.view.mounts"
                :key="`${mount.source}->${mount.destination}`"
                class="select-text"
                data-testid="container-inspect-volume"
              >
                <span class="break-all font-mono text-xs">{{ mount.source || 'N/A' }} → {{ mount.destination }}</span>
                <span class="text-muted-foreground"> ({{ mount.read_only ? 'read-only' : 'read-write' }})</span>
                <div class="text-xs text-muted-foreground" data-testid="container-inspect-volume-space">
                  <template v-if="mount.filesystem_available_bytes !== null && mount.filesystem_total_bytes !== null">
                    <span class="text-foreground">{{ formatSize(mount.filesystem_available_bytes) }}</span> free of
                    <span class="text-foreground">{{ formatSize(mount.filesystem_total_bytes) }}</span>
                    <template v-if="mount.filesystem_mount_point"> on {{ mount.filesystem_mount_point }}</template>
                    <template v-if="mount.filesystem_device"> ({{ mount.filesystem_device }})</template>
                  </template>
                  <span v-else-if="mount.filesystem_error" class="break-words">{{ mount.filesystem_error }}</span>
                  <template v-else>N/A</template>
                </div>
              </li>
            </template>
            <li v-else class="text-muted-foreground">{{ inspectAbsence('No volumes') }}</li>
          </ul>
        </div>

        <div class="space-y-1">
          <div class="text-sm font-medium">Processes</div>
          <div class="max-h-48 overflow-auto" data-testid="container-inspect-processes">
            <table
              v-if="inspectState.view !== null && inspectState.view.processes.length > 0"
              class="w-full text-left font-mono text-xs"
            >
              <thead>
                <tr class="text-muted-foreground">
                  <th v-for="title in inspectState.view.process_titles" :key="title" class="whitespace-nowrap pr-3 font-normal">{{ title }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(row, rowIndex) in inspectState.view.processes" :key="rowIndex" class="select-text align-top">
                  <td v-for="(value, columnIndex) in row" :key="columnIndex" class="break-all pr-3">{{ value }}</td>
                </tr>
              </tbody>
            </table>
            <p v-else class="text-sm text-muted-foreground">{{ inspectAbsence('No processes running') }}</p>
          </div>
        </div>

        <div class="min-w-0 space-y-1">
          <div class="flex items-center gap-1 text-sm font-medium">
            Docker inspect
            <!-- Always drawn; disabled, saying why, until there is an inspect to copy. -->
            <CopyButton
              :value="prettyInspectJson"
              label="the Docker inspect output"
              :disabled="inspectState.view === null"
              :title="inspectState.view === null
                ? 'Nothing to copy: the container has not been read from the inference node'
                : 'Copy the Docker inspect output'"
              data-testid="container-inspect-copy"
            />
          </div>
          <!-- Highlighted, read-only; as wide as the dialog, scrolling inside
               itself both ways. min-w-0 keeps a long line from widening the
               dialog instead of scrolling. -->
          <JsonCodeView
            v-if="inspectState.view !== null"
            :value="inspectDocument"
            max-height="60vh"
            data-testid="container-inspect-json"
          />
          <p v-else class="text-sm text-muted-foreground" data-testid="container-inspect-json-absent">{{ inspectAbsence('N/A') }}</p>
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * One container's details, opened from the info icon on its line in the server card:
 * when it started and stopped, the inference node's own line for it (what the health
 * check answered, or why the container stopped), whether it ran out of memory, how often
 * it restarted, the model image it runs, and the ports it publishes; then what the
 * container runtime on the node calls it -- its name, id and image id -- for an operator
 * working on the machine. Those come from the node's live reports. The rest is read from
 * the inference node when the dialog opens (and on Refresh): the container's volumes with
 * the free space of the disk under each, the processes running in it, and the runtime's
 * whole inspect with every environment variable value redacted on the node. The card
 * keeps the one-line status; this dialog holds the rest.
 */
import { computed, reactive, watch } from 'vue'
import { RouterLink } from 'vue-router'
import {
  Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { AlertTriangle, Loader2, RefreshCw, X } from 'lucide-vue-next'
import { DialogClose } from 'reka-ui'
import CopyButton from '@/components/CopyButton.vue'
import JsonCodeView from '@/components/JsonCodeView.vue'
import PublishedPortLine from '@/components/PublishedPortLine.vue'
import type { ContainerStatusView } from '@/stores/liveStats'
import { inspectContainer, type ContainerInspectView } from '@/utils/containerInspectCommands'
import { apiFailureOf } from '@/utils/error'
import { errorReportDetailPath } from '@/utils/errorReports'
import { formatSize } from '@/utils/formatSize'
import { describeContainerStatus } from '@/utils/inferenceServiceReplicaPhases'

const props = defineProps<{
  /** The container shown; null while the dialog is closed. */
  container: ContainerStatusView | null
  /** The inference node and replica the container belongs to: what the inspect asks. */
  inferenceNodeId: string
  inferenceServiceReplicaId: string | null
}>()

const emit = defineEmits<{
  (event: 'close'): void
}>()

interface InspectState {
  loading: boolean
  error: string | null
  errorReportId: string | null
  view: ContainerInspectView | null
}

const inspectState = reactive<InspectState>({ loading: false, error: null, errorReportId: null, view: null })

/** Which read is current: an answer for a container the dialog no longer shows (it was
 * closed, or reopened on another one) is dropped rather than drawn under the wrong title. */
let inspectSequence = 0

/** The container the dialog asks about, as one key: the live snapshot replaces the
 * container object on every push, and only a different container is a new read. */
const inspectTarget = computed(() =>
  props.container !== null && props.inferenceServiceReplicaId !== null
    ? { inferenceServiceReplicaId: props.inferenceServiceReplicaId, containerName: props.container.name }
    : null,
)

async function readInspect(): Promise<void> {
  const target = inspectTarget.value
  if (target === null) return
  const sequence = ++inspectSequence
  inspectState.loading = true
  inspectState.error = null
  inspectState.errorReportId = null
  try {
    const view = await inspectContainer({
      inference_node_id: props.inferenceNodeId,
      inference_service_replica_id: target.inferenceServiceReplicaId,
      container_name: target.containerName,
    })
    if (sequence !== inspectSequence) return
    inspectState.view = view
  } catch (error) {
    if (sequence !== inspectSequence) return
    inspectState.view = null
    // The sentence and the report id are kept apart: the template shows the id once,
    // as the link that opens the report.
    const failure = apiFailureOf(error, 'The container could not be read from the inference node.')
    inspectState.error = failure.message
    inspectState.errorReportId = failure.errorReportId
  } finally {
    if (sequence === inspectSequence) inspectState.loading = false
  }
}

watch(
  () => (inspectTarget.value === null
    ? null
    : `${props.inferenceNodeId}/${inspectTarget.value.inferenceServiceReplicaId}/${inspectTarget.value.containerName}`),
  (key) => {
    inspectSequence += 1
    inspectState.loading = false
    inspectState.error = null
    inspectState.errorReportId = null
    inspectState.view = null
    if (key !== null) void readInspect()
  },
  { immediate: true },
)

/** What a part of the inspect shows while it has nothing to list: reading, the read
 * failed (the reason is above), or the container genuinely has none. */
function inspectAbsence(none: string): string {
  if (inspectState.loading) return 'Reading...'
  if (inspectState.view === null) return 'N/A'
  return none
}

/** The inspect as the runtime's own `docker inspect` prints it: indented JSON. */
/** The inspect as a value for the highlighted view: parsed JSON, or the node's text
 * as it came when it is not JSON, nothing hidden. */
const inspectDocument = computed<unknown>(() => {
  const text = inspectState.view?.inspect_json ?? ''
  try {
    return JSON.parse(text)
  } catch {
    return text
  }
})
const prettyInspectJson = computed(() => {
  const text = inspectState.view?.inspect_json ?? ''
  try {
    return JSON.stringify(JSON.parse(text), null, 2)
  } catch {
    // Not JSON after all: shown as the node sent it, nothing hidden.
    return text
  }
})
</script>
