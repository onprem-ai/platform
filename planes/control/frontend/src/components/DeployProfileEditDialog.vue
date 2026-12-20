<template>
  <Dialog :open="open" @update:open="(value: boolean) => emit('update:open', value)">
    <DialogContent class="sm:max-w-3xl" data-testid="deploy-profile-edit-dialog">
      <DialogHeader>
        <DialogTitle>Edit the deploy profile for this deploy</DialogTitle>
        <DialogDescription>
          The new inference service runs its own copy of the profile with these changes. The
          catalog does not change, and other services of the profile do not change. Replicas
          added to the service later run the same copy.
        </DialogDescription>
      </DialogHeader>

      <Tabs v-model="tab" class="flex min-w-0 flex-col gap-3">
        <TabsList class="self-start">
          <TabsTrigger value="gpu-memory" data-testid="deploy-profile-edit-tab-gpu-memory">GPU memory</TabsTrigger>
          <TabsTrigger value="files" data-testid="deploy-profile-edit-tab-files">YAML</TabsTrigger>
        </TabsList>

        <TabsContent value="gpu-memory" class="flex flex-col gap-3 text-sm">
          <div v-if="edit === null && editError === null" class="flex justify-center py-4">
            <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="deploy-profile-edit-loading" />
          </div>
          <ApiFailureMessage
            v-else-if="editError !== null && edit === null"
            :failure="editError"
            data-testid="deploy-profile-edit-error"
            class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
          />
          <template v-else-if="edit !== null">
            <div class="flex items-center gap-2">
              <Label for="deploy-profile-edit-gpu-memory" class="font-medium">Allocated per GPU</Label>
              <span class="font-mono text-sm" data-testid="deploy-profile-edit-amount">{{ formatMemorySize(sliderGib * GIB) }}</span>
              <Loader2 v-if="proposing" class="h-3 w-3 animate-spin text-muted-foreground" />
              <InfoHint
                v-if="sliderMaxGib === null"
                :text="UNKNOWN_GPU_PRODUCT_REASON"
                data-testid="deploy-profile-edit-slider-unavailable"
              />
            </div>
            <Slider
              id="deploy-profile-edit-gpu-memory"
              :model-value="[sliderGib]"
              :min="1"
              :max="sliderMaxGib ?? sliderGib"
              :step="1"
              :disabled="sliderMaxGib === null || proposing"
              aria-label="Allocated GPU memory per GPU, in GiB"
              data-testid="deploy-profile-edit-slider"
              @update:model-value="(value) => { if (value !== undefined && value[0] !== undefined) sliderGib = value[0] }"
              @value-commit="() => void propose(sliderGib * GIB)"
            />
            <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs text-muted-foreground">
              <dt>Deploy profile states</dt>
              <dd class="font-mono" data-testid="deploy-profile-edit-profile-amount">{{ formatMemorySize(edit.deploy_profile_memory_bytes_per_device) }}</dd>
              <dt>Engine told to use</dt>
              <dd class="font-mono" data-testid="deploy-profile-edit-engine-amount">{{ edit.engine_memory_booking_bytes_per_device === null ? 'Same as allocated' : formatMemorySize(edit.engine_memory_booking_bytes_per_device) }}</dd>
              <dt>One GPU holds</dt>
              <dd class="font-mono">{{ edit.gpu_product_memory_bytes === null ? 'N/A' : formatMemorySize(edit.gpu_product_memory_bytes) }}</dd>
            </dl>
            <p class="text-xs text-muted-foreground">
              The engine keeps the margin the profile's author measured for its own buffers.
              The deploy sets the engine's memory option from these amounts.
            </p>
            <ApiFailureMessage
              v-if="editError !== null"
              :failure="editError"
              data-testid="deploy-profile-edit-error"
              class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
            />
            <ul class="flex flex-col gap-1 text-xs" data-testid="deploy-profile-edit-warnings">
              <li v-for="warning in edit.warnings" :key="warning" class="flex items-start gap-1">
                <AlertTriangle class="mt-0.5 h-3 w-3 flex-shrink-0 text-amber-600" />
                <span class="min-w-0 select-text">{{ warning }}</span>
              </li>
              <li v-if="edit.warnings.length === 0" class="text-muted-foreground">No warnings.</li>
            </ul>
          </template>
        </TabsContent>

        <TabsContent value="files" class="flex min-w-0 flex-col gap-2 text-sm">
          <div v-if="files === null && filesError === null" class="flex justify-center py-4">
            <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="deploy-profile-edit-files-loading" />
          </div>
          <ApiFailureMessage
            v-else-if="filesError !== null"
            :failure="filesError"
            data-testid="deploy-profile-edit-files-error"
            class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
          />
          <template v-else-if="files !== null">
            <div class="flex items-center gap-2">
              <Label for="deploy-profile-edit-file" class="shrink-0 font-medium">File</Label>
              <select
                id="deploy-profile-edit-file"
                v-model="openPath"
                class="h-8 min-w-0 max-w-md flex-1 rounded-md border border-input bg-background px-2 font-mono text-xs"
                data-testid="deploy-profile-edit-file"
              >
                <option v-for="file in files" :key="file.path" :value="file.path">
                  {{ file.path }}{{ isReplaced(file.path) ? ' (changed)' : '' }}
                </option>
              </select>
              <InfoHint
                v-if="!canAuthor"
                :text="READ_ONLY_REASON"
                data-testid="deploy-profile-edit-files-read-only"
              />
            </div>
            <div v-if="openContent === null" class="flex justify-center py-4">
              <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" />
            </div>
            <div v-else class="h-80 min-w-0 overflow-hidden rounded-md border" data-testid="deploy-profile-edit-editor">
              <CodeEditor
                :model-value="openContent"
                :language="openLanguage"
                :readonly="!canAuthor"
                @update:model-value="setOpenContent"
              />
            </div>
          </template>
        </TabsContent>
      </Tabs>

      <DialogFooter class="gap-2">
        <Button
          variant="ghost"
          size="sm"
          :disabled="draft.length === 0 || proposing"
          data-testid="deploy-profile-edit-reset"
          @click="reset"
        >Use the catalog profile</Button>
        <div class="flex-1" />
        <Button variant="outline" size="sm" @click="emit('update:open', false)">Cancel</Button>
        <Button
          size="sm"
          :disabled="proposing"
          data-testid="deploy-profile-edit-apply"
          @click="apply"
        >Apply</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The deploy page's edit of the deploy profile, before the replicas' plans are rendered:
 * the profile from the catalog is the template, and the new inference service runs its
 * own copy with these whole-file replacements (`deploy_profile_file_replacements`).
 *
 * Two tabs edit the one set of replacements. GPU memory moves the marker's two GPU
 * memory bookings; the control plane makes that edit (`propose-gpu-memory-edit`) and
 * answers the replaced marker, its warnings and the slider's upper end, so this
 * component computes none of it. YAML edits any text file of the profile; changing
 * anything but the bookings needs model-catalog:write, so it is read-only without it.
 * Apply hands the replacements to the page, which sends them with the placement and the
 * deploy.
 */
