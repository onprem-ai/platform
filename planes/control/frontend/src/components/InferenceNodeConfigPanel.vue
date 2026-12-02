<!-- src/components/InferenceNodeConfigPanel.vue -->
<template>
  <div class="grid gap-4 lg:grid-cols-2" :data-testid="`inference-node-config-${node.inference_node_id}`">
    <!-- Directories: where this inference node keeps its files. The right
         column is free for the next configuration card. -->
    <div class="min-w-0 space-y-2" data-testid="directories-card">
      <div class="text-sm font-semibold text-muted-foreground">Directories:</div>
      <div class="space-y-4 rounded-md border bg-muted/20 p-4">
        <section class="space-y-1">
          <div class="text-sm font-semibold text-foreground">Data directory</div>
          <p
            v-if="directories === null"
            class="text-xs text-muted-foreground"
            data-testid="data-directory"
          >{{ NOT_REPORTED_YET }}</p>
          <p v-else class="select-text break-all font-mono text-xs text-muted-foreground" data-testid="data-directory">
            {{ directories.data_directory || UNRESOLVED_PATH }}
          </p>
          <p class="text-xs text-muted-foreground">
            Set when the inference node is installed; it cannot be changed here.
          </p>
        </section>

        <section class="space-y-1">
          <div class="flex items-center gap-1">
            <div class="text-sm font-semibold text-foreground">Cached file set directory</div>
            <Button
              variant="ghost"
              size="icon"
              class="h-6 w-6"
              aria-label="Edit the cached file set directory"
              :disabled="editDisabledReason !== null"
              data-testid="cached-file-set-directory-edit"
              @click="openEditDialog"
            >
              <Pencil class="h-3.5 w-3.5" />
            </Button>
            <Tooltip v-if="editDisabledReason !== null">
              <TooltipTrigger as-child>
                <button
                  type="button"
                  class="inline-flex text-muted-foreground transition-colors hover:text-foreground"
                  :aria-label="editDisabledReason"
                  data-testid="cached-file-set-directory-edit-disabled-reason"
                >
                  <Info class="h-3 w-3" />
                </button>
              </TooltipTrigger>
              <TooltipContent class="max-w-xs">{{ editDisabledReason }}</TooltipContent>
            </Tooltip>
          </div>
          <p
            v-if="displayedCachedFileSetDirectory === null"
            class="text-xs text-muted-foreground"
            data-testid="cached-file-set-directory"
          >{{ NOT_REPORTED_YET }}</p>
          <p
            v-else
            class="select-text break-all font-mono text-xs text-muted-foreground"
            data-testid="cached-file-set-directory"
          >{{ displayedCachedFileSetDirectory || UNRESOLVED_PATH }}</p>

          <div
            v-if="previousDirectoryRemovalError"
            class="whitespace-pre-wrap rounded-md border border-amber-500/30 bg-amber-500/10 p-3 text-xs"
            data-testid="cached-file-set-directory-removal-warning"
          >
            <div class="font-medium">The cached file set directory was changed, but the previous directory could not be deleted:</div>
            <div class="mt-1">{{ previousDirectoryRemovalError }}</div>
          </div>
        </section>
      </div>
    </div>

    <Dialog v-model:open="editDialogOpen">
      <DialogContent class="max-w-xl">
        <DialogHeader>
          <DialogTitle>Change the cached file set directory</DialogTitle>
          <DialogDescription>
            Where {{ node.hostname }} keeps its model weights.
          </DialogDescription>
        </DialogHeader>
        <Input
          v-model="requestedDirectory"
          class="font-mono text-xs"
          aria-label="New cached file set directory"
          :disabled="changing"
          data-testid="cached-file-set-directory-input"
          @keydown.enter="saveDisabled || changeDirectory()"
        />
        <ul
          class="list-disc space-y-1 rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 pl-7 text-sm"
          data-testid="cached-file-set-directory-confirm-conditions"
        >
          <li>
            The inference node must hold no model weights and have no downloads running.
            Remove its models under the Work tab first.
          </li>
          <li>The new directory is created if it does not exist; if it exists, it must be empty.</li>
          <li>The previous directory is deleted.</li>
        </ul>
        <ApiFailureMessage
          v-if="changeError"
          :failure="changeError"
          class="whitespace-pre-wrap rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
          data-testid="cached-file-set-directory-error"
        />
        <DialogFooter>
          <Button
            variant="outline"
            :disabled="changing"
            data-testid="cached-file-set-directory-cancel"
            @click="editDialogOpen = false"
          >
            Cancel
          </Button>
          <Button
            :disabled="saveDisabled"
            data-testid="cached-file-set-directory-save"
            @click="changeDirectory"
          >
            <Loader2 v-if="changing" class="mr-2 h-4 w-4 animate-spin" />
            Save
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
/**
 * The Config tab of a server card: where this inference node keeps its files.
 *
 * The data directory is chosen when the inference node is installed and is shown
 * read-only. The cached file set directory is changed in a dialog behind its edit
 * button (administrators only; the button stays drawn, disabled with its reason,
 * for everyone else); the inference node
 * decides whether the change is possible and says why not, and that answer is shown
 * as it arrives. Both paths come from the `inference_node_inventory` Socket.IO
 * channel through the node's overview.
 */
