<template>
  <!-- One model catalog: what it is, how to reach it with git, its settings, and its
       removal. Configuration → Catalogs links here from each row. -->
  <div class="flex flex-col gap-6" data-testid="model-catalog-page">
    <div>
      <router-link
        :to="{ name: RouteNames.Config, params: { tab: 'catalogs' } }"
        class="inline-flex items-center gap-1 text-sm text-muted-foreground hover:text-foreground"
      >
        <ChevronLeft class="h-4 w-4" />
        Model Deployment Catalogs
      </router-link>
    </div>

    <div v-if="catalog === null && loadFailure === null" class="py-8 text-center" data-testid="model-catalog-loading">
      <Loader2 class="inline h-5 w-5 animate-spin text-muted-foreground" />
    </div>
    <p
      v-else-if="loadFailure !== null"
      class="select-text whitespace-pre-wrap rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
      data-testid="model-catalog-error"
    >{{ loadFailure }}</p>

    <template v-else-if="catalog !== null">
      <header class="flex flex-col gap-1">
        <div class="flex flex-wrap items-center gap-2">
          <h1 class="text-2xl font-semibold" data-testid="model-catalog-title">
            {{ catalog.draft_of_model_catalog_id !== null ? catalogOrDraftLabel(catalog, allCatalogs) : (catalog.name ?? 'No name') }}
          </h1>
          <span v-if="catalog.draft_of_model_catalog_id !== null" class="rounded border px-1.5 text-sm text-muted-foreground">Draft</span>
          <span v-if="catalog.is_official" class="inline-flex items-center gap-0.5 text-sm text-primary">
            <BadgeCheck class="h-4 w-4" />
            Official
          </span>
        </div>
        <p class="font-mono text-xs text-muted-foreground">{{ catalog.model_catalog_id }}</p>
      </header>

      <!-- Two columns on a wide screen: the catalog itself on the left, where its
           content comes from and its removal on the right; one column below. -->
      <div class="grid grid-cols-1 items-start gap-6 lg:grid-cols-2">
      <div class="flex flex-col gap-6">
      <!-- The catalog: what it holds, how to reach it, its name and whether it is used. -->
      <form class="surface flex flex-col gap-5 p-5" data-testid="model-catalog-settings" @submit.prevent="submit('settings')">
        <h2 class="text-base font-semibold">Settings</h2>
        <!-- How to reach the catalog with git, and what it holds now. -->
        <div class="flex flex-col gap-3" data-testid="model-catalog-source">
        <!-- How to reach the catalog with git, and whether it takes a push. -->
        <div class="flex flex-col gap-3" data-testid="edit-catalog-git">
        <div v-if="gitAccess === null && gitAccessFailure === null">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" />
        </div>
        <p v-else-if="gitAccessFailure !== null" class="select-text whitespace-pre-wrap text-sm text-destructive">{{ gitAccessFailure }}</p>
        <template v-else-if="gitAccess !== null">
          <!-- The clone command, with the push rule behind its info icon. -->
          <CopyValueField
            v-if="gitAccess.git_clone_command !== null"
            :value="gitAccess.git_clone_command"
            label="clone command"
            test-id="edit-catalog-clone-url"
            :hint="gitAccess.git_push_accepted
              ? `Pushes are accepted: run ${gitAccess.git_push_command ?? 'git push'} in the clone, with a control plane API key that may change catalogs (model-catalog:write) as the password. The push is imported, and git prints the outcome.`
              : `Pushes are refused. ${gitAccess.git_push_refused_reason ?? ''}`"
          />
          <p v-else class="text-sm text-muted-foreground" data-testid="edit-catalog-clone-url">
            N/A: this page was opened without a control plane address, so no clone address can be given.
          </p>
        </template>
        </div>
        <dl class="grid grid-cols-[9rem_1fr] gap-x-4 gap-y-2 text-sm">
          <dt class="text-muted-foreground">Current revision</dt>
          <dd class="font-mono text-xs">{{ catalog.current_model_catalog_revision_id ?? 'None imported yet' }}</dd>
          <dt class="text-muted-foreground">Deploy profiles</dt>
          <dd>
            <router-link
              :to="{ name: RouteNames.Models, query: { catalog: catalog.model_catalog_id } }"
              class="underline-offset-2 hover:underline"
            >{{ catalog.deploy_profile_count }}</router-link>
            <span v-if="catalog.invalid_deploy_profile_count > 0" class="text-muted-foreground">
              , and {{ catalog.invalid_deploy_profile_count }} that cannot be read
            </span>
          </dd>
        </dl>
        </div>
        <!-- What the catalog is called, and whether it is used. -->
        <div class="flex flex-col gap-5">
        <FormField v-slot="{ inputId }" label="Name (optional)" hint="Lowercase letters, digits and single hyphens, unique among the catalogs. Empty for no name.">
          <Input :id="inputId" v-model="form.name" data-testid="edit-catalog-name" placeholder="acme-models" class="max-w-sm" />
        </FormField>
        <label class="flex items-center justify-between gap-4 text-sm">
          <span>
            Enabled
            <span class="block text-xs text-muted-foreground">A disabled catalog lists no deploy profiles.</span>
          </span>
          <Switch v-model="form.enabled" data-testid="edit-catalog-enabled" />
        </label>
        <p v-if="saveErrorSettings !== null" class="select-text whitespace-pre-wrap break-words text-sm text-destructive" data-testid="edit-catalog-error">{{ saveErrorSettings }}</p>
        <div class="flex justify-end gap-2">
          <Button type="button" variant="outline" :disabled="!changedSettings || saving" @click="resetFormSettings">Discard changes</Button>
          <Button type="submit" :disabled="saving || !changedSettings" data-testid="edit-catalog-save">
            <Loader2 v-if="saving" class="h-4 w-4 animate-spin" />
            Save
          </Button>
        </div>
        </div>
      </form>
      </div>
      <div class="flex flex-col gap-6">
      <!-- A draft: its branch, and publishing or discarding it. -->
      <section v-if="catalog.draft_of_model_catalog_id !== null" class="surface flex flex-col gap-4 p-5" data-testid="model-catalog-draft">
        <h2 class="text-base font-semibold">Draft</h2>
        <p class="text-sm text-muted-foreground">
          The branch <code class="text-xs">{{ catalog.git_ref }}</code> of
          <router-link
            :to="{ name: RouteNames.ModelCatalog, params: { modelCatalogId: catalog.draft_of_model_catalog_id } }"
            class="text-foreground underline-offset-2 hover:underline"
          >{{ parentLabel }}</router-link>.
          Its profiles can be changed and deployed here; the catalog stays as it is until
          the draft is published.
        </p>
        <p v-if="draftFailure !== null" class="select-text whitespace-pre-wrap break-words text-xs text-destructive" data-testid="draft-error">{{ draftFailure }}</p>
        <div class="flex justify-end gap-2">
          <Button variant="outline" :disabled="draftBusy" data-testid="draft-discard" @click="discardThisDraft">Discard draft…</Button>
          <Button :disabled="draftBusy" data-testid="draft-publish" @click="publishThisDraft">
            <Loader2 v-if="draftBusy" class="h-4 w-4 animate-spin" />
            Publish to {{ parentLabel }}
          </Button>
        </div>
      </section>

      <!-- A catalog's drafts, and starting one; only without an upstream. -->
      <section v-else class="surface flex flex-col gap-3 p-5" data-testid="model-catalog-drafts">
        <h2 class="flex items-center gap-2 text-base font-semibold">
          Drafts
          <InfoHint text="A draft is a branch of this catalog: change and deploy its profiles there, then publish it into the catalog. Everyone else keeps using the catalog meanwhile." />
        </h2>
        <ul class="flex flex-col gap-1 text-sm" data-testid="model-catalog-draft-list">
          <li v-for="draft in drafts" :key="draft.model_catalog_id">
            <router-link
              :to="{ name: RouteNames.ModelCatalog, params: { modelCatalogId: draft.model_catalog_id } }"
              class="inline-flex items-center gap-1.5 underline-offset-2 hover:underline"
            >
              <GitBranch class="h-4 w-4 text-muted-foreground" />{{ draftName(draft) }}
            </router-link>
            <span class="ml-2 text-xs text-muted-foreground">{{ draft.deploy_profile_count }} deploy profiles</span>
          </li>
          <li v-if="drafts.length === 0" class="text-muted-foreground">No drafts</li>
        </ul>
        <form class="flex items-center gap-2" @submit.prevent="startDraft">
          <Input
            v-model="newDraftName"
            class="h-8 max-w-xs text-xs"
            placeholder="tune-batch-size"
            aria-label="New draft name"
            :disabled="draftRefusal !== null"
            data-testid="new-draft-name"
          />
          <Button
            type="submit"
            size="sm"
            :disabled="draftRefusal !== null || draftBusy || newDraftName.trim() === ''"
            :title="draftRefusal ?? 'Start a draft from the catalog as it is now'"
            data-testid="new-draft-create"
          >
            <Loader2 v-if="draftBusy" class="h-4 w-4 animate-spin" />
            New draft
          </Button>
          <InfoHint v-if="draftRefusal !== null" :text="draftRefusal" />
        </form>
        <p v-if="draftFailure !== null" class="select-text whitespace-pre-wrap break-words text-xs text-destructive" data-testid="draft-error">{{ draftFailure }}</p>
      </section>

      <!-- Where the catalog's content comes from, and how much of it is kept. A draft's
           source is its catalog's branch; it has no card for it. -->
      <form v-if="catalog.draft_of_model_catalog_id === null" class="surface flex flex-col gap-5 p-5" data-testid="model-catalog-upstream" @submit.prevent="submit('upstream')">
        <h2 class="text-base font-semibold">Upstream Repository</h2>
        <FormField v-slot="{ inputId }" label="URL (optional)" hint="The address of the upstream repository. With an upstream, its commits are fetched and pushes are refused. Empty for a catalog that takes git pushes.">
          <Input :id="inputId" v-model="form.source_location" data-testid="edit-catalog-upstream" placeholder="https://10.0.4.12/acme/catalog.git" />
        </FormField>
        <FormField v-slot="{ inputId }" label="Subdirectory (optional)" hint="The directory inside the repository that holds the deploy profiles. Empty for the whole repository.">
          <Input :id="inputId" v-model="form.git_subdirectory" data-testid="edit-catalog-subdirectory" class="max-w-sm" />
        </FormField>
        <FormField
          v-slot="{ inputId }"
          :label="form.source_location.trim() === '' ? 'Branch' : 'Branch, tag or commit'"
          :hint="form.source_location.trim() === ''
            ? 'The branch of this catalog\'s repository that is imported, after each push to it.'
            : 'The branch, tag or full commit of the upstream that is imported.'"
        >
          <Input :id="inputId" v-model="form.git_ref" data-testid="edit-catalog-git-ref" class="max-w-sm" />
        </FormField>
        <FormField v-slot="{ inputId }" label="Revisions to keep" hint="Older revisions are removed after each import; the current one is always kept.">
          <Input :id="inputId" v-model.number="form.retained_revisions" type="number" min="1" max="100" data-testid="edit-catalog-retained" class="max-w-[8rem]" />
        </FormField>
        <p
          v-if="sourceChanges"
          class="rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-400"
          data-testid="edit-catalog-reimport-note"
        >
          Saving imports the catalog again from the new source; its deploy profiles are replaced.
          Models deployed from it keep running from their own copy of their profile.
        </p>
        <p v-if="saveErrorUpstream !== null" class="select-text whitespace-pre-wrap break-words text-sm text-destructive" data-testid="edit-catalog-error-upstream">{{ saveErrorUpstream }}</p>
        <div class="flex justify-end gap-2">
          <Button type="button" variant="outline" :disabled="!changedUpstream || saving" @click="resetFormUpstream">Discard changes</Button>
          <Button type="submit" :disabled="saving || !changedUpstream" data-testid="edit-catalog-save-upstream">
            <Loader2 v-if="saving" class="h-4 w-4 animate-spin" />
            Save
          </Button>
        </div>
      </form>

      <!-- Danger zone. -->
      <section class="flex items-center justify-between gap-3 rounded-md border border-destructive/40 p-5 text-sm" data-testid="edit-catalog-danger">
        <span>
          <span class="font-semibold">Remove this catalog</span>
          <span class="block text-xs text-muted-foreground">
            Its profiles disappear from the model catalog. Models deployed from it keep running.
          </span>
        </span>
        <Button type="button" variant="outline" size="sm" class="text-destructive" :disabled="removing" data-testid="edit-catalog-remove" @click="remove">
          <Loader2 v-if="removing" class="h-4 w-4 animate-spin" />
          Remove…
        </Button>
      </section>
      <p v-if="removeError !== null" class="select-text whitespace-pre-wrap break-words text-sm text-destructive" data-testid="edit-catalog-remove-error">{{ removeError }}</p>
      </div>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
