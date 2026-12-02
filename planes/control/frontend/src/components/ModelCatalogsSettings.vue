<template>
  <!-- Configuration → Catalogs: where the deploy profiles of the model catalog come
       from. A tab of the Configuration page, not a page of its own. -->
  <div class="flex flex-col gap-4" data-testid="model-catalogs-settings">
    <header class="flex flex-wrap items-start justify-between gap-4">
      <div>
        <h2 class="flex items-center gap-2 text-xl font-semibold">
          Model Deployment Catalogs
          <InfoHint text="Where the deploy profiles of the model catalog come from. How their model weights are verified is set per provider, under Providers." />
        </h2>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <!-- One check for the whole table: every enabled catalog with a source to ask. -->
        <Button
          variant="outline"
          size="sm"
          class="gap-1.5 text-xs"
          data-testid="catalog-check-all"
          :disabled="checkAllPending || catalogs === null || checkableCatalogs.length === 0"
          :title="checkAllTitle"
          @click="checkAllForUpdates"
        >
          <RefreshCw class="h-4 w-4" :class="{ 'animate-spin': checkAllPending }" />
          Check for updates
        </Button>
        <Button variant="outline" size="sm" class="gap-1.5 text-xs" data-testid="add-catalog" @click="openAddDialog">
          <Plus class="h-4 w-4" />
          Add catalog
        </Button>
      </div>
    </header>

    <div
      v-if="loadError !== null"
      data-testid="catalogs-error"
      class="whitespace-pre-line rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    >
      {{ loadError }}
    </div>

    <!-- A table on the page by itself: the card look (style.css `.surface`). -->
    <div class="surface overflow-x-auto">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Catalog</TableHead>
            <TableHead>Upstream</TableHead>
            <TableHead>Revision</TableHead>
            <TableHead class="text-right">Profiles</TableHead>
            <TableHead>Status</TableHead>
            <TableHead class="text-right">Enabled</TableHead>
            <TableHead class="text-right">Actions</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <!-- One row with a spinner until the control plane answered. -->
          <TableRow v-if="catalogs === null && loadError === null" data-testid="catalogs-loading">
            <TableCell colspan="7" class="py-4 text-center">
              <Loader2 class="inline h-4 w-4 animate-spin text-muted-foreground" />
            </TableCell>
          </TableRow>
          <TableRow v-else-if="catalogs !== null && catalogs.length === 0" data-testid="catalogs-empty">
            <TableCell colspan="7" class="py-4 text-center text-sm text-muted-foreground">
              No catalog is registered. The default catalog appears when the control plane has
              finished starting; add one with Add catalog.
            </TableCell>
          </TableRow>
          <TableRow
            v-for="catalog in catalogs ?? []"
            :key="catalog.model_catalog_id"
            :data-testid="`catalog-${catalog.model_catalog_id}`"
            class="cursor-pointer"
            :title="`Open ${catalogLabel(catalog)}`"
            @click="openCatalogPage(catalog)"
          >
            <TableCell class="font-medium">
              <!-- The logo two lines high, the name and the id in a column beside it. -->
              <div class="flex items-center gap-5" :class="catalog.draft_of_model_catalog_id !== null ? 'pl-8' : ''">
                <!-- Where the catalog's commits come from: its upstream's host, or a plain
                     git repository on the control plane when it has no upstream; a draft
                     is a branch of its catalog's repository, listed under it. -->
                <span class="shrink-0 text-foreground" :data-testid="`catalog-icon-${catalog.model_catalog_id}`">
                  <GitBranch v-if="catalog.draft_of_model_catalog_id !== null" class="h-8 w-8" aria-label="A draft: a branch of the catalog above" />
                  <Github v-else-if="catalogIcon(catalog) === 'github'" class="h-8 w-8" aria-label="Upstream on GitHub" />
                  <Gitlab v-else-if="catalogIcon(catalog) === 'gitlab'" class="h-8 w-8" aria-label="Upstream on GitLab" />
                  <GitLogo v-else-if="catalogIcon(catalog) === 'git'" class="h-8 w-8" label="Upstream on a git server" />
                  <GitLogo v-else class="h-8 w-8" label="No upstream: a git repository on this control plane" />
                </span>
                <div class="min-w-0">
                  <div class="flex items-center gap-2">
                    <template v-if="catalog.draft_of_model_catalog_id !== null">
                      <span>{{ draftName(catalog) }}</span>
                      <span class="rounded border px-1 text-xs font-normal text-muted-foreground" :data-testid="`catalog-draft-${catalog.model_catalog_id}`">Draft</span>
                    </template>
                    <span v-else-if="catalog.name !== null">{{ catalog.name }}</span>
                    <span v-else class="font-normal text-muted-foreground" title="This catalog has no name; set one on its page">No name</span>
                    <span
                      v-if="catalog.is_official"
                      class="inline-flex items-center gap-0.5 text-xs font-normal text-primary"
                      title="An official OnPrem AI catalog: its repository is published by OnPrem AI"
                      :data-testid="`catalog-official-${catalog.model_catalog_id}`"
                    >
                      <BadgeCheck class="h-3.5 w-3.5" />
                      Official
                    </span>
                  </div>
                  <div class="font-mono text-xs font-normal text-muted-foreground" :title="catalog.model_catalog_id">
                    {{ catalog.model_catalog_id.slice(0, 8) }}
                  </div>
                </div>
              </div>
            </TableCell>
            <TableCell class="max-w-[22rem] text-sm" :data-testid="`catalog-upstream-${catalog.model_catalog_id}`">
              <template v-if="catalog.source_location !== null">
                <div class="truncate" :title="catalog.source_location">{{ upstreamLine(catalog.source_location) }}</div>
                <div class="text-xs text-muted-foreground">{{ upstreamDetail(catalog) }}</div>
              </template>
              <template v-else>
                <div class="text-muted-foreground" title="No upstream: the catalog changes by git push to the control plane">None</div>
                <div class="text-xs text-muted-foreground">{{ upstreamDetail(catalog) }}</div>
              </template>
            </TableCell>
            <TableCell class="text-sm" :data-testid="`catalog-revision-${catalog.model_catalog_id}`">
              <template v-if="catalog.current_model_catalog_revision_id !== null">
                <code class="text-xs">{{ shortRevision(catalog.current_model_catalog_revision_id) }}</code>
                <div class="text-xs text-muted-foreground">{{ relativeTime(catalog.last_fetch_finished_at) }}</div>
              </template>
              <span v-else class="text-muted-foreground" title="No revision was imported yet">N/A</span>
            </TableCell>
            <TableCell class="text-right text-sm">
              <!-- The count opens the Models page filtered to this catalog. -->
              <button
                type="button"
                class="underline-offset-2 hover:underline"
                :title="`Show the deploy profiles of ${catalogLabel(catalog)}`"
                :data-testid="`catalog-profiles-${catalog.model_catalog_id}`"
                @click.stop="showCatalogModels(catalog.model_catalog_id)"
              >
                {{ catalog.deploy_profile_count }}
              </button>
              <span
                v-if="catalog.invalid_deploy_profile_count > 0"
                class="ml-1 text-muted-foreground"
                :title="`${catalog.invalid_deploy_profile_count} profiles could not be read; the Models page lists them with their reasons`"
              >+{{ catalog.invalid_deploy_profile_count }}</span>
            </TableCell>
            <TableCell class="text-sm" :data-testid="`catalog-status-${catalog.model_catalog_id}`">
              <span :class="statusOf(catalog).tone">{{ statusOf(catalog).label }}</span>
              <span class="ml-1.5 inline-flex align-middle" @click.stop>
                <InfoHint
                  v-if="statusOf(catalog).detail !== null"
                  :title="`${catalogLabel(catalog)}: ${statusOf(catalog).label}`"
                  :text="statusOf(catalog).detail ?? ''"
                />
              </span>
            </TableCell>
            <TableCell class="text-right">
              <label class="inline-flex cursor-pointer items-center gap-2 text-sm" @click.stop>
                <span class="sr-only">Enable {{ catalogLabel(catalog) }}</span>
                <Switch
                  :model-value="catalog.enabled"
                  :disabled="busyCatalogId === catalog.model_catalog_id"
                  :data-testid="`catalog-enabled-${catalog.model_catalog_id}`"
                  @update:model-value="setEnabled(catalog, $event === true)"
                />
              </label>
            </TableCell>
            <TableCell class="text-right" @click.stop>
              <DropdownMenu>
                <DropdownMenuTrigger as-child>
                  <Button
                    variant="ghost"
                    size="icon-sm"
                    class="size-6"
                    :title="`Actions for ${catalogLabel(catalog)}`"
                    :aria-label="`Actions for ${catalogLabel(catalog)}`"
                    :disabled="busyCatalogId === catalog.model_catalog_id"
                    :data-testid="`catalog-actions-${catalog.model_catalog_id}`"
                  >
                    <RefreshCw v-if="busyCatalogId === catalog.model_catalog_id" class="h-4 w-4 animate-spin" />
                    <MoreHorizontal v-else class="h-4 w-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" class="min-w-[200px]">
                  <!-- Every action is always drawn; an unavailable one is disabled with
                       an info icon saying why. -->
                  <DropdownMenuItem class="cursor-pointer text-xs" :data-testid="`catalog-edit-${catalog.model_catalog_id}`" @click="openCatalogPage(catalog)">
                    <Pencil class="h-3.5 w-3.5" />
                    Edit
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="cursor-pointer text-xs"
                    :disabled="checkUnavailableReason(catalog) !== null"
                    :data-testid="`catalog-check-${catalog.model_catalog_id}`"
                    @click="checkOne(catalog)"
                  >
                    <RefreshCw class="h-3.5 w-3.5" />
                    Check for updates
                    <DisabledReason :reason="checkUnavailableReason(catalog)" />
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="cursor-pointer text-xs"
                    :disabled="applyUpdateUnavailableReason(catalog) !== null"
                    :data-testid="`catalog-fetch-${catalog.model_catalog_id}`"
                    @click="applyUpdate(catalog)"
                  >
                    <Download class="h-3.5 w-3.5" />
                    {{ catalog.update_available ? `Update to ${shortRevision(catalog.available_model_catalog_revision_id)}` : 'Update' }}
                    <DisabledReason :reason="applyUpdateUnavailableReason(catalog)" :test-id="`catalog-fetch-reason-${catalog.model_catalog_id}`" />
                  </DropdownMenuItem>
                  <DropdownMenuItem class="cursor-pointer text-xs" @click="showCatalogModels(catalog.model_catalog_id)">
                    <List class="h-3.5 w-3.5" />
                    Show profiles
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    class="cursor-pointer text-xs text-destructive focus:text-destructive"
                    :data-testid="`catalog-remove-${catalog.model_catalog_id}`"
                    @click="removeCatalog(catalog)"
                  >
                    <Trash2 class="h-3.5 w-3.5" />
                    Remove
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </TableCell>
          </TableRow>
        </TableBody>
      </Table>
    </div>

    <CatalogAddDialog v-model:open="addDialogOpen" @added="refresh" />
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { BadgeCheck, Download, GitBranch, Github, Gitlab, List, Loader2, MoreHorizontal, Pencil, Plus, RefreshCw, Trash2 } from 'lucide-vue-next'
import axios from 'axios'

