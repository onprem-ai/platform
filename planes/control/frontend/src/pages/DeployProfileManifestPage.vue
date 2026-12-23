<template>
  <!-- The page fills the window below the app's top padding. On the overview, the
       scrolling region reaches the window's bottom edge (it takes the app's bottom
       padding), and the content inside it keeps that padding at its end. -->
  <div
    class="flex flex-col gap-3 min-h-[32rem]"
    :class="view === 'files' ? 'h-[calc(100vh-4rem)]' : 'h-[calc(100vh-2rem)] -mb-8'"
  >
    <!-- The logo, then the title and its subtitle in one column: the subtitle starts
         where the title starts. -->
    <div class="flex items-center gap-3">
      <!-- The card's own logo tile; a spinner until the control plane answered. -->
      <div class="flex h-10 w-10 shrink-0 items-center justify-center">
        <Loader2
          v-if="loadingFiles"
          class="h-4 w-4 animate-spin text-muted-foreground"
          data-testid="deploy-profile-manifest-logo-loading"
        />
        <ModelLogoTile
          v-else
          :logo-url="listing?.deploy_profile_display_logo_url ?? null"
          :alt="listing?.deploy_profile_display_name ?? profilePath ?? ''"
          size="lg"
          data-testid="deploy-profile-manifest-logo"
        />
      </div>
      <div class="min-w-0">
        <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <!-- The title is the profile's name once the control plane answered; a
               spinner until then, never the id in its place. -->
          <h1 class="flex min-h-8 items-center text-2xl font-semibold" data-testid="deploy-profile-manifest-title">
            <Loader2
              v-if="listing === null && filesError === null"
              class="h-5 w-5 animate-spin text-muted-foreground"
              aria-label="Loading the deploy profile's name"
              data-testid="deploy-profile-manifest-title-loading"
            />
            <span v-else-if="listing === null" class="text-base font-normal text-destructive">The deploy profile could not be read</span>
            <template v-else>{{ listing.deploy_profile_display_name ?? listing.deploy_profile_path }}</template>
          </h1>
          <span
            v-if="listing?.deploy_profile_display_subtitle"
            class="text-sm text-muted-foreground"
            data-testid="deploy-profile-manifest-subtitle"
          >{{ listing.deploy_profile_display_subtitle }}</span>
        </div>
        <!-- The catalog the profile comes from, and the repository that catalog follows. -->
        <p class="flex flex-wrap items-center gap-x-1.5 text-xs text-muted-foreground" data-testid="deploy-profile-source">
          <Loader2 v-if="catalog === null && catalogFailure === null" class="h-3.5 w-3.5 animate-spin" />
          <span v-else-if="catalogFailure !== null" class="text-destructive" :title="catalogFailure">Catalog could not be read</span>
          <template v-else-if="catalog !== null">
            <span>{{ catalog.draft_of_model_catalog_id !== null ? 'Draft' : 'Catalog' }}</span>
            <router-link
              :to="{ name: RouteNames.ModelCatalog, params: { modelCatalogId: catalog.model_catalog_id } }"
              class="font-medium text-foreground underline-offset-2 hover:underline"
              :title="catalog.draft_of_model_catalog_id !== null ? 'Open the draft: publish or discard it there' : catalog.model_catalog_id"
              data-testid="deploy-profile-catalog-link"
            >{{ catalogOrDraftLabel(catalog, allCatalogs) }}</router-link>
            <span v-if="catalog.is_official" class="inline-flex items-center gap-0.5 text-primary">
              <BadgeCheck class="h-3.5 w-3.5" />Official
            </span>
            <span aria-hidden="true">·</span>
            <template v-if="catalog.source_location !== null">
              <a
                :href="catalog.source_location"
                target="_blank"
                rel="noopener noreferrer"
                class="font-mono underline-offset-2 hover:underline"
                data-testid="deploy-profile-repository"
              >{{ catalog.source_location.replace(/^https:\/\//, '').replace(/\.git$/, '') }}</a>
              <span class="font-mono">{{ catalog.git_ref }}{{ catalog.git_subdirectory ? ` · ${catalog.git_subdirectory}/` : '' }}</span>
            </template>
            <span v-else-if="catalog.draft_of_model_catalog_id !== null" data-testid="deploy-profile-repository">
              Branch <code>{{ catalog.git_ref }}</code>: changes here stay in the draft until it is published
            </span>
            <span v-else data-testid="deploy-profile-repository">No upstream: changed here or by git push to the control plane</span>
          </template>
          <!-- Whether the profile shown is the catalog's current build: always drawn. -->
          <span aria-hidden="true">·</span>
          <span
            class="inline-flex items-center gap-1"
            :class="catalogStatusMarker.kind === 'failed' ? 'text-destructive' : ''"
            :title="catalogStatusMarker.title"
            :aria-label="catalogStatusMarker.title"
            data-testid="deploy-profile-catalog-status"
          >
            <Loader2
              v-if="catalogStatusMarker.kind === 'loading' || catalogStatusMarker.kind === 'updating'"
              class="h-3.5 w-3.5 animate-spin"
              aria-hidden="true"
            />
            <AlertTriangle v-else-if="catalogStatusMarker.kind === 'failed'" class="h-3.5 w-3.5" aria-hidden="true" />
            <span data-testid="deploy-profile-catalog-status-text">{{ catalogStatusMarker.text }}</span>
            <router-link
              v-if="catalogBuildStatus?.failure?.error_report_id"
              :to="errorReportDetailPath(catalogBuildStatus.failure.error_report_id)"
              class="underline underline-offset-2"
              data-testid="deploy-profile-catalog-status-report"
            >Open error report</router-link>
          </span>
        </p>
      </div>
      <!-- Top right: the view tabs, then the profile's actions. -->
      <div class="ml-auto flex items-center gap-2 self-start">
        <!-- The profile's three views: its overview, drawn from its files, the files
             themselves, and its revisions. Each has its own address, so a link opens any. -->
        <Tabs :model-value="view" @update:model-value="switchView">
          <TabsList :aria-label="`Views of ${profileName}`">
            <TabsTrigger value="overview" data-testid="deploy-profile-tab-overview">
              <LayoutDashboard class="mr-1.5 h-3.5 w-3.5" aria-hidden="true" />Overview
            </TabsTrigger>
            <TabsTrigger value="files" data-testid="deploy-profile-tab-files">
              <FileText class="mr-1.5 h-3.5 w-3.5" aria-hidden="true" />Files
            </TabsTrigger>
            <TabsTrigger value="revisions" data-testid="deploy-profile-tab-revisions">
              <History class="mr-1.5 h-3.5 w-3.5" aria-hidden="true" />Revisions
            </TabsTrigger>
          </TabsList>
        </Tabs>
        <!-- The profile's actions: deploy it, download it to an inference node, or read
             what the checker found. -->
        <ButtonGroup :label="`Actions for ${profileName}`">
          <!-- What the checker found, as counts; opens the full report. -->
          <Button
            variant="outline"
            size="icon"
            class="h-8 w-8"
            data-testid="deploy-profile-check-status"
            :title="`${checkStatus.label}: ${checkStatus.title}`"
            :aria-label="`${checkStatus.label}: ${checkStatus.title}`"
            @click="checkDialogOpen = true"
          >
            <Loader2 v-if="checkStatus.kind === 'loading'" class="h-4 w-4 animate-spin" />
            <AlertTriangle v-else-if="checkStatus.kind === 'errors'" class="h-4 w-4 text-destructive" />
            <AlertTriangle v-else-if="checkStatus.kind === 'warnings'" class="h-4 w-4 text-amber-600" />
            <CircleCheck v-else-if="checkStatus.kind === 'passed'" class="h-4 w-4 text-primary" />
            <ListChecks v-else class="h-4 w-4 text-muted-foreground" />
          </Button>
          <Button
            variant="outline"
            size="icon"
            class="h-8 w-8"
            :title="`Deploy ${profileName}`"
            :aria-label="`Deploy ${profileName}`"
            data-testid="deploy-profile-deploy"
            @click="openDeployPage"
          >
            <Rocket class="h-4 w-4" />
          </Button>
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <Button
                variant="outline"
                size="icon"
                class="h-8 w-8"
                title="More actions"
                :aria-label="`More actions for ${profileName}`"
                data-testid="deploy-profile-actions"
              >
                <EllipsisVertical class="h-4 w-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[180px]">
              <DropdownMenuItem class="cursor-pointer" @click="openDeployPage">
                <Rocket class="h-4 w-4 mr-2" />
                Deploy
              </DropdownMenuItem>
              <DropdownMenuItem
                class="cursor-pointer"
                :disabled="downloadProfile === null"
                data-testid="deploy-profile-download"
                @click="downloadDialogOpen = true"
              >
                <Download class="h-4 w-4 mr-2" />
                Download
                <Loader2 v-if="record === null && recordFailure === null" class="ml-auto h-3.5 w-3.5 animate-spin" />
                <span v-else-if="recordFailure !== null" class="ml-auto text-xs text-destructive" :title="recordFailure.message">!</span>
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <DropdownMenuItem class="cursor-pointer" data-testid="deploy-profile-check" @click="checkDialogOpen = true">
                <ListChecks class="h-4 w-4 mr-2" />
                Check results
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <!-- Changing the profile's files: each is drawn always, disabled with the
                   reason while the catalog takes no changes. -->
              <DropdownMenuItem
                class="cursor-pointer"
                :disabled="editRefusal !== null"
                :title="editRefusal ?? 'Add a file to this deploy profile'"
                data-testid="deploy-profile-new-file"
                @click="newFileDialogOpen = true"
              >
                <FilePlus class="h-4 w-4 mr-2" />
                New file…
              </DropdownMenuItem>
              <DropdownMenuItem
                class="cursor-pointer"
                :disabled="editRefusal !== null || selectedNode === undefined || selectedNode.kind !== 'file'"
                :title="editRefusal ?? (selectedNode ? `Delete ${selectedNode.path}` : 'Open a file first')"
                data-testid="deploy-profile-delete-file"
                @click="deleteOpenFile"
              >
                <Trash2 class="h-4 w-4 mr-2" />
                Delete open file…
              </DropdownMenuItem>
              <DropdownMenuItem
                class="cursor-pointer"
                :disabled="listing === null"
                title="Copy this deploy profile to a new directory, in this catalog or another one without an upstream"
                data-testid="deploy-profile-duplicate"
                @click="duplicateDialogOpen = true"
              >
                <Copy class="h-4 w-4 mr-2" />
                Duplicate…
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <DropdownMenuItem
                class="cursor-pointer text-destructive"
                :disabled="editRefusal !== null || listing === null"
                :title="editRefusal ?? `Delete every file of ${profileName} in one commit`"
                data-testid="deploy-profile-delete"
                @click="deleteProfileDialogOpen = true"
              >
                <Trash2 class="h-4 w-4 mr-2" />
                Delete deploy profile…
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </ButtonGroup>
      </div>
    </div>

    <InferenceNodeTargetDialog v-model:open="downloadDialogOpen" :config="downloadProfile" />
    <Dialog v-model:open="deleteProfileDialogOpen">
      <DialogContent class="max-w-md">
        <DialogHeader>
          <DialogTitle>Delete {{ profileName }}</DialogTitle>
          <DialogDescription data-testid="delete-profile-scope">
            Every file under {{ listing?.deploy_profile_path }}/ is deleted in one commit.
            The profile leaves the model list; models deployed from it keep running from
            their own copy. The files stay in the catalog's git history.
          </DialogDescription>
        </DialogHeader>
        <p
          v-if="saveFailure !== null"
          class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
          data-testid="delete-profile-error"
        >{{ saveFailure }}</p>
        <DialogFooter>
          <Button variant="outline" :disabled="saving" @click="deleteProfileDialogOpen = false">Cancel</Button>
          <Button variant="destructive" :disabled="saving" data-testid="delete-profile-confirm" @click="deleteProfile">
            <Loader2 v-if="saving" class="h-4 w-4 animate-spin" />
            Delete
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    <DeployProfileCheckDialog
      v-if="profilePath !== null"
      v-model:open="checkDialogOpen"
      :model-catalog-id="modelCatalogId"
      :deploy-profile-path="profilePath"
      :profile-name="profileName"
      :stored-check="storedCheck"
    />
    <NewProfileFileDialog
      v-model:open="newFileDialogOpen"
      :profile-name="profileName"
      :existing-paths="allFilePaths"
      @create="createFile"
    />
    <DuplicateDeployProfileDialog
      v-if="profilePath !== null"
      v-model:open="duplicateDialogOpen"
      :model-catalog-id="modelCatalogId"
      :deploy-profile-path="profilePath"
      @duplicated="openDuplicate"
    />

    <!-- The overview and the revisions stay mounted: switching tabs neither reads the
         profile again nor redraws the overview's charts. -->
    <div v-show="view === 'overview'" class="flex-1 min-h-0 overflow-y-auto pb-8">
      <Loader2
        v-if="profilePath === null"
        class="h-4 w-4 animate-spin text-muted-foreground"
        aria-label="Loading the deploy profile"
      />
      <DeployProfileOverview
        v-else
        :model-catalog-id="modelCatalogId"
        :deploy-profile-path="profilePath"
        :record="record"
        :record-failure="recordFailure"
        @open-check="checkDialogOpen = true"
        @open-journal="openInFiles"
      />
    </div>

    <!-- The revisions read their own list from the moment the page opens, beside the
         page's other reads: neither waits for the other, and neither fails with it. -->
    <div v-show="view === 'revisions'" class="flex-1 min-h-0 overflow-y-auto pb-8">
      <Loader2
        v-if="profilePath === null"
        class="h-4 w-4 animate-spin text-muted-foreground"
        aria-label="Loading the deploy profile"
      />
      <DeployProfileRevisions
        v-else
        :model-catalog-id="modelCatalogId"
        :deploy-profile-path="profilePath"
        :built-from-revision-id="record?.built_from_revision_id ?? null"
        :update-available="catalog?.update_available ?? null"
        @catalog-updated="afterCatalogUpdate"
      />
    </div>

    <!-- The control plane's refusal of the listing, complete and selectable. -->
    <ApiFailureMessage
      v-if="view === 'files' && filesError"
      :failure="filesError"
      data-testid="deploy-profile-files-error"
      class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive"
    />

    <div v-else-if="view === 'files'" class="flex flex-1 min-h-0 rounded-md border">
      <!-- Left: the deploy profile directory as a file tree -->
      <div class="w-72 flex-shrink-0 border-r overflow-y-auto py-2" data-testid="deploy-profile-file-tree">
        <div v-if="loadingFiles" class="px-4 py-2 text-sm text-muted-foreground">
          Loading...
        </div>
        <TreeRoot
          v-else
          v-slot="{ flattenItems }"
          :items="files"
          :get-key="(node: DeployProfileFileNode) => node.path"
          :default-expanded="initiallyExpandedPaths"
          :model-value="selectedNode"
          class="list-none select-none text-sm"
        >
          <TreeItem
            v-for="item in flattenItems"
            :key="item._id"
            v-slot="{ isExpanded }"
            v-bind="item.bind"
            :data-path="item.value.path"
            :title="item.value.viewable || item.value.kind === 'directory'
              ? item.value.path
              : `${item.value.path} cannot be displayed`"
            :style="{ paddingLeft: `${(item.level - 1) * 0.875 + 0.75}rem` }"
            class="flex items-center gap-1.5 py-1 pr-3 cursor-pointer outline-none hover:bg-accent focus-visible:ring-1 focus-visible:ring-ring data-[selected]:bg-accent data-[selected]:font-medium"
            :class="{ 'text-muted-foreground cursor-default': item.value.kind === 'file' && !item.value.viewable }"
            @select="onSelect($event, item.value)"
          >
            <template v-if="item.value.kind === 'directory'">
              <ChevronRight class="h-3.5 w-3.5 flex-shrink-0 transition-transform" :class="{ 'rotate-90': isExpanded }" />
              <FolderOpen v-if="isExpanded" class="h-4 w-4 flex-shrink-0 text-muted-foreground" />
              <Folder v-else class="h-4 w-4 flex-shrink-0 text-muted-foreground" />
            </template>
            <template v-else>
              <span class="w-3.5 flex-shrink-0" />
              <FileText class="h-4 w-4 flex-shrink-0 text-muted-foreground" />
            </template>
            <span class="truncate">{{ item.value.name }}</span>
          </TreeItem>
        </TreeRoot>
      </div>

      <!-- Right: the selected file, read-only; the editor fills the pane, a message
           keeps a margin. -->
      <div class="flex-1 min-w-0 flex flex-col" :class="fileContent && !loadingContent && !contentError ? '' : 'p-4'">
        <div v-if="loadingContent" class="text-sm text-muted-foreground">
          Loading...
        </div>
        <ApiFailureMessage
          v-else-if="contentError"
          :failure="contentError"
          data-testid="deploy-profile-file-error"
          class="select-text whitespace-pre-wrap break-words text-sm text-destructive"
        />
        <template v-else-if="fileContent">
          <CodeEditor
            :key="fileContent.path"
            v-model="editedContent"
            :language="fileContent.language"
            :readonly="editRefusal !== null"
            class="min-h-0 min-w-0 flex-1 code-editor-borderless"
          />
          <!-- Saving: the change is one commit on the catalog, imported before the
               answer. Drawn always; read-only catalogs say why. -->
          <form
            class="flex flex-wrap items-center gap-2 border-t p-2"
            data-testid="deploy-profile-save-bar"
            @submit.prevent="saveOpenFile"
          >
            <span v-if="editRefusal !== null" class="flex items-center gap-1 text-xs text-muted-foreground" data-testid="deploy-profile-read-only">
              Read only
              <InfoHint :text="editRefusal" />
            </span>
            <template v-else>
              <Input
                v-model="commitMessage"
                class="h-8 min-w-[12rem] flex-1 text-xs"
                :placeholder="`Change ${fileContent.path}`"
                aria-label="Commit message"
                data-testid="deploy-profile-commit-message"
              />
              <Button type="button" variant="outline" size="sm" :disabled="!fileChanged || saving" @click="discardEdit">Discard</Button>
              <Button type="submit" size="sm" :disabled="!fileChanged || saving" data-testid="deploy-profile-save">
                <Loader2 v-if="saving" class="h-4 w-4 animate-spin" />
                Save
              </Button>
            </template>
            <p
              v-if="saveFailure !== null"
              class="basis-full select-text whitespace-pre-wrap break-words text-xs text-destructive"
              data-testid="deploy-profile-save-error"
            >{{ saveFailure }}</p>
          </form>
        </template>
        <div v-else-if="!loadingFiles" class="text-sm text-muted-foreground">
          Select a file to view it.
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { TreeItem, TreeRoot } from 'reka-ui'
import type { TreeItemSelectEvent } from 'reka-ui'
import { AlertTriangle, BadgeCheck, ChevronRight, CircleCheck, Copy, Download, EllipsisVertical, FilePlus, FileText, Folder, FolderOpen, History, LayoutDashboard, ListChecks, Loader2, Rocket, Trash2 } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import DuplicateDeployProfileDialog from '@/components/DuplicateDeployProfileDialog.vue'
import InfoHint from '@/components/InfoHint.vue'
import NewProfileFileDialog from '@/components/NewProfileFileDialog.vue'
import { Input } from '@/components/ui/input'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { commitRepositoryFiles, fileAsBase64, type RepositoryCommitResult, type RepositoryFileWrite } from '@/utils/catalogRepositoryFiles'
import { formatApiErrorWithReport } from '@/utils/error'
import ButtonGroup from '@/components/ButtonGroup.vue'
import CodeEditor from '@/components/CodeEditor.vue'
import DeployProfileCheckDialog, { type StoredCheckResult } from '@/components/DeployProfileCheckDialog.vue'
import DeployProfileOverview from '@/components/DeployProfileOverview.vue'
import DeployProfileRevisions from '@/components/DeployProfileRevisions.vue'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import InferenceNodeTargetDialog from '@/components/InferenceNodeTargetDialog.vue'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { RouteNames } from '@/router/route-names'
import {
  catalogBuildStatusText,
  fetchDeployProfileRecord,
  type DeployProfileRecord,
  type ModelCatalogBuildStatus,
} from '@/utils/modelCatalogDeployProfiles'
import { useDeployProfiles } from '@/stores/deployProfiles'
import { errorReportDetailPath } from '@/utils/errorReports'
import { catalogOrDraftLabel, fetchModelCatalogs, type ModelCatalogView } from '@/utils/modelCatalogSources'
import type { InferenceNodeTargetDialogProfile } from '@/components/InferenceNodeTargetDialog.vue'
import ModelLogoTile from '@/components/ModelLogoTile.vue'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { deployProfileFileRoute, deployProfileRevisionsRoute, deployProfileRoute } from '@/router/deploy-profile-routes'
import {
  findDeployProfileByPath,
  listDeployProfileFiles,
  readDeployProfileFile,
  type DeployProfileFileContent,
  type DeployProfileFileNode,
  type DeployProfileFiles,
} from '@/utils/deployProfileFileCommands'

// The page's address names the catalog and either the profile (the overview,
// `/models/<catalog>/tree/<deploy profile path>`, and with `?tab=revisions` its
// revisions) or a path inside it (the files,
// `/models/<catalog>/blob/<repository path>`): deploy-profile-routes.ts. A deploy
// profile path is unique only within its catalog, so the page always names the pair.
const props = withDefaults(defineProps<{
  modelCatalogId: string
  /** The overview's and the revisions' profile. */
  deployProfilePath?: string
  /** The files view's path from the repository's root: the profile's own directory, or
   * a file inside it. */
  repositoryPath?: string
  view?: 'overview' | 'files' | 'revisions'
}>(), { deployProfilePath: undefined, repositoryPath: undefined, view: 'files' })

const router = useRouter()

const listing = ref<DeployProfileFiles | null>(null)
const loadingFiles = ref(false)
const filesError = ref<ApiFailure | null>(null)
const selectedNode = ref<DeployProfileFileNode | undefined>(undefined)
const fileContent = ref<DeployProfileFileContent | null>(null)
const loadingContent = ref(false)
const contentError = ref<ApiFailure | null>(null)

/** The profile the address names, and the file it opens; null until known. A files
 * address is a repository path, and only the control plane knows which profile holds
 * it, so the page asks; a path inside the profile already shown needs no question. */
const location = ref<{ deployProfilePath: string; filePath: string | null } | null>(null)
const profilePath = computed(() => location.value?.deployProfilePath ?? null)

async function resolveLocation(catalogChanged: boolean): Promise<void> {
  if (props.deployProfilePath !== undefined) {
    location.value = { deployProfilePath: props.deployProfilePath, filePath: null }
    return
  }
  const wanted = props.repositoryPath ?? ''
  const known = catalogChanged ? null : profilePath.value
  if (known !== null && (wanted === known || wanted.startsWith(`${known}/`))) {
    location.value = { deployProfilePath: known, filePath: wanted === known ? null : wanted.slice(known.length + 1) }
    return
  }
  location.value = null
  listing.value = null
  filesError.value = null
  loadingFiles.value = true
  try {
    const found = await findDeployProfileByPath(props.modelCatalogId, wanted)
    if (props.repositoryPath !== wanted) return
    location.value = { deployProfilePath: found.deploy_profile_path, filePath: found.path_in_profile }
  } catch (error: unknown) {
    filesError.value = apiFailureOf(error, `No deploy profile of this catalog holds ${wanted}`)
    loadingFiles.value = false
  }
}

const files = computed(() => listing.value?.files ?? [])
const profileName = computed(() => listing.value?.deploy_profile_display_name ?? profilePath.value ?? '')

const checkDialogOpen = ref(false)
const downloadDialogOpen = ref(false)
/** The profile's record (`deploy-profiles/get`): what the download dialog names, the
 * checker's counts and stored result, and the benchmark files in short; null until the
 * control plane answered. */
const record = ref<DeployProfileRecord | null>(null)
/** Why the record could not be read; null when it was, or has not answered yet. */
const recordFailure = ref<ApiFailure | null>(null)
let recordRequest = 0

/**
 * Read the profile's record. Another profile starts from nothing; the same profile read
 * again (after a commit, after its catalog's build finished) keeps what it shows until
 * the answer lands. A new `built_from_revision_id` in the answer makes the overview read
 * its document and benchmark files again.
 */
async function loadRecord(): Promise<void> {
  const path = profilePath.value
  if (path === null) return
  const request = ++recordRequest
  const sameProfile = record.value?.model_catalog_id === props.modelCatalogId && record.value.deploy_profile_path === path
  if (!sameProfile) record.value = null
  recordFailure.value = null
  try {
    const answer = await fetchDeployProfileRecord(props.modelCatalogId, path)
    if (request === recordRequest) record.value = answer
  } catch (error: unknown) {
    if (request === recordRequest) {
      record.value = null
      recordFailure.value = apiFailureOf(error, `The deploy profile ${path} could not be read`)
    }
  }
}

/** The shared deploy profile list: this catalog's build status. */
const deployProfiles = useDeployProfiles()
const catalogBuildStatus = computed<ModelCatalogBuildStatus | null>(() => deployProfiles.catalogStatusOf(props.modelCatalogId))

// The catalog's build finished (its rows come from another revision now): the record
// is read again, and the overview follows its new revision.
watch(
  () => catalogBuildStatus.value?.rows_from_revision_id ?? null,
  (revision, before) => {
    if (revision === null || revision === before) return
    // The list's first answer: the record read on open is current, unless it failed
    // (a profile of a catalog still being built for the first time).
    if (before === null && recordFailure.value === null) return
    void loadRecord()
  },
)

/** The marker beside the catalog's name: whether the profile shown is current. Always
 * drawn: a spinner until the list answered, then the status in words. */
const catalogStatusMarker = computed(() => {
  const status = catalogBuildStatus.value
  if (status !== null) {
    const text = catalogBuildStatusText(status)
    const failure = status.failure
    const title = failure === null
      ? `Catalog build: ${text}`
      : `Catalog build: ${text}. ${failure.message}${failure.error_report_id === null ? '' : ` (error report ${failure.error_report_id})`}`
    return { kind: status.status, text, title } as const
  }
  if (deployProfiles.failure !== null) {
    return { kind: 'unknown', text: 'Status not read', title: deployProfiles.failure.message } as const
  }
  if (deployProfiles.loading) return { kind: 'loading', text: '', title: 'Catalog build: loading' } as const
  return { kind: 'unknown', text: 'Not listed', title: 'The deploy profile list names no build of this catalog: it is disabled or removed' } as const
})

/** What the download dialog downloads: the dialog reads the weights and images itself. */
const downloadProfile = computed<InferenceNodeTargetDialogProfile | null>(() =>
  record.value === null
    ? null
    : {
        deploy_profile_path: record.value.deploy_profile_path,
        model_catalog_id: record.value.model_catalog_id,
        display: { name: record.value.display.name, subtitle: record.value.display.subtitle },
      },
)

/** The check result stored when the catalog was built, for the check dialog. */
const storedCheck = computed<StoredCheckResult>(() => ({
  report: record.value?.stored_check_result ?? null,
  checkedAt: record.value?.checked_at ?? null,
  failure: recordFailure.value,
}))

/** The check button's face: the checker's counts from the record. */
const checkStatus = computed(() => {
  const profile = record.value
  if (profile === null && recordFailure.value === null) {
    return { kind: 'loading', label: 'Checks', title: 'Reading what the checker found' } as const
  }
  if (profile === null) {
    return { kind: 'unknown', label: 'Checks', title: `${recordFailure.value?.message}; open the full report` } as const
  }
  const errors = `${profile.check_errors} error${profile.check_errors === 1 ? '' : 's'}`
  const warnings = `${profile.check_warnings} warning${profile.check_warnings === 1 ? '' : 's'}`
  if (profile.check_errors > 0) {
    return { kind: 'errors', label: profile.check_warnings > 0 ? `${errors}, ${warnings}` : errors, title: 'Open the check report' } as const
  }
  if (profile.check_warnings > 0) return { kind: 'warnings', label: warnings, title: 'Open the check report' } as const
  return { kind: 'passed', label: 'Checks passed', title: 'No errors or warnings; open the check report for the hints' } as const
})

/** The profile's catalog, with the repository it follows; null until the control plane answered. */
const catalog = ref<ModelCatalogView | null>(null)
/** Every catalog and draft, to name a draft by its catalog. */
const allCatalogs = ref<ModelCatalogView[]>([])
const catalogFailure = ref<string | null>(null)

async function loadCatalog(): Promise<void> {
  catalog.value = null
  catalogFailure.value = null
  try {
    allCatalogs.value = await fetchModelCatalogs()
    const found = allCatalogs.value.find((known) => known.model_catalog_id === props.modelCatalogId)
    if (found === undefined) catalogFailure.value = `No catalog ${props.modelCatalogId} is registered any more`
    else catalog.value = found
  } catch (error: unknown) {
    catalogFailure.value = apiFailureOf(error, 'The catalog could not be read').message
  }
}

// --- Changing the profile's files -------------------------------------------------

const newFileDialogOpen = ref(false)
const duplicateDialogOpen = ref(false)
/** What the editor holds; differs from the file's content once the operator typed. */
const editedContent = ref('')
const commitMessage = ref('')
const saving = ref(false)
const saveFailure = ref<string | null>(null)

/** Why the profile's files cannot be changed here; null when they can. Read only until
 * the control plane said which catalog this is. */
const editRefusal = computed<string | null>(() => {
  if (catalog.value === null) return catalogFailure.value ?? 'Reading whether this catalog takes changes'
  if (catalog.value.source_location !== null) {
    return 'This catalog follows an upstream repository, so its files cannot be changed here: the next fetch would overwrite the change. Duplicate the deploy profile into a catalog without an upstream (More actions → Duplicate) and change it there.'
  }
  return null
})

const fileChanged = computed(() => fileContent.value !== null && editedContent.value !== fileContent.value.content)

watch(fileContent, (content) => {
  editedContent.value = content?.content ?? ''
  commitMessage.value = ''
  saveFailure.value = null
})

function discardEdit(): void {
  editedContent.value = fileContent.value?.content ?? ''
  saveFailure.value = null
}

/** Every file path of the profile, relative to its directory. */
const allFilePaths = computed(() => {
  const paths: string[] = []
  const walk = (nodes: DeployProfileFileNode[]) => {
    for (const node of nodes) {
      if (node.kind === 'file') paths.push(node.path)
      walk(node.children)
    }
  }
  walk(files.value)
  return paths
})

/** A path below the profile's directory as a path from the repository's root. */
function inRepository(pathInProfile: string): string {
  const directory = listing.value?.deploy_profile_path ?? ''
  return directory ? `${directory}/${pathInProfile}` : pathInProfile
}

function failureText(error: unknown, fallback: string): string {
  return error instanceof Error ? formatApiErrorWithReport(error, fallback) : fallback
}

/** After a commit: say what the import found, then show the new content. */
async function afterChange(result: RepositoryCommitResult, openAfter: string | null): Promise<void> {
  const catalogAfter = result.model_catalog
  if (!result.import_finished) {
    toast.success('Saved; the catalog is still importing it', { description: result.import_pending_reason ?? undefined })
  } else if (catalogAfter.last_fetch_status === 'failed') {
    toast.error('Saved, but the catalog could not import it', { description: catalogAfter.last_fetch_reason ?? undefined })
  } else {
    toast.success(`Saved as commit ${result.model_catalog_revision_id.slice(0, 7)}`)
  }
  catalog.value = catalogAfter
  await loadFiles()
  void loadRecord()
  if (openAfter !== null && profilePath.value !== null) {
    await router.replace(deployProfileFileRoute(props.modelCatalogId, profilePath.value, openAfter))
  }
}

async function commit(change: { write?: RepositoryFileWrite[]; remove?: string[]; message: string }, openAfter: string | null): Promise<boolean> {
  if (listing.value === null) return false
  saving.value = true
  saveFailure.value = null
  try {
    const result = await commitRepositoryFiles({
      model_catalog_id: props.modelCatalogId,
      base_model_catalog_revision_id: listing.value.model_catalog_revision_id,
      write_files: (change.write ?? []).map((file) => ({ ...file, path: inRepository(file.path) })),
      delete_paths: (change.remove ?? []).map(inRepository),
      message: change.message,
    })
    await afterChange(result, openAfter)
    return true
  } catch (error: unknown) {
    saveFailure.value = failureText(error, 'The change could not be saved')
    toast.error('The change could not be saved', { description: saveFailure.value })
    return false
  } finally {
    saving.value = false
  }
}

async function saveOpenFile(): Promise<void> {
  const open = fileContent.value
  if (open === null || !fileChanged.value) return
  await commit(
    { write: [{ path: open.path, content: editedContent.value }], message: commitMessage.value.trim() || `Change ${open.path}` },
    open.path,
  )
}

async function createFile(path: string, upload: File | null): Promise<void> {
  let write: RepositoryFileWrite = { path, content: '' }
  if (upload !== null) {
    try {
      write = { path, content_base64: await fileAsBase64(upload) }
    } catch (error: unknown) {
      toast.error('The file could not be read', { description: failureText(error, `The file ${upload.name} could not be read`) })
      return
    }
  }
  // An uploaded file is not opened: the view shows text files only, and lists the others.
  if (await commit({ write: [write], message: `Add ${path}` }, upload === null ? path : null)) {
    newFileDialogOpen.value = false
  }
}

const deleteProfileDialogOpen = ref(false)

/** Delete the profile's whole directory in one commit, then return to the model list. */
async function deleteProfile(): Promise<void> {
  const current = listing.value
  if (current === null) return
  saving.value = true
  saveFailure.value = null
  try {
    const result = await commitRepositoryFiles({
      model_catalog_id: props.modelCatalogId,
      base_model_catalog_revision_id: current.model_catalog_revision_id,
      write_files: [],
      delete_paths: [current.deploy_profile_path],
      message: `Delete deploy profile ${current.deploy_profile_path}`,
    })
    deleteProfileDialogOpen.value = false
    toast.success(`Deleted ${profileName.value} as commit ${result.model_catalog_revision_id.slice(0, 7)}`)
    await router.push({ name: RouteNames.Models })
  } catch (error: unknown) {
    saveFailure.value = failureText(error, 'The deploy profile could not be deleted')
  } finally {
    saving.value = false
  }
}

async function deleteOpenFile(): Promise<void> {
  const node = selectedNode.value
  if (node === undefined || node.kind !== 'file') return
  if (!window.confirm(`Delete ${node.path} from ${profileName.value}? This is a new commit; the file stays in the catalog's history.`)) return
  await commit({ remove: [node.path], message: `Delete ${node.path}` }, null)
}

async function openDuplicate(target: { modelCatalogId: string; deployProfilePath: string }): Promise<void> {
  duplicateDialogOpen.value = false
  await router.push(deployProfileFileRoute(target.modelCatalogId, target.deployProfilePath))
}

/** The file the files view keeps in its address: the one open, unless it is the one the
 * control plane opens first anyway. */
function openFileToKeep(): string | null {
  const open = selectedNode.value?.path ?? null
  return open === listing.value?.default_open_path ? null : open
}

/** Switch between the overview, the files and the revisions; the files view reopens
 * the file open before. */
function switchView(next: string | number): void {
  if (profilePath.value === null) return
  if (next === 'overview') void router.replace(deployProfileRoute(props.modelCatalogId, profilePath.value))
  else if (next === 'revisions') void router.replace(deployProfileRevisionsRoute(props.modelCatalogId, profilePath.value))
  else void router.replace(deployProfileFileRoute(props.modelCatalogId, profilePath.value, openFileToKeep()))
}

/** The Revisions tab updated the catalog: the page's own reads follow. */
function afterCatalogUpdate(): void {
  void loadCatalog()
  void loadRecord()
  void loadFiles()
}

/** Open one of the profile's files, from the overview. */
function openInFiles(path: string): void {
  if (profilePath.value === null) return
  void router.push(deployProfileFileRoute(props.modelCatalogId, profilePath.value, path))
}

function openDeployPage(): void {
  if (profilePath.value === null) return
  void router.push({
    name: RouteNames.Deploy,
    query: { catalog: props.modelCatalogId, profile: profilePath.value },
  })
}
/** The file the address opens; null opens the one the control plane opens first. */
const requestedPath = computed(() => location.value?.filePath ?? null)

/** Every directory starts collapsed, except the ones that hold the file the page opens
 * (a link to the file, or the file the control plane opens first): a selected file is never hidden in a closed folder. */
const initiallyExpandedPaths = computed(() => {
  const opened = requestedPath.value ?? listing.value?.default_open_path ?? ''
  const segments = opened.split('/').slice(0, -1)
  return segments.map((_, index) => segments.slice(0, index + 1).join('/'))
})

function findNode(nodes: DeployProfileFileNode[], path: string): DeployProfileFileNode | undefined {
  for (const node of nodes) {
    if (node.path === path) return node
    const found = findNode(node.children, path)
    if (found) return found
  }
  return undefined
}

function profileReference() {
  return { modelCatalogId: props.modelCatalogId, deployProfilePath: profilePath.value ?? '' }
}

async function loadFiles() {
  listing.value = null
  selectedNode.value = undefined
  fileContent.value = null
  filesError.value = null
  contentError.value = null
  loadingFiles.value = true
  try {
    listing.value = await listDeployProfileFiles(profileReference())
  } catch (error: unknown) {
    filesError.value = apiFailureOf(error, 'The deploy profile files could not be listed')
  } finally {
    loadingFiles.value = false
  }
  if (listing.value !== null) {
    await openPath(requestedPath.value ?? listing.value.default_open_path)
  }
}

/** Open the file at `path`: the one the address names, or by default the one the control plane chose. */
async function openPath(path: string) {
  const node = findNode(files.value, path)
  // The control plane serves only listed files; opening a path the tree does not hold
  // still asks, so its refusal -- with the next step -- is what the operator reads.
  await openFile(
    node ?? {
      name: path,
      path,
      kind: 'file',
      size_bytes: null,
      language: null,
      viewable: true,
      children: [],
    },
  )
}

async function openFile(node: DeployProfileFileNode) {
  selectedNode.value = node
  loadingContent.value = true
  contentError.value = null
  fileContent.value = null
  try {
    const content = await readDeployProfileFile(profileReference(), node.path)
    // A slower answer for a file the operator already clicked away from is dropped.
    if (selectedNode.value?.path === node.path) {
      fileContent.value = content
    }
  } catch (error: unknown) {
    if (selectedNode.value?.path === node.path) {
      contentError.value = apiFailureOf(error, `The file ${node.path} could not be opened`)
    }
  } finally {
    if (selectedNode.value?.path === node.path) {
      loadingContent.value = false
    }
  }
}

function onSelect(event: TreeItemSelectEvent<DeployProfileFileNode>, node: DeployProfileFileNode) {
  // A directory only expands and collapses, and a file the view cannot display is
  // listed but never selected: neither replaces the file on the right.
  if (node.kind !== 'file' || !node.viewable) {
    event.preventDefault()
    return
  }
  if (node.path === selectedNode.value?.path) return
  // An unsaved edit is never dropped without the operator's word.
  if (fileChanged.value && !window.confirm(`Discard the unsaved change to ${selectedNode.value?.path}?`)) {
    event.preventDefault()
    return
  }
  // Replace, not push: Back returns to the model list, not through every file opened.
  if (profilePath.value !== null) {
    void router.replace(deployProfileFileRoute(props.modelCatalogId, profilePath.value, node.path))
  }
}

// A file picked in the tree (or an address edited by hand) arrives through the address.
watch(requestedPath, (path) => {
  // The overview's address names no file; the files view keeps the one it shows.
  if (listing.value === null || props.view !== 'files') return
  const target = path ?? listing.value.default_open_path
  if (target !== selectedNode.value?.path) {
    void openPath(target)
  }
})

// Each source is compared on its own: a new file in the address, or a switch between
// the views, keeps the profile and reads nothing again.
watch(
  [() => props.modelCatalogId, () => props.deployProfilePath, () => props.repositoryPath],
  ([modelCatalogId], before) => {
    void resolveLocation(before === undefined || before[0] !== modelCatalogId)
  },
  { immediate: true },
)

watch(
  [() => props.modelCatalogId, profilePath],
  ([, path]) => {
    if (path === null) return
    void loadFiles()
    void loadRecord()
    void loadCatalog()
  },
  { immediate: true },
)
</script>
