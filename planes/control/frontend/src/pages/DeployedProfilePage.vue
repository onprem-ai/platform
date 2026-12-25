<template>
  <div class="flex h-[calc(100vh-4rem)] min-h-[32rem] flex-col gap-3">
    <div class="flex flex-col gap-1">
      <h1 class="text-2xl font-semibold">Files as deployed</h1>
      <p class="text-sm text-muted-foreground">
        The files a deploy ran, the operator's edits included. They stay after the model or its deploy profile is removed.
      </p>
    </div>

    <ApiFailureMessage
      v-if="listFailure !== null"
      :failure="listFailure"
      data-testid="deployed-profile-error"
      class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive"
    />
    <template v-else>
      <dl class="grid grid-cols-[max-content_1fr] items-center gap-x-4 gap-y-1 text-sm">
        <dt class="text-muted-foreground">Deployed</dt>
        <dd data-testid="deployed-profile-deploys">
          <Loader2 v-if="listing === null" class="h-3.5 w-3.5 animate-spin text-muted-foreground" />
          <span v-else-if="newestDeploy === null" title="No audit record names the deploy">N/A</span>
          <span v-else class="flex flex-wrap items-center gap-x-1.5">
            <span class="font-mono font-medium">{{ newestDeploy.routing_model_id ?? 'N/A' }}</span>
            <span>{{ new Date(newestDeploy.deployed_at).toLocaleString() }}</span>
            <span class="text-muted-foreground">service</span>
            <ShortUuid :uuid="newestDeploy.inference_service_id" />
            <span class="text-muted-foreground">{{ newestDeploy.removed ? '(since removed)' : '(running)' }}</span>
            <span v-if="listing.deploys_of_these_files_total > 1" class="text-muted-foreground">
              and {{ listing.deploys_of_these_files_total - 1 }} earlier with the same files
            </span>
          </span>
        </dd>

        <dt class="text-muted-foreground">Deploy profile</dt>
        <dd data-testid="deployed-profile-original">
          <Loader2 v-if="listing === null" class="h-3.5 w-3.5 animate-spin text-muted-foreground" />
          <span v-else-if="listing.catalog_profile === null" :title="listing.not_compared_reason ?? undefined">N/A</span>
          <span v-else class="flex flex-wrap items-center gap-x-1.5">
            <span v-if="listing.catalog_profile.unavailable_reason !== null" class="font-mono">{{ listing.catalog_profile.deploy_profile_path }}</span>
            <DeployProfileMention
              v-else
              :model-catalog-id="listing.catalog_profile.model_catalog_id"
              :deploy-profile-path="listing.catalog_profile.deploy_profile_path"
              :model-catalog-revision-id="listing.catalog_profile.model_catalog_revision_id"
            />
            <span class="text-muted-foreground">at commit</span>
            <span
              v-if="listing.catalog_profile.model_catalog_revision_id !== null"
              class="font-mono"
              :title="listing.catalog_profile.model_catalog_revision_id"
            >{{ listing.catalog_profile.model_catalog_revision_id.slice(0, 7) }}</span>
            <span v-else title="The record of this deploy does not hold the commit; the link opens the current deploy profile">N/A</span>
            <span
              v-if="listing.catalog_profile.unavailable_reason !== null"
              class="inline-flex items-center gap-1 text-amber-800 dark:text-amber-300"
              data-testid="deployed-profile-original-unavailable"
            >
              <AlertTriangle class="h-3.5 w-3.5" aria-hidden="true" />{{ listing.catalog_profile.unavailable_reason }}
            </span>
          </span>
        </dd>

        <dt class="text-muted-foreground">Edited at deploy</dt>
        <dd data-testid="deployed-profile-edited">
          <Loader2 v-if="listing === null" class="h-3.5 w-3.5 animate-spin text-muted-foreground" />
          <span v-else-if="listing.edited_at_deploy === null" title="No record says whether the files were edited">N/A</span>
          <span v-else>{{ listing.edited_at_deploy ? 'Yes' : 'No' }}</span>
        </dd>

        <dt class="text-muted-foreground">Digest</dt>
        <dd data-testid="deployed-profile-digest">
          <Loader2 v-if="listing === null" class="h-3.5 w-3.5 animate-spin text-muted-foreground" />
          <span v-else class="flex min-w-0 items-center gap-1">
            <span class="truncate font-mono text-xs" title="Names exactly these files: the same files have the same digest">{{ listing.deployed_profile_snapshot_digest }}</span>
            <button
              type="button"
              class="flex-shrink-0 text-muted-foreground transition-colors hover:text-foreground"
              aria-label="Copy the digest"
              title="Copy the digest"
              @click="copyToClipboard(listing.deployed_profile_snapshot_digest)"
            >
              <Copy class="h-3 w-3" :stroke-width="1.5" />
            </button>
          </span>
        </dd>
      </dl>

      <DeployProfileFileBrowser
        :nodes="listing?.files ?? []"
        :loading="listing === null"
        :selected-path="openPath"
        :expanded-paths="directoriesHolding(openPath ?? '')"
        :content-loading="openPath !== null && file === null && fileFailure === null"
        :content-failure="fileFailure"
        :content-ready="file !== null"
        :marks="listing?.changes ?? {}"
        @select="(node) => void router.replace(deployedProfileRoute(deployedProfile, node.path))"
      >
        <template v-if="file !== null">
          <div class="flex items-center gap-3 border-b p-2">
            <Tabs v-model="view">
              <TabsList :aria-label="`Views of ${file.path}`">
                <TabsTrigger value="file" data-testid="deployed-profile-view-file">File</TabsTrigger>
                <TabsTrigger value="changes" data-testid="deployed-profile-view-changes">Changes</TabsTrigger>
              </TabsList>
            </Tabs>
            <span class="truncate font-mono text-xs text-muted-foreground">{{ file.path }}</span>
          </div>
          <template v-if="view === 'changes'">
            <DiffView
              v-if="file.diff !== null"
              :diff="file.diff"
              :label="`Changes of ${file.path} from the catalog's version`"
            />
            <p v-else class="p-4 text-sm text-muted-foreground" data-testid="deployed-profile-no-changes">
              {{ file.not_compared_reason === null
                ? 'No changes from the catalog.'
                : `The changes cannot be shown. ${file.not_compared_reason}` }}
            </p>
          </template>
          <p v-else-if="file.content === null" class="p-4 text-sm text-muted-foreground">
            This file was removed for the deploy.
          </p>
          <CodeEditor
            v-else
            :key="file.path"
            :model-value="file.content"
            :language="file.language"
            readonly
            class="min-h-0 min-w-0 flex-1 code-editor-borderless"
          />
        </template>
      </DeployProfileFileBrowser>
    </template>
  </div>