import { computed, ref, watch } from 'vue'
import { AlertTriangle, Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import CodeEditor, { type CodeEditorLanguage } from '@/components/CodeEditor.vue'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { Label } from '@/components/ui/label'
import { Slider } from '@/components/ui/slider'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { useAuthStore } from '@/stores/auth'
import {
  listDeployProfileFiles,
  readDeployProfileFile,
  type DeployProfileFileNode,
} from '@/utils/deployProfileFileCommands'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { formatMemorySize } from '@/utils/formatSize'
import {
  proposeGpuMemoryEdit,
  type DeployProfileFileReplacement,
  type ProposeGpuMemoryEditResult,
} from '@/utils/inferenceServiceCommands'

const GIB = 1024 ** 3
const READ_ONLY_REASON =
  'Changing a profile file needs the right to change model catalogs (model-catalog:write), '
  + 'which an Administrator holds. The GPU memory tab needs only the right to deploy.'
const UNKNOWN_GPU_PRODUCT_REASON =
  'The hardware catalog does not list the GPU product this profile names, so the most one '
  + 'GPU holds is not known. Change hardware.gpu.memory_bytes_per_device in the YAML tab.'

const props = defineProps<{
  open: boolean
  modelCatalogId: string
  deployProfilePath: string
  /** The catalog commit the deploy reads the profile at; null or absent for the
   * catalog's current revision. Every read of the dialog names the same one. */
  modelCatalogRevisionId?: string | null
  /** The replacements the page holds now; the dialog edits a copy of them. */
  replacements: DeployProfileFileReplacement[]
  /** What one replica books per GPU with those replacements, as the control plane said. */
  memoryBytesPerDevice: number
}>()

const emit = defineEmits<{
  'update:open': [open: boolean]
  apply: [replacements: DeployProfileFileReplacement[]]
}>()

const authStore = useAuthStore()
const canAuthor = computed(() => authStore.can('model-catalog:write'))

const tab = ref<'gpu-memory' | 'files'>('gpu-memory')
const draft = ref<DeployProfileFileReplacement[]>([])
const edit = ref<ProposeGpuMemoryEditResult | null>(null)
const editError = ref<ApiFailure | null>(null)
const proposing = ref(false)
const sliderGib = ref(1)
/** The slider's upper end: the GPU product's memory as the control plane said it; null
 * when it is not known, which disables the slider with the reason. */
const sliderMaxGib = computed(() =>
  edit.value?.gpu_product_memory_bytes == null ? null : Math.floor(edit.value.gpu_product_memory_bytes / GIB),
)

/** The profile's viewable text files, top level and nested, as the control plane listed them. */
const files = ref<DeployProfileFileNode[] | null>(null)
const filesError = ref<ApiFailure | null>(null)
const openPath = ref<string | null>(null)
/** The catalog's content of each file read so far, by path. */
const catalogContent = ref<Record<string, string>>({})
const languages = ref<Record<string, CodeEditorLanguage>>({})
let proposalNumber = 0

function flatten(nodes: DeployProfileFileNode[]): DeployProfileFileNode[] {
  return nodes.flatMap((node) => (node.kind === 'directory' ? flatten(node.children) : node.viewable ? [node] : []))
}

function isReplaced(path: string): boolean {
  return draft.value.some((replacement) => replacement.relative_path === path)
}

const openContent = computed<string | null>(() => {
  const path = openPath.value
  if (path === null) return null
  const replaced = draft.value.find((replacement) => replacement.relative_path === path)
  return replaced?.content ?? catalogContent.value[path] ?? null
})
const openLanguage = computed<CodeEditorLanguage>(() =>
  openPath.value === null ? 'text' : languages.value[openPath.value] ?? 'text',
)

/** An edit equal to the catalog's file is no replacement. */
function setOpenContent(content: string): void {
  const path = openPath.value
  if (path === null) return
  const others = draft.value.filter((replacement) => replacement.relative_path !== path)
  draft.value = content === catalogContent.value[path] ? others : [...others, { relative_path: path, content }]
}

async function propose(memoryBytesPerDevice: number): Promise<void> {
  const number = ++proposalNumber
  proposing.value = true
  try {
    const answer = await proposeGpuMemoryEdit({
      model_catalog_id: props.modelCatalogId,
      deploy_profile_path: props.deployProfilePath,
      ...(props.modelCatalogRevisionId == null ? {} : { model_catalog_revision_id: props.modelCatalogRevisionId }),
      memory_bytes_per_device: memoryBytesPerDevice,
      deploy_profile_file_replacements: draft.value.map((replacement) => ({ ...replacement })),
    })
    if (number !== proposalNumber) return
    edit.value = answer
    editError.value = null
    sliderGib.value = Math.max(1, Math.round(answer.memory_bytes_per_device / GIB))
    // The control plane leaves out a replacement equal to the catalog's file, so the
    // answer at the profile's own amount is no edit.
    draft.value = answer.deploy_profile_file_replacements
  } catch (error: unknown) {
    if (number === proposalNumber) {
      editError.value = apiFailureOf(error, 'The control plane could not compute the GPU memory edit')
    }
  } finally {
    if (number === proposalNumber) proposing.value = false
  }
}

async function loadFiles(): Promise<void> {
  try {
    const listing = await listDeployProfileFiles({
      modelCatalogId: props.modelCatalogId,
      deployProfilePath: props.deployProfilePath,
      modelCatalogRevisionId: props.modelCatalogRevisionId ?? null,
    })
    files.value = flatten(listing.files)
    openPath.value = files.value.some((file) => file.path === listing.default_open_path)
      ? listing.default_open_path
      : files.value[0]?.path ?? null
    filesError.value = null
  } catch (error: unknown) {
    filesError.value = apiFailureOf(error, 'The control plane could not list the profile\'s files')
  }
}

watch(openPath, async (path) => {
  if (path === null || path in catalogContent.value) return
  try {
    const file = await readDeployProfileFile(
      {
        modelCatalogId: props.modelCatalogId,
        deployProfilePath: props.deployProfilePath,
        modelCatalogRevisionId: props.modelCatalogRevisionId ?? null,
      },
      path,
    )
    catalogContent.value = { ...catalogContent.value, [path]: file.content }
    languages.value = { ...languages.value, [path]: file.language }
  } catch (error: unknown) {
    filesError.value = apiFailureOf(error, `The control plane could not read ${path}`)
  }
})

function reset(): void {
  draft.value = []
  void propose(edit.value?.deploy_profile_memory_bytes_per_device ?? props.memoryBytesPerDevice)
}

function apply(): void {
  emit('apply', draft.value.map((replacement) => ({ ...replacement })))
  emit('update:open', false)
}

// Each open starts from the page's replacements, the control plane's answer for the
// amount they book, and the profile's files.
watch(
  () => props.open,
  (open) => {
    if (!open) return
    tab.value = 'gpu-memory'
    draft.value = props.replacements.map((replacement) => ({ ...replacement }))
    edit.value = null
    editError.value = null
    sliderGib.value = Math.max(1, Math.round(props.memoryBytesPerDevice / GIB))
    files.value = null
    filesError.value = null
    catalogContent.value = {}
    languages.value = {}
    openPath.value = null
    void propose(props.memoryBytesPerDevice)
    void loadFiles()
  },
  { immediate: true },
)
</script>
