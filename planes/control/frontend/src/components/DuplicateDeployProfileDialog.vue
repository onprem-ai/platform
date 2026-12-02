<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>Duplicate deploy profile</DialogTitle>
        <DialogDescription>
          Copies every file of the profile to a new directory, as one commit on the
          target catalog. The copy is a new deploy profile you can change.
        </DialogDescription>
      </DialogHeader>
      <form class="flex flex-col gap-4" @submit.prevent="submit">
        <FormField
          v-slot="{ inputId }"
          label="Target catalog"
          hint="This catalog, or another one without an upstream: a catalog that follows an upstream takes no changes."
        >
          <div v-if="catalogs === null && catalogsFailure === null" class="py-2">
            <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" />
          </div>
          <p v-else-if="catalogsFailure !== null" class="text-xs text-destructive">{{ catalogsFailure }}</p>
          <select
            v-else
            :id="inputId"
            v-model="targetCatalogId"
            class="h-9 rounded-md border border-input bg-background px-3 text-sm"
            data-testid="duplicate-target-catalog"
          >
            <option
              v-for="candidate in catalogs ?? []"
              :key="candidate.model_catalog_id"
              :value="candidate.model_catalog_id"
              :disabled="candidate.source_location !== null"
            >
              {{ catalogLabel(candidate) }}{{ candidate.source_location !== null ? ' (follows an upstream)' : '' }}
            </option>
          </select>
        </FormField>
        <FormField
          v-slot="{ inputId }"
          label="Directory"
          :hint="`From the target repository's root, such as ${suggestedDirectory}. It must not exist yet${targetSubdirectory ? `, and be under ${targetSubdirectory}/ to be listed` : ''}.`"
        >
          <Input :id="inputId" v-model="targetDirectory" class="font-mono text-xs" data-testid="duplicate-target-directory" />
        </FormField>
        <p v-if="failure !== null" class="select-text whitespace-pre-wrap break-words text-xs text-destructive" data-testid="duplicate-error">{{ failure }}</p>
        <DialogFooter>
          <Button type="button" variant="outline" @click="emit('update:open', false)">Cancel</Button>
          <Button type="submit" :disabled="busy || targetCatalogId === '' || targetDirectory.trim() === ''" data-testid="duplicate-submit">
            <Loader2 v-if="busy" class="h-4 w-4 animate-spin" />
            Duplicate
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * Duplicate one deploy profile to a new directory: in its own catalog or in another
 * one without an upstream (`catalogs/files/duplicate-deploy-profile`). Emits the copy's
 * catalog and deploy profile path, so the page can open it.
 */
import { computed, ref, watch } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import { toast } from 'vue-sonner'

import FormField from '@/components/FormField.vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { duplicateDeployProfile, listRepositoryFiles } from '@/utils/catalogRepositoryFiles'
import { formatApiErrorWithReport } from '@/utils/error'
import { catalogLabel, fetchModelCatalogs, type ModelCatalogView } from '@/utils/modelCatalogSources'

const props = defineProps<{
  open: boolean
  modelCatalogId: string
  /** The profile's directory from its repository's root. */
  deployProfilePath: string
}>()
const emit = defineEmits<{
  'update:open': [open: boolean]
  duplicated: [target: { modelCatalogId: string; deployProfilePath: string }]
}>()

const catalogs = ref<ModelCatalogView[] | null>(null)
const catalogsFailure = ref<string | null>(null)
const targetCatalogId = ref('')
const targetDirectory = ref('')
const busy = ref(false)
const failure = ref<string | null>(null)

const target = computed(() => catalogs.value?.find((candidate) => candidate.model_catalog_id === targetCatalogId.value) ?? null)
const targetSubdirectory = computed(() => target.value?.git_subdirectory ?? null)

/** The profile's directory with "-copy", under the target's subdirectory. */
const suggestedDirectory = computed(() => {
  const name = `${props.deployProfilePath.split('/').pop() ?? 'profile'}-copy`
  if (targetCatalogId.value === props.modelCatalogId) {
    const parent = props.deployProfilePath.split('/').slice(0, -1).join('/')
    return parent ? `${parent}/${name}` : name
  }
  return targetSubdirectory.value ? `${targetSubdirectory.value}/${name}` : name
})

watch(
  () => props.open,
  async (open) => {
    if (!open) return
    failure.value = null
    catalogs.value = null
    catalogsFailure.value = null
    try {
      catalogs.value = await fetchModelCatalogs()
      const own = catalogs.value.find((candidate) => candidate.model_catalog_id === props.modelCatalogId)
      const first = own && own.source_location === null
        ? own
        : catalogs.value.find((candidate) => candidate.source_location === null)
      targetCatalogId.value = first?.model_catalog_id ?? ''
    } catch (error: unknown) {
      catalogsFailure.value = error instanceof Error ? formatApiErrorWithReport(error, 'The catalogs could not be read') : 'The catalogs could not be read'
    }
  },
)

watch(suggestedDirectory, (suggestion) => {
  targetDirectory.value = suggestion
}, { immediate: true })

async function submit(): Promise<void> {
  busy.value = true
  failure.value = null
  try {
    const listing = await listRepositoryFiles(targetCatalogId.value)
    const directory = targetDirectory.value.trim().replace(/^\/+|\/+$/g, '')
    const result = await duplicateDeployProfile({
      model_catalog_id: props.modelCatalogId,
      deploy_profile_path: props.deployProfilePath,
      target_model_catalog_id: targetCatalogId.value,
      target_directory: directory,
      target_base_model_catalog_revision_id: listing.model_catalog_revision_id,
    })
    if (result.model_catalog.last_fetch_status === 'failed') {
      failure.value = `The copy is saved as commit ${result.model_catalog_revision_id.slice(0, 7)}, but the catalog could not import it: ${result.model_catalog.last_fetch_reason ?? ''}`
      return
    }
    toast.success(`Duplicated as commit ${result.model_catalog_revision_id.slice(0, 7)}`)
    // The copy's deploy profile path is the directory it was copied to.
    emit('duplicated', { modelCatalogId: targetCatalogId.value, deployProfilePath: directory })
  } catch (error: unknown) {
    failure.value = error instanceof Error ? formatApiErrorWithReport(error, 'The profile could not be duplicated') : 'The profile could not be duplicated'
  } finally {
    busy.value = false
  }
}
</script>
