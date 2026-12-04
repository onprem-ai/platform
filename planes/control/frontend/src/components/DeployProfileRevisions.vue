<!-- src/components/DeployProfileRevisions.vue -->
<template>
  <div class="flex flex-col gap-3" data-testid="deploy-profile-revisions">
    <!-- The read failed: the control plane's reason, and a way to ask again. -->
    <div
      v-if="failure !== null"
      class="flex flex-wrap items-start gap-3 rounded border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive"
      data-testid="deploy-profile-revisions-error"
    >
      <ApiFailureMessage :failure="failure" class="min-w-0 flex-1" />
      <Button variant="outline" size="sm" data-testid="deploy-profile-revisions-retry" @click="load">Retry</Button>
    </div>

    <template v-else>
      <!-- What waits to be applied, the action that applies it, and the upstream's own
           history. Each is drawn always; a spinner stands for an answer not here yet. -->
      <div class="flex flex-wrap items-center gap-2 text-sm">
        <Loader2
          v-if="list === null"
          class="h-4 w-4 animate-spin text-muted-foreground"
          aria-label="Loading"
          data-testid="deploy-profile-revisions-summary-loading"
        />
        <span v-else data-testid="deploy-profile-revisions-available">{{ availableSummary }}</span>
        <Button
          variant="outline"
          size="sm"
          :disabled="updateUnavailableReason !== null"
          :title="updateUnavailableReason ?? 'Update the catalog to its newest revision'"
          data-testid="deploy-profile-revisions-update"
          @click="updateCatalog"
        >
          <Loader2 v-if="updating || (list === null && updateAvailable === null)" class="h-4 w-4 animate-spin" />
          Update catalog
        </Button>
        <InfoHint
          v-if="updateUnavailableReason !== null && list !== null"
          :text="updateUnavailableReason"
          data-testid="deploy-profile-revisions-update-reason"
        />
        <Button
          as-child
          variant="outline"
          size="sm"
          class="ml-auto"
          :class="historyUrl === null ? 'pointer-events-none opacity-50' : ''"
        >
          <a
            :href="historyUrl ?? undefined"
            :aria-disabled="historyUrl === null"
            :tabindex="historyUrl === null ? -1 : undefined"
            :title="historyTitle"
            target="_blank"
            rel="noopener noreferrer"
            data-testid="deploy-profile-revisions-history"
          >
            <Loader2 v-if="list === null" class="h-4 w-4 animate-spin" />
            <ExternalLink v-else class="h-4 w-4" aria-hidden="true" />
            Full history
          </a>
        </Button>
        <InfoHint
          v-if="list !== null && historyUrl === null"
          :text="historyTitle"
          data-testid="deploy-profile-revisions-history-reason"
        />
      </div>

      <p
        v-if="list !== null && list.deployed_revisions === null"
        class="text-xs text-muted-foreground"
        data-testid="deploy-profile-revisions-no-deployments"
      >Deployments are not shown: your account cannot read inference services.</p>
      <p
        v-else-if="inventoryRefusal !== null"
        class="select-text text-xs text-destructive"
        data-testid="deploy-profile-revisions-inventory-refused"
      >Deployments are not shown: {{ inventoryRefusal }}</p>

      <div class="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Date</TableHead>
              <TableHead>Type</TableHead>
              <TableHead>Change</TableHead>
              <TableHead>Pull request</TableHead>
              <TableHead>Revision</TableHead>
              <TableHead>Status</TableHead>
              <TableHead class="text-right">Deploy</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            <TableRow v-if="list === null">
              <TableCell colspan="7">
                <Loader2
                  class="mx-auto h-4 w-4 animate-spin text-muted-foreground"
                  aria-label="Loading"
                  data-testid="deploy-profile-revisions-loading"
                />
              </TableCell>
            </TableRow>
            <TableRow v-else-if="list.revisions.length === 0">
              <TableCell colspan="7" class="text-center text-muted-foreground" data-testid="deploy-profile-revisions-empty">
                No commit of the catalog changed a file of this deploy profile.
              </TableCell>
            </TableRow>
            <TableRow
              v-for="row in list?.revisions ?? []"
              v-else
              :key="row.model_catalog_revision_id"
              :class="row.applied ? '' : 'text-muted-foreground'"
              :data-testid="`deploy-profile-revision-${row.model_catalog_revision_id}`"
              :data-applied="row.applied"
            >
              <TableCell class="whitespace-nowrap tabular-nums" :title="new Date(row.committed_at).toLocaleString()">
                {{ localDate(row.committed_at) }}
              </TableCell>
              <TableCell class="whitespace-nowrap">
                <span class="inline-flex items-center gap-1">
                  <Badge v-if="changeTypeLabel(row.change_type) !== null" variant="secondary" data-testid="deploy-profile-revision-type">
                    {{ changeTypeLabel(row.change_type) }}
                  </Badge>
                  <span
                    v-else
                    class="text-muted-foreground"
                    title="The commit's subject names no change type"
                    data-testid="deploy-profile-revision-type"
                  >N/A</span>
                  <Badge v-if="row.breaking" variant="destructive" title="The commit is marked as a breaking change">breaking</Badge>
                </span>
              </TableCell>
              <TableCell class="min-w-[16rem]" :title="row.subject" data-testid="deploy-profile-revision-text">
                {{ row.text }}<span v-if="row.scope !== null" class="text-muted-foreground"> ({{ row.scope }})</span>
              </TableCell>
              <TableCell class="whitespace-nowrap" data-testid="deploy-profile-revision-pull-request">
                <a
                  v-if="row.pull_request_number !== null && row.pull_request_url !== null"
                  :href="row.pull_request_url"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="underline underline-offset-2"
                >#{{ row.pull_request_number }}</a>
                <span v-else-if="row.pull_request_number !== null">#{{ row.pull_request_number }}</span>
                <span v-else class="text-muted-foreground" title="The commit's subject names no pull request">N/A</span>
              </TableCell>
              <TableCell class="whitespace-nowrap font-mono text-xs" data-testid="deploy-profile-revision-commit">
                <a
                  v-if="row.commit_url !== null"
                  :href="row.commit_url"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="underline underline-offset-2"
                  :title="row.model_catalog_revision_id"
                >{{ shortRevision(row.model_catalog_revision_id) }}</a>
                <span v-else :title="row.model_catalog_revision_id">{{ shortRevision(row.model_catalog_revision_id) }}</span>
              </TableCell>
              <TableCell data-testid="deploy-profile-revision-status">
                <span class="flex flex-col items-start gap-1">
                  <Badge
                    v-if="!row.applied"
                    variant="outline"
                    title="The catalog's branch holds this change; the catalog has not been updated to it yet"
                  >Available</Badge>
                  <Badge
                    v-if="row.model_catalog_revision_id === list?.current_revision_id"
                    variant="default"
                    title="What a deploy without a revision runs"
                  >Catalog's current</Badge>
                  <!-- Not answered yet is a spinner, never "not deployed". -->
                  <Loader2
                    v-if="groups === null && deploymentsShown"
                    class="h-3.5 w-3.5 animate-spin text-muted-foreground"
                    aria-label="Loading the deployments"
                  />
                  <span
                    v-for="group in groupsOn(row.model_catalog_revision_id)"
                    :key="`${group.inferenceServiceId}-${group.modelCatalogRevisionId}`"
                    class="inline-flex flex-wrap items-center gap-1 text-xs"
                    :data-testid="`deploy-profile-revision-deployed-${group.inferenceServiceId}`"
                  >
                    <Badge variant="secondary" title="An inference service runs this revision of the profile">Deployed</Badge>
                    <RouterLink :to="{ name: RouteNames.Deployments }" class="font-mono underline underline-offset-2">{{ serviceLabel(group) }}</RouterLink>
                    <span>{{ replicaCountLabel(group) }}</span>
                    <!-- The catalog commit of the deploy, when it is a later one that left
                         the profile as this row holds it. -->
                    <InfoHint
                      v-if="group.modelCatalogRevisionId !== row.model_catalog_revision_id"
                      :text="deployedAtAnotherCommit(group)"
                    />
                    <span
                      v-if="group.edited"
                      class="rounded-full border border-amber-600/60 px-1.5 py-0.5 text-[10px] font-medium text-amber-800 dark:text-amber-300"
                      title="The deploy profile was edited at deploy: this model runs its own copy, not the catalog's"
                    >Edited</span>
                  </span>
                  <span
                    v-if="groups !== null && deploymentsShown && groupsOn(row.model_catalog_revision_id).length === 0"
                    class="text-xs text-muted-foreground"
                    title="No inference service runs this revision"
                  >Not deployed</span>
                </span>
              </TableCell>
              <TableCell class="text-right">
                <Button v-if="row.applied" as-child variant="outline" size="sm">
                  <RouterLink
                    :to="deployLink(row)"
                    :title="`Deploy revision ${shortRevision(row.model_catalog_revision_id)}`"
                    :data-testid="`deploy-profile-revision-deploy-${row.model_catalog_revision_id}`"
                  >
                    <Rocket class="h-4 w-4" aria-hidden="true" />Deploy
                  </RouterLink>
                </Button>
                <span v-else class="inline-flex items-center gap-1">
                  <Button
                    variant="outline"
                    size="sm"
                    disabled
                    :data-testid="`deploy-profile-revision-deploy-${row.model_catalog_revision_id}`"
                  >
                    <Rocket class="h-4 w-4" aria-hidden="true" />Deploy
                  </Button>
                  <InfoHint text="This change is not applied yet. Update the catalog first; then it can be deployed." />
                </span>
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>
      </div>

      <!-- Replicas at a commit no row holds (the catalog's repository lost it). -->
      <div
        v-if="unlistedGroups.length > 0"
        class="rounded border border-amber-600/40 p-3 text-xs"
        data-testid="deploy-profile-revisions-unlisted"
      >
        <p class="font-medium">Deployed at a revision this list does not hold:</p>
        <ul class="mt-1 list-disc pl-5">
          <li v-for="group in unlistedGroups" :key="`${group.inferenceServiceId}-${group.modelCatalogRevisionId}`">
            <RouterLink :to="{ name: RouteNames.Deployments }" class="font-mono underline underline-offset-2">{{ serviceLabel(group) }}</RouterLink>
            {{ replicaCountLabel(group) }} at
            <code class="font-mono" :title="group.modelCatalogRevisionId">{{ shortRevision(group.modelCatalogRevisionId) }}</code>
          </li>
        </ul>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
/**
 * The Revisions tab of a deploy profile: every commit of its catalog that changed the
 * profile, which of them its inference services run, and a Deploy for each.
 *
 * The tab reads its own list (`deploy-profiles/revisions/list`) with its own spinner,
 * failure and retry: the profile page's other reads neither wait for it nor fail with
 * it. It reads again when the profile was built from another revision, when the catalog
 * gains or loses an update, and when the profile's services or their revisions change
 * in the live inventory.
 */
import { computed, ref, watch } from 'vue'
import { RouterLink, type RouteLocationRaw } from 'vue-router'
import { ExternalLink, Loader2, Rocket } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { RouteNames } from '@/router/route-names'
import { useAuthStore } from '@/stores/auth'
import { useLiveStream } from '@/stores/liveStats'
import {
  changeTypeLabel,
  deployedGroups,
  deployedGroupsKey,
  fetchDeployProfileRevisions,
  localDate,
  shortRevision,
  type DeployedGroup,
  type DeployProfileRevisionList,
  type DeployProfileRevisionRow,
} from '@/utils/deployProfileRevisions'
import { apiFailureOf, showFailureToast, type ApiFailure } from '@/utils/error'
import { fetchModelCatalogUpdates } from '@/utils/modelCatalogSources'
import { shortUuid } from '@/utils/shortUuid'

const props = defineProps<{
  modelCatalogId: string
  deployProfilePath: string
  /** The catalog revision the profile page shows the profile from; null until known. */
  builtFromRevisionId: string | null
  /** Whether the catalog offers a newer revision; null until the control plane answered. */
  updateAvailable: boolean | null
}>()

const emit = defineEmits<{ catalogUpdated: [] }>()

const auth = useAuthStore()
const liveStats = useLiveStream('inference_service_inventory')

/** The list; null until the control plane answered, and after a failed read. */
const list = ref<DeployProfileRevisionList | null>(null)
const failure = ref<ApiFailure | null>(null)
const updating = ref(false)
let request = 0

/** Read the list. A read of what is already shown keeps showing it until the answer. */
async function load(): Promise<void> {
  const current = ++request
  failure.value = null
  try {
    const answer = await fetchDeployProfileRevisions(props.modelCatalogId, props.deployProfilePath)
    if (current === request) list.value = answer
  } catch (error: unknown) {
    if (current === request) {
      list.value = null
      failure.value = apiFailureOf(error, `The revisions of ${props.deployProfilePath} could not be read`)
    }
  }
}

const inventoryRefusal = computed(() => liveStats.subscriptionRefusals.inference_service_inventory ?? null)
/** Whether the status column says what is deployed: the account may read it and the
 * channel was not refused. */
const deploymentsShown = computed(() => list.value?.deployed_revisions != null && inventoryRefusal.value === null)

/** The profile's replicas by service and commit; null until both the list and the live
 * inventory answered. */
const groups = computed<DeployedGroup[] | null>(() => {
  const snapshot = liveStats.inferenceServiceInventory
  const deployed = list.value?.deployed_revisions ?? null
  if (snapshot === null || deployed === null) return null
  return deployedGroups(snapshot, props.modelCatalogId, props.deployProfilePath, deployed)
})

function groupsOn(modelCatalogRevisionId: string): DeployedGroup[] {
  return (groups.value ?? []).filter((group) => group.shownOnRevisionId === modelCatalogRevisionId)
}

// Only what the control plane answered no row for: a deployment the list has not
// named yet is waiting for the next read, not unlisted.
const unlistedGroups = computed(() =>
  (groups.value ?? []).filter((group) => group.rowAnswered && group.shownOnRevisionId === null),
)

/** What the profile runs, whatever the list says: the pairs of service and commit in
 * the live inventory. Null until the inventory answered. */
const inventoryPairs = computed<string | null>(() => {
  const snapshot = liveStats.inferenceServiceInventory
  if (snapshot === null) return null
  return deployedGroupsKey(deployedGroups(snapshot, props.modelCatalogId, props.deployProfilePath, []))
})

function serviceLabel(group: DeployedGroup): string {
  return group.routingModelId ?? `Service ${shortUuid(group.inferenceServiceId)}`
}

function replicaCountLabel(group: DeployedGroup): string {
  return group.replicaCount === 1 ? ', 1 replica' : `, ${group.replicaCount} replicas`
}

/** The group's own commit, when it is not the row's: the catalog was at a later commit
 * that did not change this profile. */
function deployedAtAnotherCommit(group: DeployedGroup): string {
  return `Deployed at catalog commit ${shortRevision(group.modelCatalogRevisionId)}, which did not change this profile. The model runs the profile as this row holds it.`
}

/** The deploy page for one row; the newest applied row is a deploy without a revision. */
function deployLink(row: DeployProfileRevisionRow): RouteLocationRaw {
  const query: Record<string, string> = { catalog: props.modelCatalogId, profile: props.deployProfilePath }
  if (row.model_catalog_revision_id !== list.value?.current_revision_id) query.revision = row.model_catalog_revision_id
  return { name: RouteNames.Deploy, query }
}

const availableCount = computed(() => (list.value?.revisions ?? []).filter((row) => !row.applied).length)

const availableSummary = computed(() => {
  if (availableCount.value === 0) return 'Every change is applied.'
  return availableCount.value === 1
    ? '1 change available, not applied yet.'
    : `${availableCount.value} changes available, not applied yet.`
})

const historyUrl = computed(() => list.value?.history_url ?? null)
const historyTitle = computed(() => {
  if (list.value === null) return 'Loading'
  return historyUrl.value === null
    ? 'This catalog follows no repository on github.com, so there is no page to open'
    : "Open the profile directory's history on github.com"
})

/** Why "Update catalog" is disabled, or null when it can run. */
const updateUnavailableReason = computed<string | null>(() => {
  if (!auth.can('model-catalog:write')) {
    return 'Updating the model catalog needs the model-catalog:write permission; ask an administrator'
  }
  if (updating.value) return 'The catalog is being updated'
  if (list.value === null) return 'Reading the revisions'
  if (availableCount.value === 0 && props.updateAvailable !== true) return 'The catalog has no update to apply'
  return null
})

async function updateCatalog(): Promise<void> {
  if (updateUnavailableReason.value !== null) return
  updating.value = true
  try {
    const catalog = await fetchModelCatalogUpdates(props.modelCatalogId)
    if (catalog.last_fetch_status === 'failed') {
      toast.error('The catalog could not be updated', { description: catalog.last_fetch_reason ?? undefined })
    } else {
      toast.success('The catalog was updated')
    }
    emit('catalogUpdated')
    await load()
  } catch (error: unknown) {
    showFailureToast('The catalog could not be updated', error, 'The catalog could not be updated')
  } finally {
    updating.value = false
  }
}

// Another profile starts from nothing.
watch(
  [() => props.modelCatalogId, () => props.deployProfilePath],
  () => {
    list.value = null
    void load()
  },
  { immediate: true },
)

// The same profile read again keeps what it shows until the answer. A first answer of
// any of the three (null before) is no change: the list read on open is current.
watch(
  [() => props.builtFromRevisionId, () => props.updateAvailable, inventoryPairs],
  (now, before) => {
    if (now.some((value, index) => before[index] !== null && before[index] !== value)) void load()
  },
)
</script>