/**
 * One model catalog on its own page (`/deployment-catalogs/<model catalog id>`): its
 * repository, how to reach it with git, its settings (saved with `catalogs/update`,
 * sending only what changed; a new upstream, subdirectory or branch imports it again)
 * and its removal.
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import axios from 'axios'
import { BadgeCheck, ChevronLeft, GitBranch, Loader2 } from 'lucide-vue-next'
import InfoHint from '@/components/InfoHint.vue'

import CopyValueField from '@/components/CopyValueField.vue'
import FormField from '@/components/FormField.vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import { RouteNames } from '@/router/route-names'
import { formatApiErrorWithReport } from '@/utils/error'
import {
  catalogLabel,
  catalogOrDraftLabel,
  createDraft,
  discardDraft,
  draftName,
  publishDraft,
  fetchModelCatalogGitAccess,
  fetchModelCatalogs,
  removeModelCatalog,
  updateModelCatalog,
  type ModelCatalogGitAccess,
  type ModelCatalogUpdateRequest,
  type ModelCatalogView,
} from '@/utils/modelCatalogSources'

const props = defineProps<{ modelCatalogId: string }>()
const router = useRouter()

/** The catalog; null until the control plane answered. */
const catalog = ref<ModelCatalogView | null>(null)
const loadFailure = ref<string | null>(null)
const gitAccess = ref<ModelCatalogGitAccess | null>(null)
const gitAccessFailure = ref<string | null>(null)

