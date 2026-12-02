<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>Add a catalog</DialogTitle>
        <DialogDescription>
          A catalog is a git repository of deploy profiles on the control plane. It can follow
          an upstream repository, or have none and take your git pushes.
        </DialogDescription>
      </DialogHeader>
      <form class="flex flex-col gap-4" @submit.prevent="submit">
        <FormField
          v-slot="{ inputId }"
          label="Upstream repository (optional)"
          hint="With an upstream, its commits are fetched and pushes are refused. Leave it empty for a private catalog that you change by git push to the control plane."
        >
          <Input
            :id="inputId"
            v-model="form.source_location"
            data-testid="add-catalog-repository"
            placeholder="https://10.0.4.12/acme/catalog.git"
            @update:model-value="sourceChanged"
          />
        </FormField>
        <div class="grid grid-cols-2 gap-3">
          <label class="flex flex-col gap-1 text-sm">
            Branch, tag or commit
            <Input v-model="form.git_ref" data-testid="add-catalog-git-ref" placeholder="main" required @update:model-value="sourceChanged" />
          </label>
          <label class="flex flex-col gap-1 text-sm">
            Subdirectory (optional)
            <Input v-model="form.git_subdirectory" data-testid="add-catalog-git-subdirectory" @update:model-value="sourceChanged" />
          </label>
        </div>

        <!-- Check source: reads the repository as an import would, registers nothing. -->
        <div class="flex flex-col gap-2 rounded-md border bg-muted/30 p-3" data-testid="add-catalog-check">
          <div class="flex items-center justify-between gap-2">
            <span class="text-sm">
              <template v-if="checking"><Loader2 class="inline h-4 w-4 animate-spin text-muted-foreground" /></template>
              <template v-else-if="check !== null">
                <CheckCircle2 class="mr-1 inline h-4 w-4 text-primary" />
                Commit <code class="text-xs">{{ check.revision.slice(0, 7) }}</code>:
                {{ check.deploy_profile_count }} deploy profiles<template v-if="check.invalid_deploy_profiles.length > 0">,
                  <span class="text-amber-700 dark:text-amber-400">{{ check.invalid_deploy_profiles.length }} cannot be read</span>
                </template>
              </template>
              <span v-else-if="checkError === null" class="text-muted-foreground">Not checked yet</span>
            </span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              data-testid="add-catalog-check-source"
              :disabled="checking || !sourceComplete"
              :title="sourceComplete ? 'Read the repository without adding it' : 'Enter an upstream repository and a branch, tag or commit first; a catalog without an upstream holds nothing to check until its first push'"
              @click="checkSource"
            >
              Check source
            </Button>
          </div>
          <ul v-if="check !== null && check.invalid_deploy_profiles.length > 0" class="max-h-28 overflow-y-auto text-xs text-muted-foreground" data-testid="add-catalog-invalid">
            <li v-for="invalid in check.invalid_deploy_profiles" :key="invalid.deploy_profile_path" class="truncate" :title="invalid.reason ?? ''">
              {{ invalid.deploy_profile_path }}: {{ invalid.reason }}
            </li>
          </ul>
          <p v-if="checkError !== null" class="select-text whitespace-pre-wrap break-words text-xs text-destructive" data-testid="add-catalog-check-error">{{ checkError }}</p>
        </div>

        <FormField v-slot="{ inputId }" label="Name (optional)" hint="Lowercase letters, digits and single hyphens, unique among the catalogs. Suggested from the repository.">
          <Input :id="inputId" v-model="form.name" data-testid="add-catalog-name" placeholder="acme-models" @update:model-value="nameEdited = true" />
        </FormField>

        <p class="rounded-md border border-border bg-muted/40 p-3 text-xs text-muted-foreground">
          Profiles from a catalog can run containers on your inference nodes. Add only catalogs you trust.
        </p>
        <p v-if="addError !== null" class="select-text whitespace-pre-wrap break-words text-sm text-destructive" data-testid="add-catalog-error">{{ addError }}</p>
        <DialogFooter>
          <Button type="button" variant="outline" @click="emit('update:open', false)">Cancel</Button>
          <Button type="submit" :disabled="adding" data-testid="add-catalog-submit">
            <Loader2 v-if="adding" class="h-4 w-4 animate-spin" />
            Add catalog
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * Add a git catalog. The source comes first; Check source reads it as an import would
 * (`catalogs/add` with `dry_run`) and registers nothing, so a wrong address, ref or
 * subdirectory shows before the catalog exists. The control plane gives the catalog its
 * id; the optional name is suggested from the repository and the subdirectory until the
 * operator types one.
 */
import { computed, reactive, ref, watch } from 'vue'
import axios from 'axios'
import { CheckCircle2, Loader2 } from 'lucide-vue-next'

import FormField from '@/components/FormField.vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { formatApiErrorWithReport } from '@/utils/error'
import {
  addModelCatalog,
  checkModelCatalogSource,
  suggestedCatalogName,
  type ModelCatalogSourceCheck,
} from '@/utils/modelCatalogSources'

const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ 'update:open': [value: boolean]; added: [] }>()

const form = reactive({ source_location: '', git_ref: 'main', git_subdirectory: '', name: '' })
const nameEdited = ref(false)
const check = ref<ModelCatalogSourceCheck | null>(null)
const checkError = ref<string | null>(null)
const checking = ref(false)
const adding = ref(false)
const addError = ref<string | null>(null)

const sourceComplete = computed(() => form.source_location.trim() !== '' && form.git_ref.trim() !== '')
const hasUpstream = computed(() => form.source_location.trim() !== '')

watch(
  () => props.open,
  (open) => {
    if (!open) return
    Object.assign(form, { source_location: '', git_ref: 'main', git_subdirectory: '', name: '' })
    nameEdited.value = false
    check.value = null
    checkError.value = null
    addError.value = null
  },
)

function sourceChanged(): void {
  // What was checked is for the source as it was; the answer is no longer this source's.
  check.value = null
  checkError.value = null
  if (!nameEdited.value) form.name = suggestedCatalogName(form.source_location, form.git_subdirectory)
}

function sourceRequest() {
  return {
    ...(hasUpstream.value ? { source_location: form.source_location.trim() } : {}),
    git_ref: form.git_ref.trim(),
    ...(form.git_subdirectory.trim() ? { git_subdirectory: form.git_subdirectory.trim() } : {}),
  }
}

function reasonOf(error: unknown, fallback: string): string {
  return axios.isAxiosError(error) || error instanceof Error ? formatApiErrorWithReport(error, fallback) : fallback
}

async function checkSource(): Promise<void> {
  checking.value = true
  checkError.value = null
  try {
    check.value = await checkModelCatalogSource({ ...sourceRequest(), source_location: form.source_location.trim() })
  } catch (error: unknown) {
    check.value = null
    checkError.value = reasonOf(error, 'The repository could not be read')
  } finally {
    checking.value = false
  }
}

async function submit(): Promise<void> {
  adding.value = true
  addError.value = null
  try {
    const name = form.name.trim()
    await addModelCatalog({ ...sourceRequest(), ...(name ? { name } : {}) })
    emit('update:open', false)
    emit('added')
  } catch (error: unknown) {
    addError.value = reasonOf(error, 'The catalog could not be added')
  } finally {
    adding.value = false
  }
}
</script>
