<!-- src/components/InferenceNodeTargetDialog.vue -->
<template>
  <Dialog :open="open" @update:open="onOpenChange">
    <DialogContent class="max-h-[85vh] overflow-y-auto sm:max-w-3xl">
      <DialogHeader>
        <DialogTitle>Download {{ config?.display.name ?? 'model' }}</DialogTitle>
        <p
          v-if="config?.display.subtitle"
          class="text-sm text-muted-foreground"
          data-testid="target-dialog-subtitle"
        >{{ config.display.subtitle }}</p>
        <DialogDescription>
          Choose the inference node that should download the model weights and container images.
          The download runs on that inference node and can be followed on the Downloads page and
          on its server card.
        </DialogDescription>
      </DialogHeader>

      <!-- What will appear on the node, so the operator knows before choosing it: read
           from the profile's record when the dialog opens. -->
      <div
        v-if="record === null && recordFailure === null"
        class="flex items-center py-1"
        data-testid="target-dialog-downloads-loading"
      >
        <Loader2 class="h-3.5 w-3.5 animate-spin text-muted-foreground" aria-label="Loading" />
      </div>
      <ApiFailureMessage
        v-else-if="recordFailure !== null"
        :failure="recordFailure"
        data-testid="target-dialog-downloads-error"
        class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
      />
      <ul
        v-else-if="record !== null && (record.sources.length > 0 || record.images.length > 0)"
        class="flex min-w-0 flex-col gap-1 text-xs text-muted-foreground"
        data-testid="target-dialog-downloads"
      >
        <li
          v-for="source in record.sources"
          :key="`model-weight/${modelWeightInventoryKey(source)}`"
          class="flex min-w-0 items-center gap-2"
        >
          <span
            class="min-w-0 flex-1 truncate"
            :title="`${source.display.org !== null ? `${source.display.org} / ` : ''}${source.display.title}\nModel weights cache key: ${source.model_weights_cache_key}`"
          >{{ source.display.title }}</span>
          <span class="inline-flex items-center whitespace-nowrap rounded-full bg-muted px-2 py-0.5">
            {{ providerLabel(source.provider) }}
          </span>
        </li>
        <li
          v-for="image in record.images"
          :key="`model-image/${image.model_image_id}`"
          class="flex min-w-0 items-center gap-2"
        >
          <span class="min-w-0 flex-1 truncate font-mono" :title="image.model_image_id">{{ image.model_image_id }}</span>
          <span class="inline-flex items-center whitespace-nowrap rounded-full bg-muted px-2 py-0.5">
            {{ MODEL_IMAGE_LABEL }}
          </span>
        </li>
      </ul>

      <div v-if="liveStats.inferenceNodeInventory === null" class="flex items-center gap-2 py-6 text-sm text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" />
        <span>Loading inference nodes...</span>
      </div>

      <div v-else-if="rows.length === 0" class="py-6 text-center text-sm text-muted-foreground">
        <Server class="mx-auto mb-2 h-8 w-8 opacity-50" />
        <p>No inference nodes are connected</p>
        <p class="mt-1 text-xs">
          Connect an inference node on the
          <router-link
            :to="{ name: RouteNames.Servers }"
            class="underline underline-offset-2 hover:text-foreground"
            @click="onOpenChange(false)"
          >Servers page</router-link>
          first.
        </p>
      </div>

      <div v-else class="flex flex-col gap-2 pr-1">
        <button
          v-for="row in rows"
          :key="row.inferenceNodeId"
          type="button"
          :data-testid="`inference-node-row-${row.inferenceNodeId}`"
          class="flex w-full items-center justify-between gap-3 rounded-md border p-3 text-left transition-colors"
          :class="rowClass(row)"
          :disabled="row.disabledReasons.length > 0 || busy"
          :title="rowTitle(row)"
          :aria-label="`Download on ${row.displayName}`"
          :aria-describedby="rowDescribedBy(row)"
          @click="choose(row)"
        >
          <div class="flex min-w-0 flex-1 flex-col gap-1">
            <div class="flex min-w-0 items-center gap-2">
              <span class="truncate font-medium">{{ row.displayName }}</span>
              <span
                class="whitespace-nowrap rounded-full border px-2 py-0.5 text-xs font-medium"
                :class="inferenceNodeStatusClass(row.node)"
              >
                {{ inferenceNodeStatusLabel(row.node) }}
              </span>
            </div>
            <!-- A node in maintenance can still be chosen: its downloads wait and
                 continue when the maintenance ends. The control plane's sentence
                 says so on the row. -->
            <span
              v-if="row.node.maintenance_display.in_maintenance"
              data-testid="inference-node-row-maintenance"
              class="flex items-start gap-1 text-xs text-muted-foreground"
            >
              <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
              <span class="min-w-0 select-text">{{ row.node.maintenance_display.message }}</span>
            </span>
            <!-- A greyed-out row has to explain itself on screen: when the only
                 reason is a tooltip, an operator who cannot click reads that as a
                 broken control plane and goes looking for a broken node. Every
                 applicable reason is listed, not just the first that matched. -->
            <div
              v-if="row.disabledReasons.length > 0"
              :id="disabledReasonsId(row)"
              data-testid="inference-node-row-reasons"
              class="flex flex-col gap-0.5"
            >
              <span
                v-for="reason in row.disabledReasons"
                :key="reason"
                data-testid="inference-node-row-reason"
                class="flex items-start gap-1 text-xs text-muted-foreground"
              >
                <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
                <span class="min-w-0 select-text">{{ reason }}</span>
              </span>
            </div>
          </div>
          <div class="flex flex-shrink-0 items-center gap-2 text-xs text-muted-foreground">
            <template v-if="startingOnInferenceNodeId === row.inferenceNodeId">
              <Loader2 class="h-3.5 w-3.5 animate-spin" />
              <span>Starting...</span>
            </template>
            <template v-else-if="row.modelArtifactState === 'downloaded'">
              <HardDrive class="h-3.5 w-3.5" />
              <span>Downloaded</span>
            </template>
            <template v-else-if="row.modelArtifactState === 'downloading'">
              <Download class="h-3.5 w-3.5 animate-pulse" />
              <span>Downloading</span>
            </template>
            <template v-else-if="row.modelArtifactState === 'paused'">
              <Download class="h-3.5 w-3.5" />
              <span>Download paused</span>
            </template>
            <template v-else-if="row.modelArtifactState === 'failed'">
              <AlertTriangle class="h-3.5 w-3.5 text-destructive" />
              <span class="text-destructive">Download failed</span>
            </template>
            <template v-else-if="row.disabledReasons.length === 0">
              <Download class="h-3.5 w-3.5" />
              <span>Download here</span>
            </template>
          </div>
        </button>
      </div>

      <!-- The control plane's refusals are complete operator-facing sentences; they
           are shown whole and selectable, and the dialog stays open behind them. -->
      <ApiFailureMessage
        v-if="errorMessage !== null"
        :failure="errorMessage"
        data-testid="target-dialog-error"
        class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
      />

      <DialogFooter>
        <Button variant="outline" :disabled="busy" @click="onOpenChange(false)">
          Cancel
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script lang="ts">
import type { DeployProfileDisplay as ExportedDisplay } from '@/utils/modelCatalogDeployProfiles'