const form = reactive({ name: '', source_location: '', git_subdirectory: '', git_ref: '', retained_revisions: 3, enabled: true })
const saving = ref(false)
const saveErrorSettings = ref<string | null>(null)
const saveErrorUpstream = ref<string | null>(null)
const removing = ref(false)
const removeError = ref<string | null>(null)

function reasonOf(error: unknown, fallback: string): string {
  return axios.isAxiosError(error) || error instanceof Error ? formatApiErrorWithReport(error, fallback) : fallback
}

/** The fields each card saves: Settings and Upstream Repository save separately. */
const SETTINGS_FIELDS = ['name', 'remove_name', 'enabled'] as const
const UPSTREAM_FIELDS = ['source_location', 'remove_upstream', 'git_subdirectory', 'whole_repository', 'git_ref', 'retained_revisions'] as const
type Card = 'settings' | 'upstream'

function resetForm(): void {
  resetFormSettings()
  resetFormUpstream()
}

function resetFormSettings(): void {
  const current = catalog.value
  if (current === null) return
  form.name = current.name ?? ''
  form.enabled = current.enabled
  saveErrorSettings.value = null
}

function resetFormUpstream(): void {
  const current = catalog.value
  if (current === null) return
  form.source_location = current.source_location ?? ''
  form.git_subdirectory = current.git_subdirectory ?? ''
  form.git_ref = current.git_ref
  form.retained_revisions = current.retained_revisions
  saveErrorUpstream.value = null
}