import { RouteNames } from '@/router/route-names'
import CatalogAddDialog from '@/components/CatalogAddDialog.vue'
import DisabledReason from '@/components/DisabledReason.vue'
import GitLogo from '@/components/icons/GitLogo.vue'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { useLiveStream } from '@/stores/liveStats'
import {
  checkAllModelCatalogUpdates,
  checkModelCatalogUpdates,
  fetchModelCatalogUpdates,
  fetchModelCatalogs,
  removeModelCatalog,
  upstreamHostKind,
  updateModelCatalog,
  catalogLabel,
  draftName,
  type ModelCatalogView,
} from '@/utils/modelCatalogSources'
import { formatApiErrorWithReport } from '@/utils/error'

const router = useRouter()

// The page's own state, replaced whole from each answer: HTTP for the first paint,
// the live channel for every change after it.
const catalogs = ref<ModelCatalogView[] | null>(null)
const loadError = ref<string | null>(null)
const busyCatalogId = ref<string | null>(null)

const liveStats = useLiveStream('model_catalog_inventory')
watch(
  () => liveStats.modelCatalogInventory,
  (inventory) => {
    if (inventory !== null) {
      catalogs.value = inventory.model_catalogs
      loadError.value = null
    }
  },
)

const addDialogOpen = ref(false)