/** What the dialog needs about the deploy profile it downloads. The weights and images
 * it fetches are read from the profile's record when the dialog opens. */
export interface InferenceNodeTargetDialogProfile {
  /** The profile's directory from its repository's root. */
  deploy_profile_path: string
  /** The catalog the profile was listed from. */
  model_catalog_id: string
  /** The profile's name and the line the author highlights under it (the marker's
   * display.name and display.subtitle); the subtitle tells apart profiles that share
   * a name. */
  display: Pick<ExportedDisplay, 'name' | 'subtitle'>
}
</script>

<script setup lang="ts">
/**
 * Pick the inference node that downloads one deploy profile's model weights and
 * container images. Deploying has its own page (`DeployPage`),
 * because a deploy is a list of replicas across nodes, not one node.
 *
 * Inference nodes and their status come from `inference_node_inventory`, and what is
 * already downloaded from `model_artifact_inventory`. A row that cannot be chosen prints
 * every reason for it under the node name: a grey row whose reason lives only in a
 * tooltip reads as a broken control plane and sends the operator looking for a broken
 * node. The conditions are the ones the control plane's download command enforces.
 */
import { computed, ref, watch } from 'vue'
import { requestModelArtifactDownload } from '@/utils/inferenceNodeApiCommands'
import { useRouter } from 'vue-router'
import { toast } from 'vue-sonner'
import { toastBody } from '@/components/ui/sonner/toastBody'
import { AlertTriangle, Download, HardDrive, Info, Loader2, Server } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { RouteNames } from '@/router/route-names'
import { useLiveStream, type InferenceNodeOverview } from '@/stores/liveStats'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, errorReportIdOf, showFailureToast, type ApiFailure } from '@/utils/error'
import { fetchDeployProfileRecord, type DeployProfileRecord } from '@/utils/modelCatalogDeployProfiles'
import {
  inferenceNodeDisplayName,
  inferenceNodeStatusClass,
  inferenceNodeStatusLabel,
  sortInferenceNodes,
} from '@/utils/inferenceNodeStatus'
import {
  MODEL_IMAGE_LABEL,
  modelWeightInventoryKey,
  providerLabel,
} from '@/utils/modelArtifactPhases'