</template>

<script setup lang="ts">
/**
 * The files one deploy ran, as the control plane keeps them: by their digest, or by the
 * id of an inference service or a replica that ran them, which the address then replaces
 * by the digest. Nothing here needs the service, the deploy profile or its catalog to
 * exist still.
 */
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { AlertTriangle, Copy, Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import CodeEditor from '@/components/CodeEditor.vue'
import DeployProfileFileBrowser from '@/components/DeployProfileFileBrowser.vue'
import DeployProfileMention from '@/components/DeployProfileMention.vue'
import DiffView from '@/components/DiffView.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { deployedProfileRoute } from '@/router/deploy-profile-routes'
import { copyToClipboard } from '@/utils/clipboard'
import {
  listDeployedProfileFiles,
  readDeployedProfileFile,
  type DeployedProfileFileContent,
  type DeployedProfileFiles,
} from '@/utils/deployedProfileCommands'
import { directoriesHolding } from '@/utils/deployProfileFileCommands'
import { apiFailureOf, type ApiFailure } from '@/utils/error'

const props = withDefaults(defineProps<{
  /** The digest, or the id of an inference service or a replica. */
  deployedProfile: string
  /** The file the address opens; null opens the one the control plane chose. */
  filePath?: string | null
}>(), { filePath: null })

const router = useRouter()

/** Null until the control plane answered. */
const listing = ref<DeployedProfileFiles | null>(null)
const listFailure = ref<ApiFailure | null>(null)
const file = ref<DeployedProfileFileContent | null>(null)
const fileFailure = ref<ApiFailure | null>(null)
const view = ref<string | number>('file')

const newestDeploy = computed(() => listing.value?.deploys_of_these_files[0] ?? null)
const openPath = computed(() =>
  listing.value === null ? null : props.filePath ?? listing.value.default_open_path)

watch(() => props.deployedProfile, async (wanted) => {
  // The address took the digest in place of the id: the same files.
  if (listing.value?.deployed_profile_snapshot_digest === wanted) return
  listing.value = null
  listFailure.value = null
  try {
    const answer = await listDeployedProfileFiles(wanted)
    if (props.deployedProfile !== wanted) return
    view.value = Object.keys(answer.changes).length > 0 ? 'changes' : 'file'
    listing.value = answer
    if (answer.deployed_profile_snapshot_digest !== wanted) {
      await router.replace(deployedProfileRoute(answer.deployed_profile_snapshot_digest, props.filePath))
    }
  } catch (error: unknown) {
    if (props.deployedProfile === wanted) {
      listFailure.value = apiFailureOf(error, 'The files of this deploy could not be read')
    }
  }
}, { immediate: true })

watch([() => listing.value?.deployed_profile_snapshot_digest, openPath], async ([digest, path]) => {
  file.value = null
  fileFailure.value = null
  if (digest === undefined || path === null) return
  // An answer for a file the operator already left is dropped.
  const isOpen = () => openPath.value === path && listing.value?.deployed_profile_snapshot_digest === digest
  try {
    const answer = await readDeployedProfileFile(digest, path)
    if (isOpen()) file.value = answer
  } catch (error: unknown) {
    if (isOpen()) fileFailure.value = apiFailureOf(error, `The file ${path} could not be opened`)
  }
}, { immediate: true })
</script>