// --- Drafts ------------------------------------------------------------------------

/** Every catalog and draft, for the draft list and the names. */
const allCatalogs = ref<ModelCatalogView[]>([])
const drafts = computed(() =>
  allCatalogs.value.filter((known) => known.draft_of_model_catalog_id === props.modelCatalogId),
)
const parentLabel = computed(() => {
  const parentId = catalog.value?.draft_of_model_catalog_id
  const parent = allCatalogs.value.find((known) => known.model_catalog_id === parentId)
  return parent ? catalogLabel(parent) : (parentId ?? '').slice(0, 8)
})
const newDraftName = ref('')
const draftBusy = ref(false)
const draftFailure = ref<string | null>(null)
/** Why this catalog takes no drafts; null when it does. */
const draftRefusal = computed(() => {
  if (catalog.value?.source_location !== null && catalog.value?.source_location !== undefined) {
    return 'This catalog follows an upstream repository, so it has no drafts. Duplicate a deploy profile into a catalog without an upstream and start a draft there.'
  }
  if (catalog.value?.current_model_catalog_revision_id === null) {
    return 'Nothing was committed to this catalog yet; commit its first files, then start a draft.'
  }
  return null
})

async function startDraft(): Promise<void> {
  draftBusy.value = true
  draftFailure.value = null
  try {
    const result = await createDraft(props.modelCatalogId, newDraftName.value.trim())
    newDraftName.value = ''
    await router.push({ name: RouteNames.ModelCatalog, params: { modelCatalogId: result.model_catalog.model_catalog_id } })
  } catch (error: unknown) {
    draftFailure.value = reasonOf(error, 'The draft could not be started')
  } finally {
    draftBusy.value = false
  }
}

