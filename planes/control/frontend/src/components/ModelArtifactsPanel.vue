<template>
  <div class="min-w-0 flex flex-col gap-4">
    <div v-if="snapshot === null" class="flex items-center gap-1 text-xs text-muted-foreground">
      <Loader2 class="h-3 w-3 animate-spin" />
      <span>Loading downloads...</span>
    </div>

    <template v-else>
      <!-- By kind (the default): every model weight directory under "Cached
           model weights" and every container image under "Cached container
           images", each once, with its storage location on the heading line.
           Each kind's title sits above one card framed as a deployed
           model's card is.
           The same artifacts by deploy profile are the other grouping below. -->
      <template v-if="grouping === 'by-kind'">
        <div
          v-for="kindGroup in kindGroups"
          :key="kindGroup.kind"
          :data-testid="`model-artifact-kind-${kindGroup.kind}`"
          class="min-w-0 space-y-2"
        >
          <!-- The title above the card, as "Deployed models:" sits above its
               cards; the kind's storage on the same line. -->
          <div class="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
            <div class="text-sm font-semibold text-muted-foreground">{{ kindGroup.heading }}:</div>
            <div
              data-testid="model-artifact-storage"
              class="flex items-center gap-1 text-xs whitespace-nowrap"
              :class="kindGroup.storageLine.storage?.error ? 'text-amber-600 dark:text-amber-300' : 'text-muted-foreground'"
              :title="storageTitle(kindGroup.storageLine)"
            >
              <AlertTriangle v-if="kindGroup.storageLine.storage?.error" class="h-3 w-3" />
              <HardDrive v-else class="h-3 w-3" />
              <template v-if="kindGroup.storageLine.storage === null">
                <span>N/A</span>
              </template>
              <template v-else-if="kindGroup.storageLine.storage.error">
                <span>Storage unavailable</span>
              </template>
              <template v-else>
                <span>{{ formatSize(kindGroup.storageLine.storage.used_bytes) }} used</span>
                <span>·</span>
                <span>{{ formatSize(kindGroup.storageLine.storage.available_bytes) }} available</span>
                <span v-if="!kindGroup.storageLine.storage.writable" class="text-amber-600 dark:text-amber-300">· read-only</span>
              </template>
            </div>
          </div>
          <div
            :data-testid="`model-artifact-kind-card-${kindGroup.kind}`"
            class="rounded border border-border/90 p-4"
          >
            <ModelArtifactRowList
              :label="kindGroup.label"
              :show-label="false"
              :rows="kindGroup.rows"
              :group-deploy-profile-key="null"
              :pending-action-by-row-key="pendingActionByRowKey"
              :visible-error-message="visibleErrorMessage"
              @action="onRowAction"
            />
          </div>
        </div>
      </template>

      <template v-else>
        <!-- The inference node's storage, once for the whole panel: one
             directory or image stored for several deploy profiles is stored
             once, so the totals are the node's, never a group's. Numbers are
             shown only when the node reported them without an error: an
             unreadable storage location must never be displayed as 0 bytes. -->
        <div class="flex flex-wrap items-baseline gap-x-4 gap-y-1" data-testid="model-artifact-storage-line">
          <div
            v-for="entry in storageEntries"
            :key="entry.kind"
            data-testid="model-artifact-storage"
            class="flex items-center gap-1 text-xs whitespace-nowrap"
            :class="entry.storage?.error ? 'text-amber-600 dark:text-amber-300' : 'text-muted-foreground'"
            :title="storageTitle(entry)"
          >
            <AlertTriangle v-if="entry.storage?.error" class="h-3 w-3" />
            <HardDrive v-else class="h-3 w-3" />
            <span class="font-medium">{{ entry.label }}:</span>
            <template v-if="entry.storage === null">
              <span>N/A</span>
            </template>
            <template v-else-if="entry.storage.error">
              <span>Storage unavailable</span>
            </template>
            <template v-else>
              <span>{{ formatSize(entry.storage.used_bytes) }} used</span>
              <span>·</span>
              <span>{{ formatSize(entry.storage.available_bytes) }} available</span>
              <span v-if="!entry.storage.writable" class="text-amber-600 dark:text-amber-300">· read-only</span>
            </template>
          </div>
        </div>

        <!-- One group per deploy profile the node's artifacts belong to, in the
             control plane's order; an artifact of several profiles is in each. -->
        <div
          v-for="group in profileGroups"
          :key="group.deployProfileKey"
          data-testid="model-artifact-group"
          class="flex flex-col gap-1"
        >
          <div class="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
            <div class="flex min-w-0 items-baseline gap-2">
              <span class="truncate text-sm font-semibold" data-testid="model-artifact-group-name" :title="group.idTitle">{{ group.name }}</span>
              <span class="truncate text-xs text-muted-foreground">{{ group.subtitle ?? '' }}</span>
            </div>
            <span
              data-testid="model-artifact-group-catalog"
              class="flex items-center gap-1 whitespace-nowrap text-xs"
              :class="group.catalogNoticeClass"
              :title="group.catalogTitle"
            >
              <AlertTriangle v-if="group.catalogNoticeClass !== 'text-muted-foreground'" class="h-3 w-3" />
              {{ group.catalogText }}
            </span>
          </div>
          <div class="flex flex-wrap items-baseline gap-x-2 text-xs text-muted-foreground" data-testid="model-artifact-group-deployed">
            <span>Deployed as:</span>
            <template v-if="group.inferenceServices.length > 0">
              <span
                v-for="service in group.inferenceServices"
                :key="service.inference_service_id"
                class="font-medium text-foreground"
                :title="`Inference service ${service.inference_service_id}`"
              >{{ service.routing_model_id ?? service.inference_service_id }}</span>
            </template>
            <span v-else title="No inference service deployed from this deploy profile runs on this inference node">not deployed on this inference node</span>
          </div>
          <ModelArtifactRowList
            label="Model weights"
            :rows="group.weightRows"
            :group-deploy-profile-key="group.deployProfileKey"
            :pending-action-by-row-key="pendingActionByRowKey"
            :visible-error-message="visibleErrorMessage"
            @action="onRowAction"
          />
          <ModelArtifactRowList
            label="Container images"
            :rows="group.imageRows"
            :group-deploy-profile-key="group.deployProfileKey"
            :pending-action-by-row-key="pendingActionByRowKey"
            :visible-error-message="visibleErrorMessage"
            @action="onRowAction"
          />
        </div>

        <!-- Always drawn: the artifacts no deploy profile is recorded for, or
             the absence marker saying there are none. -->
        <div data-testid="model-artifact-unlinked" class="flex flex-col gap-1">
          <div class="text-sm font-semibold text-muted-foreground" title="Downloads the control plane has no deploy profile recorded for, for example ones requested before profiles were recorded">
            Not linked to a deploy profile
          </div>
          <template v-if="unlinkedGroup.weightRows.length > 0 || unlinkedGroup.imageRows.length > 0">
            <ModelArtifactRowList
              label="Model weights"
              :rows="unlinkedGroup.weightRows"
              :group-deploy-profile-key="null"
              :pending-action-by-row-key="pendingActionByRowKey"
              :visible-error-message="visibleErrorMessage"
              @action="onRowAction"
            />
            <ModelArtifactRowList
              label="Container images"
              :rows="unlinkedGroup.imageRows"
              :group-deploy-profile-key="null"
              :pending-action-by-row-key="pendingActionByRowKey"
              :visible-error-message="visibleErrorMessage"
              @action="onRowAction"
            />
          </template>
          <div v-else class="text-xs text-muted-foreground">None</div>
        </div>

      </template>

    </template>

    <!-- Everything the control plane knows about one artifact on this
         inference node, as it arrived in the live snapshot: the desired
         artifact joined with the node's observed state, and every transfer
         the node reports for it. -->
    <Dialog v-model:open="detailsDialogOpen">
      <DialogContent class="max-w-3xl">
        <DialogHeader>
          <DialogTitle class="break-all pr-6">{{ detailsTarget?.displayId }}</DialogTitle>
          <DialogDescription>
            {{ detailsTarget?.kind === 'model_image' ? 'Container image' : detailsTarget?.kind === 'benchmark_file_set' ? 'Benchmark files' : 'Model weights' }}
            on inference node <span class="font-medium text-foreground">{{ inferenceNodeDisplayName }}</span>
          </DialogDescription>
        </DialogHeader>
        <!-- The facts a weight's cache key encodes, as the control plane names
             them, above the raw document. Drawn for model weights only: an
             image has no such facts. -->
        <dl
          v-if="detailsTarget?.kind === 'model_weight' && detailsTarget.weight"
          class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm"
        >
          <template v-if="detailsTarget.weight.display.org !== null">
            <dt class="text-muted-foreground">Organization</dt>
            <dd class="break-all">{{ detailsTarget.weight.display.org }}</dd>
          </template>
          <template v-for="detail in detailsTarget.weight.display.details" :key="detail.label">
            <dt class="text-muted-foreground">{{ detail.label }}</dt>
            <dd class="break-all font-mono text-xs leading-5">{{ detail.value }}</dd>
          </template>
        </dl>
        <JsonCodeView v-if="detailsDocument !== null" :value="detailsDocument" max-height="55vh" />
      </DialogContent>
    </Dialog>

    <Dialog v-model:open="removeDialogOpen">
      <DialogContent>
        <DialogHeader>
          <DialogTitle>
            {{ removeTarget?.kind === 'model_image' ? 'Remove container image' : removeTarget?.kind === 'benchmark_file_set' ? 'Remove downloaded benchmark files' : 'Remove downloaded model weights' }}
          </DialogTitle>
          <DialogDescription v-if="removeTarget?.kind === 'model_image'">
            This deletes the container image <code class="rounded bg-muted px-1 py-0.5 font-mono text-xs">{{ removeTarget.displayId }}</code>
            from inference node <span class="font-medium text-foreground">{{ inferenceNodeDisplayName }}</span>.
            The container image must be downloaded again before a model that uses it can be deployed on this inference node.
          </DialogDescription>
          <DialogDescription v-else>
            This deletes the model weights <code class="rounded bg-muted px-1 py-0.5 font-mono text-xs">{{ removeTarget?.displayId }}</code>
            <template v-if="removeTarget?.weight">({{ providerLabel(removeTarget.weight.provider) }})</template>
            from inference node <span class="font-medium text-foreground">{{ inferenceNodeDisplayName }}</span>.
            The model weights must be downloaded again before they can be used on this inference node.
          </DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="outline" :disabled="removeInFlight" @click="removeDialogOpen = false">
            Cancel
          </Button>
          <Button variant="destructive" :disabled="removeInFlight" @click="confirmRemove">
            <RefreshCw v-if="removeInFlight" class="mr-2 h-4 w-4 animate-spin" />
            {{ removeInFlight ? 'Removing...' : 'Remove' }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
/**
 * Downloads on one inference node, in one of two groupings (`grouping`):
 *
 * - `by-kind`, the default: "Cached model weights" and "Cached container
 *   images" (internally "model images"), every artifact once, with a line
 *   naming the deploy profiles it is used by.
 * - `by-deploy-profile`: each group names the profile, the inference services
 *   deployed from it on this node, and its model weights and container images.
 *   An artifact of several profiles is listed in each of their groups; the
 *   artifacts no profile is recorded for are in a group of their own.
 *
 * Active
 * downloads show progress, speed, ETA, the node's status message and the
 * complete error text; downloaded entries offer removal.
 *
 * The grouping, its order, and every verdict a group or row shows (whether
 * the catalog changed since the request, whether an artifact can be removed
 * and why not) come from the control plane in the snapshot; this component
 * renders them.
 *
 * Data comes from the shared live store's `modelArtifactInventory` snapshot.
 * This component does NOT subscribe to the `model_artifact_inventory` channel
 * itself: the hosting page owns the subscription (InfrastructurePage,
 * DownloadsPage) so keep-alive pages can pause and resume the stream
 * reliably from their root component. Actions send commands that change desired
 * state in the control plane; the row stays visible until the next snapshot reflects it.
 *
 * One action is not a command: the X on an error box hides a leftover message of
 * an attempt the node already moved past (the control plane's `error_dismissible`). It
 * changes nothing on the control plane, and it is never offered on a row whose
 * state is that error, so an operator can clear the card of noise without ever
 * losing the reason a download is broken.
 */
import { computed, ref, watch } from 'vue'
import {
  removeModelImage,
  removeCachedFileSet,
  retryModelImage,
  retryCachedFileSet,
  pauseCachedFileSet,
  pauseModelImage,
  resumeCachedFileSet,
  resumeModelImage,
  type CachedFileSetCommandTarget,
} from '@/utils/inferenceNodeApiCommands'
import { toast } from 'vue-sonner'
import { AlertTriangle, HardDrive, Loader2, RefreshCw } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import JsonCodeView from '@/components/JsonCodeView.vue'
import ModelArtifactRowList, { type ModelArtifactRowEvent } from '@/components/ModelArtifactRowList.vue'
import {
  useLiveStatsStore,
  type ArtifactInferenceService,
  type DeployProfileArtifactGroup,
  type StorageInventoryEntry,
} from '@/stores/liveStats'
import { formatSize } from '@/utils/formatSize'
import { showFailureToast } from '@/utils/error'
import {
  STORAGE_KIND_MODEL_REGISTRY,
  STORAGE_KIND_MODEL_WEIGHTS,
  modelWeightInventoryKey,
  providerLabel,
} from '@/utils/modelArtifactPhases'
import {
  benchmarkFileSetRows,
  imageRowKey,
  rowsForKeys,
  weightRowKey,
  type ModelArtifactAction,
  type ModelArtifactRow,
  type ModelArtifactRowGroup,
} from '@/utils/modelArtifactRows'

/** How the panel groups the node's artifacts. `by-kind` lists every model
 * weight directory and every container image once, under "Cached model
 * weights" and "Cached container images"; `by-deploy-profile` lists them under
 * the deploy profiles they belong to, from the control plane's groups. Both
 * render the same snapshot; the control plane sends both orderings. */
export type ModelArtifactGrouping = 'by-kind' | 'by-deploy-profile'

const props = withDefaults(defineProps<{
  inferenceNodeId: string
  grouping?: ModelArtifactGrouping
}>(), { grouping: 'by-kind' })

const liveStats = useLiveStatsStore()

const snapshot = computed(() => liveStats.modelArtifactInventory)
const inventory = computed(
  () => snapshot.value?.inference_nodes_by_id[props.inferenceNodeId],
)
const inferenceNodeDisplayName = computed(
  () => inventory.value?.display_name ?? props.inferenceNodeId,
)

/** The node's two storage locations, always both drawn: the reported entry,
 * or null when the node reported none (drawn as N/A). */
interface StorageLine {
  kind: string
  label: string
  storage: StorageInventoryEntry | null
}

const storageEntries = computed<StorageLine[]>(() => [
  { kind: STORAGE_KIND_MODEL_WEIGHTS, label: 'Model weights' },
  { kind: STORAGE_KIND_MODEL_REGISTRY, label: 'Container images' },
].map(({ kind, label }) => ({
  kind,
  label,
  storage: (inventory.value?.storage ?? []).find((entry) => entry.kind === kind) ?? null,
})))

function storageTitle(line: StorageLine): string {
  if (line.storage === null) return `${line.label} storage: the inference node has not reported it`
  if (line.storage.error) return `${line.label} storage unavailable: ${line.storage.error.message}`
  return `${line.label} storage: ${formatSize(line.storage.used_bytes)} used of ${formatSize(line.storage.capacity_bytes)}${line.storage.writable ? '' : ' (read-only)'}`
}

/** One kind's list in the by-kind grouping: its heading, the storage
 * location it lives in, and every artifact of the kind once. */
interface KindGroupView {
  kind: 'model-weights' | 'container-images' | 'benchmark-files'
  heading: string
  label: string
  storageLine: StorageLine
  rows: ModelArtifactRow[]
}

const kindGroups = computed<KindGroupView[]>(() => {
  const nodeInventory = inventory.value
  const [weightsStorage, imagesStorage] = storageEntries.value
  const rows = nodeInventory
    ? rowsForKeys(nodeInventory, nodeInventory.model_weight_keys, nodeInventory.model_image_ids)
    : { weightRows: [], imageRows: [] }
  return [
    {
      kind: 'model-weights',
      heading: 'Cached model weights',
      label: 'Model weights',
      storageLine: weightsStorage,
      rows: rows.weightRows,
    },
    {
      kind: 'container-images',
      heading: 'Cached container images',
      label: 'Container images',
      storageLine: imagesStorage,
      rows: rows.imageRows,
    },
    {
      // Benchmark files are stored beside the model weights, in the same file cache.
      kind: 'benchmark-files',
      heading: 'Cached benchmark files',
      label: 'Benchmark files',
      storageLine: weightsStorage,
      rows: nodeInventory ? benchmarkFileSetRows(nodeInventory) : [],
    },
  ]
})

/** One deploy profile's group, ready to render. */
interface ProfileGroupView extends ModelArtifactRowGroup {
  deployProfileKey: string
  name: string
  subtitle: string | null
  idTitle: string
  catalogText: string
  catalogTitle: string
  catalogNoticeClass: string
  inferenceServices: ArtifactInferenceService[]
}

/** A profile content digest in a short, readable form. */
const shortDigest = (digest: string): string => digest.replace(/^tree-/, '').slice(0, 12)

/** The catalog line of one group, worded from the control plane's verdicts. */
function catalogLine(group: DeployProfileArtifactGroup): Pick<ProfileGroupView, 'catalogText' | 'catalogTitle' | 'catalogNoticeClass'> {
  const requested = group.requested_deploy_profile_digest
  const requestLine = requested === null
    ? 'Brought to this node by a deployment, not by a download request.'
    : `Downloaded from the profile with content ${shortDigest(requested)}.`
  if (!group.in_model_catalog) {
    return {
      catalogText: `No longer in model catalog ${group.model_catalog_id}`,
      catalogTitle: `Model catalog ${group.model_catalog_id} no longer lists deploy profile ${group.deploy_profile_path}. ${requestLine}`,
      catalogNoticeClass: 'text-amber-600 dark:text-amber-300',
    }
  }
  if (group.deploy_profile_changed_since_request === true) {
    return {
      catalogText: 'Profile changed since',
      catalogTitle: `${requestLine} The profile's files in model catalog ${group.model_catalog_id} changed since (now ${shortDigest(group.current_deploy_profile_digest ?? '')}); download it again to get the new version.`,
      catalogNoticeClass: 'text-amber-600 dark:text-amber-300',
    }
  }
  return {
    catalogText: `Model catalog ${group.model_catalog_id}`,
    catalogTitle: group.deploy_profile_changed_since_request === false
      ? `${requestLine} The profile is unchanged in the catalog.`
      : requestLine,
    catalogNoticeClass: 'text-muted-foreground',
  }
}

const profileGroups = computed<ProfileGroupView[]>(() => {
  const nodeInventory = inventory.value
  if (!nodeInventory) return []
  return nodeInventory.deploy_profile_groups.map((group) => ({
    deployProfileKey: `${group.model_catalog_id}/${group.deploy_profile_path}`,
    name: group.deploy_profile_display_name ?? group.deploy_profile_path,
    subtitle: group.deploy_profile_display_subtitle,
    idTitle: `Deploy profile ${group.deploy_profile_path} of model catalog ${group.model_catalog_id}`,
    inferenceServices: group.inference_services,
    ...catalogLine(group),
    ...rowsForKeys(nodeInventory, group.model_weight_keys, group.model_image_ids),
  }))
})

const unlinkedGroup = computed<ModelArtifactRowGroup>(() => {
  const nodeInventory = inventory.value
  if (!nodeInventory) return { deployProfileKey: null, weightRows: [], imageRows: [] }
  return {
    deployProfileKey: null,
    ...rowsForKeys(nodeInventory, nodeInventory.unlinked_model_weight_keys, nodeInventory.unlinked_model_image_ids),
  }
})

function onRowAction(row: ModelArtifactRow, action: ModelArtifactRowEvent): void {
  if (action === 'retry') void retryDownload(row)
  else if (action === 'pause' || action === 'resume') void setDownloadPaused(row, action)
  else if (action === 'cancel' || action === 'dismiss') void removeModelArtifact(row, action)
  else if (action === 'remove') openRemoveDialog(row)
  else if (action === 'details') openDetailsDialog(row)
  else dismissModelArtifactError(row)
}

// Optimistic UI: a clicked button stays disabled until the next snapshot no
// longer lists the artifact (delete) or shows it moving again (retry). Keyed
// by row key so the prune below can look rows up directly. Pending markers
// for artifacts that disappeared from the snapshot are pruned.
const pendingActionByRowKey = ref<Record<string, ModelArtifactAction>>({})

const markActionPending = (row: ModelArtifactRow, action: ModelArtifactAction): void => {
  pendingActionByRowKey.value = {
    ...pendingActionByRowKey.value,
    [row.key]: action,
  }
}

const clearActionPending = (row: ModelArtifactRow): void => {
  pendingActionByRowKey.value = Object.fromEntries(
    Object.entries(pendingActionByRowKey.value).filter(([key]) => key !== row.key),
  )
}

/** Errors the operator dismissed with the X, keyed by row key. The value is the
 * identity of the exact message that was dismissed, so a longer or different
 * message from the same transfer is shown again instead of being muted.
 *
 * This is deliberately page-local and not sent to the control plane: dismissing
 * here is not an operator decision about the download (the failed row already has
 * "Retry download" and "Dismiss failed download" for that), it only clears a
 * leftover message out of the way of a download that is running again. The error
 * itself stays in the inference node's report and in the control plane, so a
 * reload that shows it again is truthful, and a dismissal that outlived the
 * browser would hide one node's failure from the next operator.
 */
const dismissedErrorsByRowKey = ref<Record<string, string>>({})

/** Which attempt a row's error text came from: the transfer that carries it, or
 * the resource itself when no transfer does. Combined with the text, it is the
 * identity a dismissal attaches to.
 */
function modelArtifactErrorIdentity(row: ModelArtifactRow): string {
  const source = row.transfer?.error ? `transfer/${row.transfer.transfer_id}` : 'resource'
  return `${source}\u0000${row.state.error_message ?? ''}`
}

/** The error text to render: the row's error, except when the operator dismissed
 * this exact leftover and the row has moved past it. A failed or stalled row
 * always shows its error, whatever was dismissed earlier.
 */
function visibleErrorMessage(row: ModelArtifactRow): string | null {
  const errorMessage = row.state.error_message
  if (errorMessage === null) return null
  if (!row.state.error_dismissible) return errorMessage
  return dismissedErrorsByRowKey.value[row.key] === modelArtifactErrorIdentity(row)
    ? null
    : errorMessage
}

function dismissModelArtifactError(row: ModelArtifactRow): void {
  dismissedErrorsByRowKey.value = {
    ...dismissedErrorsByRowKey.value,
    [row.key]: modelArtifactErrorIdentity(row),
  }
}

watch(inventory, (nodeInventory) => {
  const stillPresent = new Set<string>([
    ...Object.values(nodeInventory?.model_weights_by_id ?? {}).map(weightRowKey),
    ...Object.values(nodeInventory?.model_images_by_id ?? {}).map(imageRowKey),
  ])
  let changed = false
  const next: Record<string, ModelArtifactAction> = {}
  for (const [rowKey, action] of Object.entries(pendingActionByRowKey.value)) {
    if (stillPresent.has(rowKey) && action !== 'retry') {
      next[rowKey] = action
    } else {
      changed = true
    }
  }
  if (changed) pendingActionByRowKey.value = next
  const nextDismissals = Object.fromEntries(
    Object.entries(dismissedErrorsByRowKey.value).filter(([rowKey]) => stillPresent.has(rowKey)),
  )
  if (Object.keys(nextDismissals).length !== Object.keys(dismissedErrorsByRowKey.value).length) {
    dismissedErrorsByRowKey.value = nextDismissals
  }
})

const showActionError = (title: string, err: unknown): void => {
  showFailureToast(title, err)
}

const removeNoun = (row: ModelArtifactRow): string =>
  row.kind === 'model_image' ? 'container image' : row.kind === 'benchmark_file_set' ? 'benchmark files' : 'model weights'

/** DELETE is one operation on the control plane: cancel an active download,
 * dismiss a failed one, or remove a downloaded artifact. Only the wording
 * differs by context. Resolves to whether the request succeeded; the error
 * toast (with the complete detail) is shown here.
 */
async function removeModelArtifact(
  row: ModelArtifactRow,
  action: 'cancel' | 'dismiss' | 'remove',
): Promise<boolean> {
  markActionPending(row, action)
  try {
    if (row.kind === 'model_image') {
      await removeModelImage({
        inference_node_id: props.inferenceNodeId,
        model_image_id: row.image!.model_image_id,
      })
    } else {
      await removeCachedFileSet(cachedFileSetTarget(row))
    }
    if (action === 'cancel') toast.success(`Cancelling download of ${row.displayId} on ${inferenceNodeDisplayName.value}`)
    else if (action === 'dismiss') toast.success(`Dismissed failed download of ${row.displayId} on ${inferenceNodeDisplayName.value}`)
    else toast.success(`Removing ${row.displayId} from ${inferenceNodeDisplayName.value}`)
    return true
  } catch (err: unknown) {
    clearActionPending(row)
    const title = action === 'cancel'
      ? `Cancel download failed for ${row.displayId}`
      : action === 'dismiss'
        ? `Dismiss failed download failed for ${row.displayId}`
        : `Remove ${removeNoun(row)} failed for ${row.displayId}`
    showActionError(title, err)
    return false
  }
}

/** The cached file set a row shows, model weights or benchmark files, as the
 * cached-file-sets commands name it. */
function cachedFileSetTarget(row: ModelArtifactRow): CachedFileSetCommandTarget {
  if (row.kind === 'benchmark_file_set') {
    return {
      inference_node_id: props.inferenceNodeId,
      provider: row.benchmarkFileSet!.provider,
      cache_key: row.benchmarkFileSet!.cache_key,
    }
  }
  return {
    inference_node_id: props.inferenceNodeId,
    provider: row.weight!.provider,
    cache_key: row.weight!.model_weights_cache_key,
  }
}

async function retryDownload(row: ModelArtifactRow): Promise<void> {
  markActionPending(row, 'retry')
  try {
    if (row.kind === 'model_image') {
      await retryModelImage({
        inference_node_id: props.inferenceNodeId,
        model_image_id: row.image!.model_image_id,
      })
    } else {
      await retryCachedFileSet(cachedFileSetTarget(row))
    }
    toast.success(`Retrying download of ${row.displayId} on ${inferenceNodeDisplayName.value}`)
  } catch (err: unknown) {
    showActionError(`Retry download failed for ${row.displayId}`, err)
  } finally {
    // A retry keeps the same id, so the snapshot cannot tell us when to
    // re-enable; release the button as soon as the request settles.
    clearActionPending(row)
  }
}

/** Pause or resume one download. The node stops a paused one and keeps what it has; a
 * resumed one continues from there. */
async function setDownloadPaused(row: ModelArtifactRow, action: 'pause' | 'resume'): Promise<void> {
  markActionPending(row, action)
  try {
    if (row.kind === 'model_image') {
      const target = { inference_node_id: props.inferenceNodeId, model_image_id: row.image!.model_image_id }
      await (action === 'pause' ? pauseModelImage(target) : resumeModelImage(target))
    } else {
      const target = cachedFileSetTarget(row)
      await (action === 'pause' ? pauseCachedFileSet(target) : resumeCachedFileSet(target))
    }
    toast.success(`${action === 'pause' ? 'Paused' : 'Resumed'} the download of ${row.displayId} on ${inferenceNodeDisplayName.value}`)
  } catch (err: unknown) {
    showActionError(`${action === 'pause' ? 'Pause' : 'Resume'} download failed for ${row.displayId}`, err)
  } finally {
    // The row keeps its id, so the snapshot cannot tell us when to re-enable;
    // release the button as soon as the request settles.
    clearActionPending(row)
  }
}

// Details dialog: the row's artifact and all of its transfers, as JSON.
const detailsDialogOpen = ref(false)
const detailsTarget = ref<ModelArtifactRow | null>(null)

function openDetailsDialog(row: ModelArtifactRow): void {
  detailsTarget.value = row
  detailsDialogOpen.value = true
}

/** The details document, rebuilt from the live snapshot so an open dialog
 * follows the download. Every transfer of the artifact is included, oldest
 * first (the control plane names them), not only the latest one the row shows.
 */
const detailsDocument = computed<Record<string, unknown> | null>(() => {
  const row = detailsTarget.value
  const nodeInventory = inventory.value
  if (row === null || !nodeInventory) return null
  const current = row.kind === 'model_image'
    ? rowsForKeys(nodeInventory, [], [row.image!.model_image_id]).imageRows[0]
    : row.kind === 'benchmark_file_set'
      ? benchmarkFileSetRows(nodeInventory).find((candidate) => candidate.key === row.key)
      : rowsForKeys(nodeInventory, [modelWeightInventoryKey(row.weight!)], []).weightRows[0]
  const shown = current ?? row
  return {
    inference_node_id: props.inferenceNodeId,
    transfers: shown.transfers,
    [shown.kind]: shown.kind === 'model_image' ? shown.image : shown.kind === 'benchmark_file_set' ? shown.benchmarkFileSet : shown.weight,
  }
})

// Remove confirmation dialog (downloaded artifacts only; cancel and dismiss
// act immediately because they do not destroy a complete download).
const removeDialogOpen = ref(false)
const removeTarget = ref<ModelArtifactRow | null>(null)
const removeInFlight = ref(false)

function openRemoveDialog(row: ModelArtifactRow): void {
  removeTarget.value = row
  removeDialogOpen.value = true
}

async function confirmRemove(): Promise<void> {
  const row = removeTarget.value
  if (!row) return
  removeInFlight.value = true
  try {
    // On failure the error toast has already been shown; the dialog stays
    // open so the operator can retry or cancel.
    if (await removeModelArtifact(row, 'remove')) {
      removeDialogOpen.value = false
      removeTarget.value = null
    }
  } finally {
    removeInFlight.value = false
  }
}

</script>