onMounted(refresh)

async function refresh(): Promise<void> {
  try {
    catalogs.value = await fetchModelCatalogs()
    loadError.value = null
  } catch (error) {
    loadError.value = errorMessage(error, 'The model catalogs could not be listed')
  }
}

function openAddDialog(): void {
  addDialogOpen.value = true
}

function openCatalogPage(catalog: ModelCatalogView): void {
  void router.push({ name: RouteNames.ModelCatalog, params: { modelCatalogId: catalog.model_catalog_id } })
}

/** The one status word of a catalog, with its tone and the reason behind it. */
function statusOf(catalog: ModelCatalogView): { label: string; tone: string; detail: string | null } {
  if (!catalog.enabled) {
    return { label: 'Disabled', tone: 'text-muted-foreground', detail: 'Its deploy profiles are not listed. Enable it to list and import them.' }
  }
  if (catalog.last_fetch_status === 'failed') {
    return {
      label: 'Import failed',
      tone: 'text-destructive',
      detail: `${formatTimestamp(catalog.last_fetch_finished_at)}: ${catalog.last_fetch_reason ?? 'no reason was recorded'}`,
    }
  }
  if (catalog.last_fetch_status === null) {
    if (catalog.import_started_at) return { label: 'Importing', tone: 'text-muted-foreground', detail: null }
    return catalog.source_location === null
      ? { label: 'Nothing pushed yet', tone: 'text-muted-foreground', detail: 'Push a commit to it with git: the clone command is in its Edit dialog.' }
      : { label: 'Never imported', tone: 'text-muted-foreground', detail: null }
  }
  if (catalog.source_location === null) {
    return { label: 'Up to date', tone: '', detail: 'Each git push to this catalog is imported at once.' }
  }
  if (catalog.last_check_status === 'failed') {
    return {
      label: 'Check failed',
      tone: 'text-destructive',
      detail: `${formatTimestamp(catalog.available_checked_at)}: ${catalog.last_check_reason ?? 'no reason was recorded'}`,
    }
  }
  if (catalog.update_available) {
    return {
      label: 'Update available',
      tone: 'text-amber-700 dark:text-amber-400',
      detail: `${shortRevision(catalog.available_model_catalog_revision_id)}, found ${formatTimestamp(catalog.available_checked_at)}. Apply it from the actions menu: Update.`,
    }
  }
  return catalog.available_checked_at === null
    ? { label: 'Not checked yet', tone: 'text-muted-foreground', detail: 'Use Check for updates to ask the repository for a newer commit.' }
    : { label: 'Up to date', tone: '', detail: `Checked ${formatTimestamp(catalog.available_checked_at)}.` }
}