async function publishThisDraft(): Promise<void> {
  const parentId = catalog.value?.draft_of_model_catalog_id
  if (!parentId) return
  if (!window.confirm(`Publish this draft into ${parentLabel.value}? Its commits become the catalog's, and the draft is removed.`)) return
  draftBusy.value = true
  draftFailure.value = null
  try {
    await publishDraft(props.modelCatalogId)
    await router.push({ name: RouteNames.ModelCatalog, params: { modelCatalogId: parentId } })
  } catch (error: unknown) {
    draftFailure.value = reasonOf(error, 'The draft could not be published')
  } finally {
    draftBusy.value = false
  }
}

async function discardThisDraft(): Promise<void> {
  const parentId = catalog.value?.draft_of_model_catalog_id
  if (!parentId) return
  if (!window.confirm('Discard this draft? Its branch and its changes are deleted; the catalog stays as it is.')) return
  draftBusy.value = true
  draftFailure.value = null
  try {
    await discardDraft(props.modelCatalogId)
    await router.push({ name: RouteNames.ModelCatalog, params: { modelCatalogId: parentId } })
  } catch (error: unknown) {
    draftFailure.value = reasonOf(error, 'The draft could not be discarded')
  } finally {
    draftBusy.value = false
  }
}

async function loadCatalog(): Promise<void> {
  catalog.value = null
  loadFailure.value = null
  try {
    allCatalogs.value = await fetchModelCatalogs()
    const found = allCatalogs.value.find((known) => known.model_catalog_id === props.modelCatalogId)
    if (found === undefined) {
      loadFailure.value = `No catalog ${props.modelCatalogId} is registered. Configuration → Catalogs lists every catalog.`
      return
    }
    catalog.value = found
    resetForm()
  } catch (error: unknown) {
    loadFailure.value = reasonOf(error, 'The catalog could not be read')
  }
}

