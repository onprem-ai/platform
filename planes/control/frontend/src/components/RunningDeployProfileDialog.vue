<template>
  <Dialog :open="open" @update:open="(value: boolean) => emit('update:open', value)">
    <DialogContent class="sm:max-w-3xl" data-testid="running-deploy-profile-dialog">
      <DialogHeader>
        <DialogTitle>Deploy profile of {{ title }}</DialogTitle>
        <DialogDescription>
          The service's own copy of its deploy profile, kept since its deploy. Its replicas,
          and replicas added later, run these files.
        </DialogDescription>
      </DialogHeader>

      <div v-if="profile === null && loadError === null" class="flex justify-center py-4">
        <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="running-deploy-profile-loading" />
      </div>
      <ApiFailureMessage
        v-else-if="loadError !== null"
        :failure="loadError"
        data-testid="running-deploy-profile-error"
        class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
      />
      <div v-else-if="profile !== null" class="flex min-w-0 flex-col gap-2 text-sm">
        <p class="text-xs text-muted-foreground" data-testid="running-deploy-profile-state">
          {{ profile.deploy_profile_edited
            ? 'Edited at deploy: the files marked (changed) differ from the catalog profile it was deployed from.'
            : 'As in the catalog profile it was deployed from.' }}
        </p>
        <div class="flex items-center gap-2">
          <Label for="running-deploy-profile-file" class="shrink-0 font-medium">File</Label>
          <select
            id="running-deploy-profile-file"
            v-model="openPath"
            class="h-8 min-w-0 max-w-md flex-1 rounded-md border border-input bg-background px-2 font-mono text-xs"
            data-testid="running-deploy-profile-file"
          >
            <option v-for="file in profile.files" :key="file.relative_path" :value="file.relative_path">
              {{ file.relative_path }}{{ changedMark(file) }}
            </option>
          </select>
        </div>
        <p
          v-if="openFile !== null && openFile.content === null"
          class="rounded-md border border-dashed p-3 text-xs text-muted-foreground"
          data-testid="running-deploy-profile-not-text"
        >This file is not text ({{ formatMemorySize(openFile.size_bytes) }}, SHA-256 {{ openFile.sha256 }}).</p>
        <div v-else-if="openFile !== null" class="h-80 min-w-0 overflow-hidden rounded-md border" data-testid="running-deploy-profile-editor">
          <CodeEditor :model-value="openFile.content ?? ''" :language="openFile.language ?? 'text'" readonly />
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The deploy profile one inference service runs, as the control plane keeps it
 * (`get-running-deploy-profile`): every file, read-only, with the files an operator
 * replaced at deploy marked. Asked once each time the dialog opens.
 */
import { computed, ref, watch } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import CodeEditor from '@/components/CodeEditor.vue'
import {
  Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { Label } from '@/components/ui/label'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { formatMemorySize } from '@/utils/formatSize'
import {
  getRunningDeployProfile,
  type RunningDeployProfileFileView,
  type RunningDeployProfileView,
} from '@/utils/inferenceServiceCommands'

const props = defineProps<{
  open: boolean
  inferenceServiceId: string
  /** The name the page shows the service by. */
  title: string
}>()

const emit = defineEmits<{ 'update:open': [open: boolean] }>()

const profile = ref<RunningDeployProfileView | null>(null)
const loadError = ref<ApiFailure | null>(null)
const openPath = ref<string | null>(null)
let loadNumber = 0

const openFile = computed<RunningDeployProfileFileView | null>(
  () => profile.value?.files.find((file) => file.relative_path === openPath.value) ?? null,
)

function changedMark(file: RunningDeployProfileFileView): string {
  if (file.differs_from_catalog_profile === true) return ' (changed)'
  if (file.differs_from_catalog_profile === null) return ' (cannot compare: catalog version no longer kept)'
  return ''
}

async function load(): Promise<void> {
  const number = ++loadNumber
  profile.value = null
  loadError.value = null
  try {
    const answer = await getRunningDeployProfile(props.inferenceServiceId)
    if (number !== loadNumber) return
    profile.value = answer
    // The first changed file, else the first file: what the operator opened it for.
    openPath.value = (answer.files.find((file) => file.differs_from_catalog_profile === true) ?? answer.files[0])
      ?.relative_path ?? null
  } catch (error: unknown) {
    if (number === loadNumber) {
      loadError.value = apiFailureOf(error, 'The control plane could not read the deploy profile this service runs')
    }
  }
}

watch(
  () => [props.open, props.inferenceServiceId] as const,
  ([open]) => {
    if (open) void load()
  },
  { immediate: true },
)
</script>
