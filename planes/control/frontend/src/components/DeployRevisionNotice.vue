<!-- src/components/DeployRevisionNotice.vue -->
<template>
  <section class="flex flex-col gap-2 rounded-md border p-3 text-sm" data-testid="deploy-revision">
    <!-- The read failed: the reason, and a way to ask again. The deploy form below has
         its own reads and is not held by this one. -->
    <div v-if="failure !== null" class="flex flex-wrap items-start gap-3 text-destructive" data-testid="deploy-revision-error">
      <ApiFailureMessage :failure="failure" class="min-w-0 flex-1" />
      <Button variant="outline" size="sm" data-testid="deploy-revision-retry" @click="load">Retry</Button>
    </div>
    <Loader2
      v-else-if="list === null"
      class="h-4 w-4 animate-spin text-muted-foreground"
      aria-label="Loading"
      data-testid="deploy-revision-loading"
    />
    <template v-else>
      <p data-testid="deploy-revision-line">
        <template v-if="row !== null">
          Revision <code class="font-mono" :title="modelCatalogRevisionId">{{ shortRevision(modelCatalogRevisionId) }}</code>
          of {{ localDate(row.committed_at) }}: {{ row.text }}
        </template>
        <template v-else>
          Revision <code class="font-mono" :title="modelCatalogRevisionId">{{ shortRevision(modelCatalogRevisionId) }}</code>:
          this commit is not one of the changes of this profile. If the catalog holds it, the deploy
          runs the profile as the catalog held it then. The control plane checks the revision when you deploy.
        </template>
        <span class="text-muted-foreground" data-testid="deploy-revision-currency">
          {{ isCurrent ? " This is the catalog's current revision." : " This is not the catalog's current revision." }}
        </span>
      </p>
      <p class="text-xs text-muted-foreground">
        A new service from the form below runs this revision. A running service keeps its own copy of the profile until "Move to this revision".
      </p>

      <!-- The running services of the profile that are on another revision. -->
      <p v-if="list.deployed_revisions === null" class="text-xs text-muted-foreground" data-testid="deploy-revision-no-deployments">
        Running services are not shown: your account cannot read inference services.
      </p>
      <Loader2
        v-else-if="otherGroups === null"
        class="h-4 w-4 animate-spin text-muted-foreground"
        aria-label="Loading the running services"
        data-testid="deploy-revision-services-loading"
      />
      <p v-else-if="otherGroups.length === 0" class="text-xs text-muted-foreground" data-testid="deploy-revision-none-to-move">
        No running service of this profile is on another revision.
      </p>
      <ul v-else class="flex flex-col gap-1">
        <li
          v-for="group in otherGroups"
          :key="`${group.inferenceServiceId}-${group.modelCatalogRevisionId}`"
          class="flex flex-wrap items-center gap-2 text-xs"
          :data-testid="`deploy-revision-service-${group.inferenceServiceId}`"
        >
          <span>
            <span class="font-mono">{{ serviceLabel(group) }}</span>, {{ group.replicaCount }}
            replica{{ group.replicaCount === 1 ? '' : 's' }} at revision
            <code class="font-mono" :title="group.modelCatalogRevisionId">{{ shortRevision(group.modelCatalogRevisionId) }}</code>
          </span>
          <Button
            variant="outline"
            size="xs"
            :disabled="busy || group.redeployUnavailableReason !== null"
            :title="group.redeployUnavailableReason ?? `Redeploy every replica at revision ${shortRevision(modelCatalogRevisionId)}`"
            :data-testid="`deploy-revision-move-${group.inferenceServiceId}`"
            @click="pending = group; moveError = null"
          >
            <Loader2 v-if="movingId === group.inferenceServiceId" class="h-3 w-3 animate-spin" />
            Move to this revision
          </Button>
          <InfoHint
            v-if="group.redeployUnavailableReason !== null"
            :text="group.redeployUnavailableReason"
            :data-testid="`deploy-revision-move-unavailable-${group.inferenceServiceId}`"
          />
        </li>
      </ul>
    </template>

    <Dialog :open="pending !== null" @update:open="(open: boolean) => { if (!open && !busy) pending = null }">
      <DialogContent v-if="pending !== null" class="max-w-md">
        <DialogHeader>
          <DialogTitle>Move {{ serviceLabel(pending) }} to revision {{ shortRevision(modelCatalogRevisionId) }}</DialogTitle>
          <DialogDescription data-testid="deploy-revision-move-scope">
            Each replica stops and starts again with the deploy profile as revision
            {{ shortRevision(modelCatalogRevisionId) }} holds it, on the same server, GPUs and env files.
            A replica serves nothing while its new one loads. The catalog itself stays at its revision.
          </DialogDescription>
        </DialogHeader>
        <p
          v-if="moveError !== null"
          data-testid="deploy-revision-move-error"
          class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
        >{{ moveError }}</p>
        <DialogFooter>
          <Button variant="outline" :disabled="busy" @click="pending = null">Cancel</Button>
          <Button :disabled="busy" data-testid="deploy-revision-move-confirm" @click="confirmMove">
            <Loader2 v-if="busy" class="h-4 w-4 animate-spin" />
            Move
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </section>
</template>