import { computed, ref, watch } from 'vue'
import { Info, Loader2, Pencil } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useAuthStore } from '@/stores/auth'
import { changeCachedFileSetDirectory } from '@/utils/inferenceNodeApiCommands'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureWithDiagnosticsOf, type ApiFailure } from '@/utils/error'
import type { InferenceNodeOverview } from '@/stores/liveStats'

const props = defineProps<{ node: InferenceNodeOverview }>()

const NOT_REPORTED_YET = 'Not reported yet by this inference node'
/** What an inference node reports when it could not resolve the path. */
const UNRESOLVED_PATH = 'Not reported by this inference node'

const auth = useAuthStore()

const directories = computed(() => props.node.data_directories ?? null)
const reportedCachedFileSetDirectory = computed(
  () => directories.value?.cached_file_set_directory ?? null,
)

/** The path the change command answered with, shown until the next snapshot
 * reports a different one. */
const changedCachedFileSetDirectory = ref<string | null>(null)
watch(reportedCachedFileSetDirectory, () => {
  changedCachedFileSetDirectory.value = null
})

const displayedCachedFileSetDirectory = computed(
  () => changedCachedFileSetDirectory.value ?? reportedCachedFileSetDirectory.value,
)

const requestedDirectory = ref('')

const editDialogOpen = ref(false)
const changing = ref(false)
const changeError = ref<ApiFailure | null>(null)
const previousDirectoryRemovalError = ref<string | null>(null)

/** Why the edit button is disabled, in operator words; null when it is not. */
const editDisabledReason = computed<string | null>(() => {
  if (!auth.can('inference-nodes:write')) return 'Changing the cached file set directory needs the permission inference-nodes:write (the Administrator role).'
  if (directories.value === null) {
    return 'This inference node has not reported its directories yet. Wait until it is connected.'
  }
  return null
})

const saveDisabled = computed(
  () =>
    changing.value ||
    requestedDirectory.value === '' ||
    requestedDirectory.value === (displayedCachedFileSetDirectory.value ?? ''),
)

function openEditDialog(): void {
  requestedDirectory.value = displayedCachedFileSetDirectory.value ?? ''
  changeError.value = null
  editDialogOpen.value = true
}

async function changeDirectory(): Promise<void> {
  changing.value = true
  changeError.value = null
  previousDirectoryRemovalError.value = null
  try {
    const result = await changeCachedFileSetDirectory(
      props.node.inference_node_id,
      requestedDirectory.value,
    )
    changedCachedFileSetDirectory.value = result.cached_file_set_directory
    previousDirectoryRemovalError.value = result.previous_directory_removal_error
    editDialogOpen.value = false
    toast.success(`Cached file set directory of ${props.node.hostname} changed`)
  } catch (error: unknown) {
    // The dialog stays open with the reason, so the operator can correct
    // the path or cancel.
    changeError.value = apiFailureWithDiagnosticsOf(
      error,
      'Changing the cached file set directory failed',
    )
  } finally {
    changing.value = false
  }
}
</script>