/** Where this dialog's deploy profile stands on one inference node, from the
 * control plane's verdict; null when nothing of it is there. */
type DeployProfileModelArtifactStateOnNode = 'downloaded' | 'downloading' | 'paused' | 'failed' | null

const props = defineProps<{
  open: boolean
  config: InferenceNodeTargetDialogProfile | null
}>()

const emit = defineEmits<{
  (event: 'update:open', open: boolean): void
  /** The control plane accepted the download on the named inference node. */
  (event: 'started', payload: { inferenceNodeId: string; inferenceNodeDisplayName: string }): void
}>()

// This dialog is not a keep-alive root, so it holds its own subscription; the
// refcount in the store makes it free when the hosting page already subscribes.
const liveStats = useLiveStream('inference_node_inventory')
const router = useRouter()

interface InferenceNodeRow {
  inferenceNodeId: string
  displayName: string
  node: InferenceNodeOverview
  modelArtifactState: DeployProfileModelArtifactStateOnNode
  /** Every reason this inference node cannot be chosen right now, in the order
   * an operator should read them; empty when it can. Shown on the row itself.
   */
  disabledReasons: string[]
}

function downloadDisabledReasons(
  displayName: string,
  modelArtifactState: DeployProfileModelArtifactStateOnNode,
): string[] {
  if (modelArtifactState === 'downloaded') {
    return [`${props.config?.display.name ?? 'This model'} is already downloaded on ${displayName}`]
  }
  if (modelArtifactState === 'downloading') {
    return [`${props.config?.display.name ?? 'This model'} is already being downloaded on ${displayName}`]
  }
  if (modelArtifactState === 'paused') {
    return [`The download of ${props.config?.display.name ?? 'this model'} is paused on ${displayName}; resume it on the Downloads page`]
  }
  if (modelArtifactState === 'failed') {
    return [`The download of ${props.config?.display.name ?? 'this model'} failed on ${displayName}; retry or dismiss it on the Downloads page`]
  }
  return []
}

function rowDisabledReasons(
  node: InferenceNodeOverview,
  displayName: string,
  modelArtifactState: DeployProfileModelArtifactStateOnNode,
): string[] {
  const reasons: string[] = []
  if (node.administrative_state === 'removed') {
    reasons.push(`${displayName} has been removed from the inference plane`)
  }
  if (node.connection_status !== 'connected') {
    reasons.push(`${displayName} is ${inferenceNodeStatusLabel(node).toLowerCase()}; it must be connected to the control plane before a download can start`)
  }
  return [...reasons, ...downloadDisabledReasons(displayName, modelArtifactState)]
}

/** The control plane's verdict for the profile on one node. */
function stateOnNode(
  config: { deploy_profile_path: string; model_catalog_id: string },
  inferenceNodeId: string,
): DeployProfileModelArtifactStateOnNode {
  const status = (liveStats.modelArtifactInventory?.deploy_profile_download_statuses ?? []).find(
    (candidate) => candidate.deploy_profile_path === config.deploy_profile_path
      && candidate.model_catalog_id === config.model_catalog_id,
  )
  if (status === undefined) return null
  const onNode = (nodes: { inference_node_id: string }[]) =>
    nodes.some((node) => node.inference_node_id === inferenceNodeId)
  if (onNode(status.failed_on)) return 'failed'
  if (onNode(status.paused_on ?? [])) return 'paused'
  if (onNode(status.downloading_on)) return 'downloading'
  if (onNode(status.downloaded_on)) return 'downloaded'
  return null
}

const rows = computed<InferenceNodeRow[]>(() => {
  const overviews = Object.values(liveStats.inferenceNodeInventory?.inference_nodes_by_id ?? {})
    .map((entry) => entry.overview)
  const config = props.config
  return sortInferenceNodes(overviews).map((node) => {
    const inferenceNodeId = node.inference_node_id
    const displayName = inferenceNodeDisplayName(node)
    const modelArtifactState = config ? stateOnNode(config, inferenceNodeId) : null
    return {
      inferenceNodeId,
      displayName,
      node,
      modelArtifactState,
      disabledReasons: rowDisabledReasons(node, displayName, modelArtifactState),
    }
  })
})