<script setup lang="ts">
/**
 * The deploy page's notice for a named revision (`?revision=`): which revision the form
 * deploys, whether it is the catalog's current one, and the running services of the
 * profile that could move to it.
 *
 * It reads the profile's revisions itself, with its own spinner, failure and retry: the
 * deploy form's reads neither wait for it nor fail with it.
 */
import { computed, ref, watch } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { useLiveStream } from '@/stores/liveStats'
import {
  deployedGroups,
  deployedGroupsKey,
  fetchDeployProfileRevisions,
  localDate,
  shortRevision,
  type DeployedGroup,
  type DeployProfileRevisionList,
} from '@/utils/deployProfileRevisions'
import { apiFailureOf, showFailureToast, type ApiFailure } from '@/utils/error'
import { redeployInferenceService } from '@/utils/inferenceServiceCommands'
import { shortUuid } from '@/utils/shortUuid'

const props = defineProps<{
  modelCatalogId: string
  deployProfilePath: string
  /** The catalog commit the page deploys the profile at. */
  modelCatalogRevisionId: string
}>()

const liveStats = useLiveStream('inference_service_inventory')

/** The profile's revisions; null until the control plane answered, and after a failure. */
const list = ref<DeployProfileRevisionList | null>(null)
const failure = ref<ApiFailure | null>(null)
let request = 0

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

/** The row of the named revision; null when the commit changed no file of the profile. */
const row = computed(
  () => list.value?.revisions.find((entry) => entry.model_catalog_revision_id === props.modelCatalogRevisionId) ?? null,
)
// Both of the control plane's answers name the current revision: the commit the
// catalog is at, and the row of the profile that commit runs.
const isCurrent = computed(
  () =>
    list.value?.current_revision_id === props.modelCatalogRevisionId
    || list.value?.catalog_current_model_catalog_revision_id === props.modelCatalogRevisionId,
)

/** The running services of the profile on another revision, by service and commit;
 * null until both the list and the live inventory answered. */
const otherGroups = computed<DeployedGroup[] | null>(() => {
  const snapshot = liveStats.inferenceServiceInventory
  const deployed = list.value?.deployed_revisions ?? null
  if (snapshot === null || deployed === null) return null
  return deployedGroups(snapshot, props.modelCatalogId, props.deployProfilePath, deployed).filter(
    (group) =>
      group.rowAnswered
      && group.modelCatalogRevisionId !== props.modelCatalogRevisionId
      && group.shownOnRevisionId !== props.modelCatalogRevisionId,
  )
})

/** The pairs of service and commit the profile runs, whatever the list says. */
const inventoryPairs = computed<string | null>(() => {
  const snapshot = liveStats.inferenceServiceInventory
  if (snapshot === null) return null
  return deployedGroupsKey(deployedGroups(snapshot, props.modelCatalogId, props.deployProfilePath, []))
})

function serviceLabel(group: DeployedGroup): string {
  return group.routingModelId ?? `Service ${shortUuid(group.inferenceServiceId)}`
}

const pending = ref<DeployedGroup | null>(null)
const busy = ref(false)
const movingId = ref<string | null>(null)
const moveError = ref<string | null>(null)

async function confirmMove(): Promise<void> {
  const group = pending.value
  if (group === null) return
  const name = serviceLabel(group)
  busy.value = true
  movingId.value = group.inferenceServiceId
  moveError.value = null
  try {
    const result = await redeployInferenceService(group.inferenceServiceId, props.modelCatalogRevisionId)
    toast.success(`Moving ${name} to revision ${shortRevision(props.modelCatalogRevisionId)}`, {
      description: result.warnings.length > 0
        ? result.warnings.map((warning) => warning.headline).join(' ')
        : undefined,
    })
    pending.value = null
    void load()
  } catch (error: unknown) {
    moveError.value = showFailureToast(`${name} could not be moved`, error, 'The control plane did not accept the redeploy request')
  } finally {
    busy.value = false
    movingId.value = null
  }
}

watch(
  [() => props.modelCatalogId, () => props.deployProfilePath],
  () => {
    list.value = null
    void load()
  },
  { immediate: true },
)

// A deploy, an undeploy or a move changed what runs: which row each commit belongs to
// is the control plane's answer, so it is asked again. The inventory's first answer is
// no change.
watch(inventoryPairs, (now, before) => {
  if (before !== null && now !== before) void load()
})
</script>