async function setEnabled(catalog: ModelCatalogView, enabled: boolean): Promise<void> {
  if (catalog.enabled === enabled) return
  busyCatalogId.value = catalog.model_catalog_id
  try {
    await updateModelCatalog({ model_catalog_id: catalog.model_catalog_id, enabled })
    await refresh()
  } catch (error) {
    loadError.value = errorMessage(error, `The catalog could not be ${enabled ? 'enabled' : 'disabled'}`)
  } finally {
    busyCatalogId.value = null
  }
}

// The catalogs the page-wide check asks: the enabled ones that follow an upstream.
const checkableCatalogs = computed(() =>
  (catalogs.value ?? []).filter((catalog) => catalog.enabled && catalog.source_location !== null),
)

const checkAllTitle = computed(() => {
  if (catalogs.value !== null && checkableCatalogs.value.length === 0) {
    return 'No enabled catalog follows an upstream to check'
  }
  return 'Ask the source of every enabled catalog whether it offers a newer revision; imports nothing'
})

const checkAllPending = ref(false)

async function checkAllForUpdates(): Promise<void> {
  checkAllPending.value = true
  try {
    // The operator asked: every source is asked, however recent its last check.
    const result = await checkAllModelCatalogUpdates({ force: true })
    catalogs.value = result.model_catalogs
    loadError.value = null
  } catch (error) {
    loadError.value = errorMessage(error, 'The catalogs could not be checked for updates')
  } finally {
    checkAllPending.value = false
  }
}