const startingOnInferenceNodeId = ref<string | null>(null)
const errorMessage = ref<ApiFailure | null>(null)

const busy = computed(() => startingOnInferenceNodeId.value !== null)

/** The profile's record: the weights and images the download fetches; null until the
 * control plane answered. */
const record = ref<DeployProfileRecord | null>(null)
const recordFailure = ref<ApiFailure | null>(null)
let recordRequest = 0

async function loadRecord(config: InferenceNodeTargetDialogProfile): Promise<void> {
  const request = ++recordRequest
  record.value = null
  recordFailure.value = null
  try {
    const answer = await fetchDeployProfileRecord(config.model_catalog_id, config.deploy_profile_path)
    if (request === recordRequest) record.value = answer
  } catch (error: unknown) {
    if (request === recordRequest) {
      recordFailure.value = apiFailureOf(error, 'What this model downloads could not be read')
    }
  }
}

// Every open starts from nothing failed, and reads what the profile downloads.
watch(
  () => [props.open, props.config?.model_catalog_id, props.config?.deploy_profile_path] as const,
  ([open]) => {
    if (!open) {
      errorMessage.value = null
      return
    }
    if (props.config) void loadRecord(props.config)
  },
  { immediate: true },
)

function rowClass(row: InferenceNodeRow): string {
  if (row.disabledReasons.length > 0) return 'cursor-not-allowed opacity-60'
  return 'hover:bg-accent/50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring'
}

/** Tooltip of a row: the reasons it cannot be chosen (the row also prints them, the
 * tooltip is for a row whose reasons scroll out of view), or the download a click
 * starts.
 */
function rowTitle(row: InferenceNodeRow): string {
  if (row.disabledReasons.length > 0) return row.disabledReasons.join('\n')
  return `Download ${props.config?.display.name ?? 'model'} on ${row.displayName}`
}

/** The reasons block a disabled row points its `aria-describedby` at. The row's
 * `aria-label` replaces its text for a screen reader, so without this link a sighted
 * operator would read the reasons and a blind one would hear only "Download on
 * gpu-host-01" and an unexplained refusal.
 */
function disabledReasonsId(row: InferenceNodeRow): string {
  return `inference-node-row-${row.inferenceNodeId}-disabled-reasons`
}

function rowDescribedBy(row: InferenceNodeRow): string | undefined {
  return row.disabledReasons.length > 0 ? disabledReasonsId(row) : undefined
}

function onOpenChange(open: boolean): void {
  if (!open && busy.value) return
  emit('update:open', open)
}

function choose(row: InferenceNodeRow): void {
  if (row.disabledReasons.length > 0 || busy.value) return
  errorMessage.value = null
  void startDownload(row)
}

async function startDownload(row: InferenceNodeRow): Promise<void> {
  const config = props.config
  if (!config) return
  startingOnInferenceNodeId.value = row.inferenceNodeId
  // One toast id, so the outcome replaces the pending toast instead of stacking.
  const toastId = toast.loading(`Starting download of ${config.display.name} on ${row.displayName}`)
  try {
    await requestModelArtifactDownload(row.inferenceNodeId, config.model_catalog_id, config.deploy_profile_path)
    toast.success(`Download started on ${row.displayName}`, {
      id: toastId,
      ...toastBody(config.display.name, [
        {
          label: 'Open downloads',
          primary: true,
          onClick: () => void router.push({
            name: RouteNames.InferenceNodeDownloads,
            params: { inferenceNodeId: row.inferenceNodeId },
          }),
        },
      ]),
    })
    emit('started', { inferenceNodeId: row.inferenceNodeId, inferenceNodeDisplayName: row.displayName })
    emit('update:open', false)
  } catch (error: unknown) {
    // One failure toast replaces the loading toast: the sentence, and the error
    // report's link whenever the control plane wrote one.
    errorMessage.value = {
      message: showFailureToast(
        `Download failed to start on ${row.displayName}`,
        error,
        'The control plane did not accept the download request',
        { toastId },
      ),
      errorReportId: errorReportIdOf(error),
    }
  } finally {
    startingOnInferenceNodeId.value = null
  }
}
</script>