async function loadGitAccess(): Promise<void> {
  gitAccess.value = null
  gitAccessFailure.value = null
  try {
    gitAccess.value = await fetchModelCatalogGitAccess(props.modelCatalogId)
  } catch (error: unknown) {
    gitAccessFailure.value = reasonOf(error, 'How to reach the catalog with git could not be read')
  }
}

watch(
  () => props.modelCatalogId,
  () => {
    void loadCatalog()
    void loadGitAccess()
  },
  { immediate: true },
)

/** Only the fields that differ from the catalog as it was read. */
const changes = computed<Omit<ModelCatalogUpdateRequest, 'model_catalog_id'>>(() => {
  const current = catalog.value
  if (current === null) return {}
  const changed: Omit<ModelCatalogUpdateRequest, 'model_catalog_id'> = {}
  const name = form.name.trim()
  if (name === '' && current.name !== null) changed.remove_name = true
  if (name !== '' && name !== current.name) changed.name = name
  if (form.git_ref.trim() !== '' && form.git_ref.trim() !== current.git_ref) changed.git_ref = form.git_ref.trim()
  const upstream = form.source_location.trim()
  if (upstream === '' && current.source_location !== null) changed.remove_upstream = true
  if (upstream !== '' && upstream !== current.source_location) changed.source_location = upstream
  const subdirectory = form.git_subdirectory.trim()
  if (subdirectory === '' && current.git_subdirectory !== null) changed.whole_repository = true
  if (subdirectory !== '' && subdirectory !== current.git_subdirectory) changed.git_subdirectory = subdirectory
  if (form.retained_revisions !== current.retained_revisions) changed.retained_revisions = form.retained_revisions
  if (form.enabled !== current.enabled) changed.enabled = form.enabled
  return changed
})
/** Only the changed fields one card saves. */
function changesOf(card: Card): Omit<ModelCatalogUpdateRequest, 'model_catalog_id'> {
  const fields: readonly string[] = card === 'settings' ? SETTINGS_FIELDS : UPSTREAM_FIELDS
  return Object.fromEntries(Object.entries(changes.value).filter(([field]) => fields.includes(field)))
}
const changedSettings = computed(() => Object.keys(changesOf('settings')).length > 0)
const changedUpstream = computed(() => Object.keys(changesOf('upstream')).length > 0)
/** Whether saving moves the catalog to other content, which imports it again. */
const sourceChanges = computed(() =>
  ['source_location', 'remove_upstream', 'git_subdirectory', 'whole_repository', 'git_ref'].some(
    (field) => field in changes.value,
  ),
)

async function submit(card: Card): Promise<void> {
  const current = catalog.value
  const cardChanges = changesOf(card)
  if (current === null || Object.keys(cardChanges).length === 0) return
  const saveError = card === 'settings' ? saveErrorSettings : saveErrorUpstream
  saving.value = true
  saveError.value = null
  try {
    const saved = await updateModelCatalog({ model_catalog_id: current.model_catalog_id, ...cardChanges })
    catalog.value = saved
    // The other card keeps what is typed there and not saved yet.
    if (card === 'settings') resetFormSettings()
    else resetFormUpstream()
  } catch (error: unknown) {
    saveError.value = reasonOf(error, `${catalogLabel(current)} could not be saved`)
  } finally {
    saving.value = false
  }
}

async function remove(): Promise<void> {
  const current = catalog.value
  if (current === null) return
  if (
    !window.confirm(
      `Remove the catalog "${catalogLabel(current)}"? Its profiles disappear from the model catalog.`,
    )
  ) {
    return
  }
  removing.value = true
  removeError.value = null
  try {
    await removeModelCatalog(current.model_catalog_id)
    await router.push({ name: RouteNames.Config, params: { tab: 'catalogs' } })
  } catch (error: unknown) {
    removeError.value = reasonOf(error, `${catalogLabel(current)} could not be removed`)
  } finally {
    removing.value = false
  }
}
</script>