function checkUnavailableReason(catalog: ModelCatalogView): string | null {
  if (catalog.source_location === null) return 'A catalog without an upstream changes by git push; each push is imported at once'
  if (!catalog.enabled) return 'Enable the catalog to check it'
  return null
}

async function checkOne(catalog: ModelCatalogView): Promise<void> {
  busyCatalogId.value = catalog.model_catalog_id
  try {
    await checkModelCatalogUpdates(catalog.model_catalog_id)
    await refresh()
  } catch (error) {
    loadError.value = errorMessage(error, `${catalogLabel(catalog)} could not be checked for updates`)
  } finally {
    busyCatalogId.value = null
  }
}

async function applyUpdate(catalog: ModelCatalogView): Promise<void> {
  busyCatalogId.value = catalog.model_catalog_id
  try {
    await fetchModelCatalogUpdates(catalog.model_catalog_id)
    await refresh()
  } catch (error) {
    loadError.value = errorMessage(error, 'The catalog could not be updated')
  } finally {
    busyCatalogId.value = null
  }
}

/** Why Update is disabled for this catalog, or null when it is available. */
function applyUpdateUnavailableReason(catalog: ModelCatalogView): string | null {
  if (catalog.source_location === null) return 'A catalog without an upstream is updated by each git push'
  if (!catalog.enabled) return 'Enable the catalog to update it'
  if (!catalog.update_available) return 'No newer revision is available; use Check for updates first'
  return null
}

function shortRevision(revision: string | null): string {
  if (revision === null) return ''
  return revision.startsWith('tree-') ? revision.slice(5, 12) : revision.slice(0, 7)
}

async function removeCatalog(catalog: ModelCatalogView): Promise<void> {
  if (
    !window.confirm(
      `Remove the catalog "${catalogLabel(catalog)}"? Its profiles disappear from the model ` +
        'catalog. Inference services already deployed from them keep running, and you can ' +
        'still add or restart their replicas.',
    )
  ) {
    return
  }
  busyCatalogId.value = catalog.model_catalog_id
  try {
    catalogs.value = await removeModelCatalog(catalog.model_catalog_id)
    loadError.value = null
  } catch (error) {
    loadError.value = errorMessage(error, 'The catalog could not be removed')
  } finally {
    busyCatalogId.value = null
  }
}

function showCatalogModels(modelCatalogId: string): void {
  router.push({ name: RouteNames.Models, query: { catalog: modelCatalogId } })
}

/** The row's icon: the upstream's host, or 'own' for a catalog without an upstream. */
function catalogIcon(catalog: ModelCatalogView): 'github' | 'gitlab' | 'git' | 'own' {
  return catalog.source_location === null ? 'own' : upstreamHostKind(catalog.source_location)
}

/** The upstream in one line: the repository without its scheme and its .git. */
function upstreamLine(sourceLocation: string): string {
  return sourceLocation.replace(/^https:\/\//, '').replace(/\.git$/, '')
}

/** What tells apart two catalogs from one repository: the ref and the subdirectory. */
function upstreamDetail(catalog: ModelCatalogView): string {
  return `${catalog.git_ref ?? ''} · ${catalog.git_subdirectory ? `${catalog.git_subdirectory}/` : 'whole repository'}`
}

function formatTimestamp(timestamp: string | null): string {
  if (timestamp === null) return 'never'
  return new Date(timestamp).toLocaleString()
}

/** "3h ago", from the control plane's time. */
function relativeTime(timestamp: string | null): string {
  if (timestamp === null) return ''
  const seconds = Math.max(0, (Date.now() - new Date(timestamp).getTime()) / 1000)
  if (seconds < 60) return 'just now'
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ago`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ago`
  return `${Math.floor(seconds / 86400)}d ago`
}

function errorMessage(error: unknown, fallback: string): string {
  if (axios.isAxiosError(error) || error instanceof Error) return formatApiErrorWithReport(error, fallback)
  return fallback
}
</script>
