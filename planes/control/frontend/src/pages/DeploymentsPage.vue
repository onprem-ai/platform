<template>
  <div class="space-y-6">
    <div class="flex items-center gap-2">
      <Rocket class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Deployments</h1>
      <InfoHint :text="DEPLOYMENTS_INFO" data-testid="deployments-info" />
      <!-- The actions on the replicas ticked below, of one deployment or several. Always
           drawn; disabled with the reason while none is ticked. -->
      <span class="ml-auto inline-flex items-center gap-1.5">
        <InfoHint
          v-if="selectedReplicas.length === 0"
          text="Tick one or more replicas in the list to restart, retry or undeploy them together."
          data-testid="deployments-selection-unavailable"
        />
        <DeploymentReplicaActions
          :replicas="selectedReplicas"
          name="selected"
          :busy="busy"
          @act="(kind) => act(kind, selectedReplicas)"
        >
          <Button
            variant="outline"
            size="sm"
            :disabled="busy || selectedReplicas.length === 0"
            data-testid="deployments-selection-actions"
          >
            Selected replicas ({{ selectedReplicas.length }})
            <ChevronDown class="h-4 w-4" />
          </Button>
        </DeploymentReplicaActions>
      </span>
    </div>

    <!-- A table on the page by itself: the card look (style.css `.surface`). -->
    <div class="surface overflow-x-auto">
      <table class="w-full text-sm" data-testid="deployments-table">
        <thead>
          <tr class="border-b text-left text-xs text-muted-foreground">
            <th class="p-3 font-medium">Model</th>
            <th class="p-3 font-medium">Deploy profile</th>
            <th class="p-3 font-medium">Availability</th>
            <th class="p-3 font-medium">Replicas</th>
            <th class="p-3 font-medium">Deployed</th>
            <th class="p-3 font-medium"><span class="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          <!-- The control plane refused the channel: its reason, never a spinner forever. -->
          <tr v-if="refusal !== null">
            <td colspan="6" class="p-3 text-destructive select-text" data-testid="deployments-refused">{{ refusal }}</td>
          </tr>
          <tr v-else-if="deployments === null">
            <td colspan="6" class="p-3">
              <Loader2 class="mx-auto h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
            </td>
          </tr>
          <tr v-else-if="deployments.length === 0">
            <td colspan="6" class="p-3 text-center text-muted-foreground" data-testid="deployments-empty">
              Nothing is deployed yet.
              <RouterLink :to="{ name: RouteNames.Models }" class="underline underline-offset-2">Deploy a model from the catalog</RouterLink>.
            </td>
          </tr>
          <template v-for="deployment in deployments ?? []" v-else :key="deployment.inferenceServiceId">
            <!-- The deployment. -->
            <tr class="border-t first:border-t-0" :data-testid="`deployment-${deployment.inferenceServiceId}`">
              <td class="p-3 align-top">
                <span v-if="deployment.routingModelId !== null" class="font-mono font-medium">{{ deployment.routingModelId }}</span>
                <span v-else class="text-muted-foreground" title="This service has no model name; clients reach it by its id">
                  Service <ShortUuid :uuid="deployment.inferenceServiceId" />
                </span>
              </td>
              <td class="p-3 align-top">
                <span class="inline-flex flex-wrap items-center gap-1.5">
                  <DeployProfileMention
                    class="text-xs"
                    :model-catalog-id="deployment.modelCatalogId"
                    :deploy-profile-path="deployment.deployProfilePath"
                  />
                  <!-- Marked when the profile was edited at deploy (approved as a badge
                       shown only then); the files are one click away. -->
                  <span
                    v-if="deployment.deployProfileEdited"
                    class="rounded-full border border-amber-600/60 px-1.5 py-0.5 text-[10px] font-medium text-amber-800 dark:text-amber-300"
                    title="The deploy profile was edited at deploy: this model runs its own copy, not the catalog's"
                    :data-testid="`deployment-profile-edited-${deployment.inferenceServiceId}`"
                  >Edited</span>
                  <Button
                    variant="ghost"
                    size="icon"
                    class="h-6 w-6"
                    title="Show the deploy profile this model runs"
                    aria-label="Show the deploy profile this model runs"
                    :data-testid="`deployment-show-profile-${deployment.inferenceServiceId}`"
                    @click="profileDialogDeployment = deployment"
                  >
                    <FileText class="h-4 w-4" />
                  </Button>
                </span>
                <!-- The catalog revision the replicas were deployed at: each distinct
                     one, opening the profile's Revisions tab. Always drawn. -->
                <span
                  class="mt-0.5 flex flex-wrap items-center gap-x-1.5 text-xs text-muted-foreground"
                  :data-testid="`deployment-revision-${deployment.inferenceServiceId}`"
                >
                  <span>Revision</span>
                  <template v-if="deployment.modelCatalogId !== null">
                    <RouterLink
                      v-for="revisionId in deployment.modelCatalogRevisionIds"
                      :key="revisionId"
                      :to="deployProfileRevisionsRoute(deployment.modelCatalogId, deployment.deployProfilePath)"
                      class="font-mono underline underline-offset-2"
                      :title="`Deployed at catalog revision ${revisionId}: open the deploy profile's revisions`"
                    >{{ shortRevision(revisionId) }}</RouterLink>
                  </template>
                  <span
                    v-if="deployment.modelCatalogId === null"
                    title="The deploy profile was sent with the deploy: this model runs its own copy, and no catalog holds it"
                  >N/A (in no catalog)</span>
                  <span
                    v-else-if="deployment.modelCatalogRevisionIds.length === 0"
                    title="This model was deployed before revisions were recorded"
                  >N/A</span>
                </span>
              </td>
              <td class="p-3 align-top">
                <span v-if="deployment.availability !== null" class="inline-flex items-center gap-1.5 whitespace-nowrap">
                  <span class="h-2 w-2 shrink-0 rounded-full" :class="describeAvailability(deployment.availability.availability).dotClass" />
                  {{ describeAvailability(deployment.availability.availability).label }}
                  <InfoHint
                    v-if="deployment.availability.availability_reason !== null"
                    tone="info"
                    :title="`Model ${deployment.routingModelId}: ${describeAvailability(deployment.availability.availability).label}`"
                    :text="deployment.availability.availability_reason"
                    :data-testid="`deployment-availability-reason-${deployment.inferenceServiceId}`"
                  />
                </span>
                <!-- A service without a model name has no model availability; its
                     replicas below say how each one stands. -->
                <span v-else class="text-muted-foreground" title="A service without a model name has no availability of its own">N/A</span>
              </td>
              <td class="p-3 align-top whitespace-nowrap tabular-nums">
                {{ deployment.servingReplicaCount }} of {{ deployment.replicas.length }} serving
              </td>
              <td class="p-3 align-top whitespace-nowrap text-muted-foreground" :title="new Date(deployment.deployedAt).toLocaleString()">
                {{ formatDistanceToNowStrict(new Date(deployment.deployedAt), { addSuffix: true }) }}
              </td>
              <td class="p-3 align-top text-right">
                <!-- Always drawn; disabled with the reason once every replica is being removed. -->
                <span class="inline-flex items-center gap-1.5">
                  <!-- Opens the Deploy page on this service, to add replicas to it. The
                       page reads the profile from its catalog, so without one it is
                       disabled, with the reason beside it. -->
                  <Button
                    v-if="deployment.modelCatalogId === null"
                    variant="ghost"
                    size="icon"
                    class="h-6 w-6"
                    disabled
                    :title="ADD_REPLICAS_NO_CATALOG_REASON"
                    :aria-label="ADD_REPLICAS_NO_CATALOG_REASON"
                    :data-testid="`deployment-add-replicas-${deployment.inferenceServiceId}`"
                  >
                    <Plus class="h-4 w-4" />
                  </Button>
                  <InfoHint
                    v-if="deployment.modelCatalogId === null"
                    :text="ADD_REPLICAS_NO_CATALOG_REASON"
                    :data-testid="`deployment-add-replicas-unavailable-${deployment.inferenceServiceId}`"
                  />
                  <Button
                    v-else
                    as-child
                    variant="ghost"
                    size="icon"
                    class="h-6 w-6"
                    title="Add replicas"
                    :data-testid="`deployment-add-replicas-${deployment.inferenceServiceId}`"
                  >
                    <RouterLink :to="deployPageLinkFor(deployment)" aria-label="Add replicas">
                      <Plus class="h-4 w-4" />
                    </RouterLink>
                  </Button>
                  <!-- Runs the profile's current content; marked when it changed. -->
                  <Button
                    variant="ghost"
                    size="icon"
                    class="h-6 w-6"
                    :class="deployment.deployProfileChangedSinceDeploy ? 'text-amber-600 dark:text-amber-400' : ''"
                    :title="redeployTitle(deployment)"
                    :aria-label="redeployTitle(deployment)"
                    :disabled="busy || isBeingRemoved(deployment) || deployment.redeployUnavailableReason !== null"
                    :data-testid="`deployment-redeploy-${deployment.inferenceServiceId}`"
                    @click="pendingRedeploy = deployment; redeployError = null"
                  >
                    <Loader2 v-if="redeployingId === deployment.inferenceServiceId" class="h-4 w-4 animate-spin" />
                    <RefreshCw v-else class="h-4 w-4" />
                  </Button>
                  <InfoHint
                    v-if="deployment.redeployUnavailableReason !== null"
                    :text="deployment.redeployUnavailableReason"
                    :data-testid="`deployment-redeploy-unavailable-${deployment.inferenceServiceId}`"
                  />
                  <InfoHint
                    v-if="isBeingRemoved(deployment)"
                    :text="DEPLOYMENT_BEING_REMOVED_REASON"
                    :data-testid="`deployment-undeploy-unavailable-${deployment.inferenceServiceId}`"
                  />
                  <Button
                    variant="ghost"
                    size="icon"
                    class="h-6 w-6"
                    title="Undeploy every replica"
                    aria-label="Undeploy every replica"
                    :disabled="busy || isBeingRemoved(deployment)"
                    :data-testid="`deployment-undeploy-${deployment.inferenceServiceId}`"
                    @click="ask({ kind: 'undeploy-deployment', deployment })"
                  >
                    <Trash2 class="h-4 w-4" />
                  </Button>
                </span>
              </td>
            </tr>
            <!-- Its replicas: where each runs, on which GPUs, and how far it is. -->
            <tr
              v-for="replica in deployment.replicas"
              :key="replica.inferenceServiceReplicaId"
              :data-testid="`deployment-replica-${replica.inferenceServiceReplicaId}`"
            >
              <td colspan="6" class="px-3 pb-2 pt-0">
                <div class="ml-4 flex flex-wrap items-center gap-x-6 gap-y-1 rounded-md bg-muted/40 px-3 py-2 text-xs">
                  <span class="inline-flex items-center gap-1.5">
                    <input
                      type="checkbox"
                      class="h-4 w-4 shrink-0 accent-primary"
                      :checked="selectedReplicaIds.includes(replica.inferenceServiceReplicaId) && replica.removalRequestedAt === null"
                      :disabled="busy || replica.removalRequestedAt !== null"
                      :aria-label="`Select the replica of ${deploymentName(deployment)} on ${replica.inferenceNodeDisplayName}, ${replica.inferenceServiceReplicaId}`"
                      :data-testid="`deployment-replica-select-${replica.inferenceServiceReplicaId}`"
                      @change="select(replica, ($event.target as HTMLInputElement).checked)"
                    />
                    <span class="text-muted-foreground">Replica</span>
                    <ShortUuid :uuid="replica.inferenceServiceReplicaId" />
                  </span>
                  <span class="inline-flex items-center gap-1.5">
                    <span class="text-muted-foreground">Server</span>
                    <RouterLink :to="serverPageLinkFor(replica.inferenceNodeDisplayName)" class="underline underline-offset-2">{{ replica.inferenceNodeDisplayName }}</RouterLink>
                  </span>
                  <span class="inline-flex flex-wrap items-center gap-1.5">
                    <span class="text-muted-foreground">GPUs</span>
                    <span v-if="replica.gpus.length === 0" title="This replica holds no GPU">N/A</span>
                    <span
                      v-for="gpu in replica.gpus"
                      :key="gpu.gpuUuid"
                      class="inline-flex items-center gap-1"
                    >
                      <ShortUuid :uuid="gpu.gpuUuid" />
                      <span class="text-muted-foreground">({{ formatMemorySize(gpu.vramAllocatedBytes) }})</span>
                    </span>
                  </span>
                  <span class="inline-flex items-center gap-1.5">
                    <Loader2 v-if="describeDeployStage(replica.deployStage).inProgress" class="h-3 w-3 animate-spin text-primary" />
                    <span v-else class="h-2 w-2 shrink-0 rounded-full" :class="describeDeployStage(replica.deployStage).dotClass" />
                    {{ describeDeployStage(replica.deployStage).label }}
                    <InfoHint
                      v-if="replica.deployStageReason !== null"
                      :title="`Replica on ${replica.inferenceNodeDisplayName}: ${describeDeployStage(replica.deployStage).label}`"
                      :text="replica.deployStageReason"
                      :data-testid="`deployment-replica-reason-${replica.inferenceServiceReplicaId}`"
                    />
                  </span>
                  <DeploymentReplicaActions
                    :replicas="[replica]"
                    :name="replica.inferenceServiceReplicaId"
                    :busy="busy"
                    @act="(kind) => act(kind, [replica])"
                  >
                    <Button
                      variant="ghost"
                      size="icon"
                      class="ml-auto h-6 w-6"
                      title="Actions for this replica"
                      aria-label="Actions for this replica"
                      :data-testid="`deployment-replica-actions-${replica.inferenceServiceReplicaId}`"
                    >
                      <MoreHorizontal class="h-4 w-4" />
                    </Button>
                  </DeploymentReplicaActions>
                </div>
              </td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>

    <Dialog :open="pendingAction !== null" @update:open="(open: boolean) => { if (!open) closeDialog() }">
      <DialogContent v-if="pendingAction !== null" class="max-w-md">
        <DialogHeader>
          <DialogTitle>{{ pendingActionTitle }}</DialogTitle>
          <DialogDescription
            v-for="scope in pendingActionScope"
            :key="scope"
            data-testid="action-dialog-scope"
          >{{ scope }}</DialogDescription>
          <DialogDescription v-if="pendingAction.kind === 'restart'">
            A replica that restarts loads its weights into GPU memory again and answers no request until then.
          </DialogDescription>
          <DialogDescription v-else>Its GPUs are freed. Downloaded model weights stay on the server.</DialogDescription>
        </DialogHeader>
        <!-- The control plane's refusal, whole and selectable; the dialog stays open behind it. -->
        <p
          v-if="dialogErrorMessage !== null"
          data-testid="action-dialog-error"
          class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
        >{{ dialogErrorMessage }}</p>
        <DialogFooter>
          <Button variant="outline" :disabled="busy" @click="closeDialog">Cancel</Button>
          <Button
            :variant="pendingAction.kind === 'restart' ? 'default' : 'destructive'"
            :disabled="busy"
            data-testid="action-dialog-confirm"
            @click="confirmAction"
          >
            <Loader2 v-if="busy" class="h-4 w-4 animate-spin" />
            {{ pendingAction.kind === 'restart' ? 'Restart' : 'Undeploy' }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <RunningDeployProfileDialog
      v-if="profileDialogDeployment !== null"
      :open="profileDialogDeployment !== null"
      :inference-service-id="profileDialogDeployment.inferenceServiceId"
      :title="deploymentName(profileDialogDeployment)"
      @update:open="(open: boolean) => { if (!open) profileDialogDeployment = null }"
    />
    <Dialog :open="pendingRedeploy !== null" @update:open="(open: boolean) => { if (!open && !busy) pendingRedeploy = null }">
      <DialogContent v-if="pendingRedeploy !== null" class="max-w-md">
        <DialogHeader>
          <DialogTitle>Redeploy {{ deploymentName(pendingRedeploy) }}</DialogTitle>
          <DialogDescription data-testid="redeploy-dialog-scope">
            Each replica stops and starts again with the deploy profile as its catalog holds
            it now, on the same server, GPUs and env files.
            {{ pendingRedeploy.deployProfileChangedSinceDeploy ? 'The profile changed since this was deployed.' : 'The profile is unchanged since the deploy.' }}
          </DialogDescription>
        </DialogHeader>
        <p
          v-if="redeployError !== null"
          data-testid="redeploy-dialog-error"
          class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
        >{{ redeployError }}</p>
        <DialogFooter>
          <Button variant="outline" :disabled="busy" @click="pendingRedeploy = null">Cancel</Button>
          <Button :disabled="busy" data-testid="redeploy-dialog-confirm" @click="confirmRedeploy">
            <Loader2 v-if="busy" class="h-4 w-4 animate-spin" />
            Redeploy
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
/**
 * Deployments: every inference service the operator deployed, with its replicas, the
 * server and GPUs each runs on, and how far each is. Read from the live
 * `inference_service_inventory` channel the APIs and Servers pages already use; the
 * control plane decides every state and its reason, and this page draws them.
 *
 * A reason is shown only behind the icon of a row that has one: the conditional icon
 * the human directing the UI asked for (2026-10-26).
 *
 * Undeploy on a deployment's own row removes all of it (`undeploy`). Restart, Retry and
 * Undeploy on a replica's row, and on the replicas ticked in the list, name exactly those
 * replicas (`replicas/restart`, `replicas/retry`, `replicas/undeploy`); every other one is
 * left as it is.
 */
import { computed, ref } from 'vue'
import { RouterLink, type RouteLocationRaw } from 'vue-router'
import { formatDistanceToNowStrict } from 'date-fns'
import { toast } from 'vue-sonner'
import { ChevronDown, FileText, Loader2, MoreHorizontal, Plus, RefreshCw, Rocket, Trash2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import InfoHint from '@/components/InfoHint.vue'
import DeploymentReplicaActions, { type ReplicaActionKind } from '@/components/DeploymentReplicaActions.vue'
import DeployProfileMention from '@/components/DeployProfileMention.vue'
import RunningDeployProfileDialog from '@/components/RunningDeployProfileDialog.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import { RouteNames } from '@/router/route-names'
import { serverPageLinkFor } from '@/utils/inferenceNodeStatus'
import { useLiveStream } from '@/stores/liveStats'
import { deployProfileRevisionsRoute } from '@/router/deploy-profile-routes'
import { shortRevision } from '@/utils/deployProfileRevisions'
import {
  deploymentName, deploymentsOf, describeReplicaAction, type Deployment, type DeploymentReplica,
} from '@/utils/deployments'
import {
  redeployInferenceService,
  restartInferenceServiceReplicas,
  retryInferenceServiceReplicas,
  undeployInferenceService,
  undeployInferenceServiceReplicas,
} from '@/utils/inferenceServiceCommands'
import { showFailureToast } from '@/utils/error'
import { describeAvailability, describeDeployStage } from '@/utils/deployStages'
import { formatMemorySize } from '@/utils/formatSize'

/** What the page lists, behind the info icon beside the title. */
const DEPLOYMENTS_INFO =
  'Every model you deployed, with each replica: the server and GPUs it runs on, and how '
  + 'far it is. A replica is one running copy of the model on one server. Add replicas '
  + 'to a deployment with +, which opens the Deploy page on it. Undeploy a whole '
  + 'deployment with the bin on its row. Restart, retry or undeploy one replica from the '
  + 'menu on its row, or tick several and use Selected replicas.'

/** Why Undeploy is disabled on a deployment whose every replica is on its way out. */
const DEPLOYMENT_BEING_REMOVED_REASON =
  'This deployment was undeployed and its servers are stopping its replicas. It leaves this '
  + 'list when the stops are done.'

const liveStats = useLiveStream('inference_service_inventory')

const refusal = computed(() => liveStats.subscriptionRefusals.inference_service_inventory ?? null)

/** null until the control plane's first snapshot: loading, never "nothing deployed". */
const deployments = computed(() => {
  const snapshot = liveStats.inferenceServiceInventory
  return snapshot === null ? null : deploymentsOf(snapshot)
})

function isBeingRemoved(deployment: Deployment): boolean {
  return deployment.replicas.every((replica) => replica.removalRequestedAt !== null)
}

const ADD_REPLICAS_NO_CATALOG_REASON =
  'Adding replicas is not available here: this model runs a deploy profile that is in no catalog. '
  + 'Save the profile into a catalog first, or add them over the API (POST /api/v1/inference-services/set-replicas).'

/** The Deploy page for this deployment's profile, with this service preselected. */
function deployPageLinkFor(deployment: Deployment): RouteLocationRaw {
  return {
    name: RouteNames.Deploy,
    query: {
      catalog: deployment.modelCatalogId,
      profile: deployment.deployProfilePath,
      service: deployment.inferenceServiceId,
    },
  }
}

/** The replicas ticked in the list, by id. One that is being removed or has left the list
 * is no longer selected, whatever this still holds. */
const selectedReplicaIds = ref<string[]>([])
const selectedReplicas = computed(() =>
  (deployments.value ?? [])
    .flatMap((deployment) => deployment.replicas)
    .filter((replica) => replica.removalRequestedAt === null
      && selectedReplicaIds.value.includes(replica.inferenceServiceReplicaId)))

function select(replica: DeploymentReplica, selected: boolean): void {
  const others = selectedReplicaIds.value.filter((id) => id !== replica.inferenceServiceReplicaId)
  selectedReplicaIds.value = selected ? [...others, replica.inferenceServiceReplicaId] : others
}

/** The action waiting for the operator's confirmation: on a whole deployment, or on the
 * replicas it names. */
type PendingAction =
  | { kind: 'undeploy-deployment'; deployment: Deployment }
  | { kind: 'undeploy' | 'restart'; replicaIds: string[] }
const pendingAction = ref<PendingAction | null>(null)
const busy = ref(false)
const dialogErrorMessage = ref<string | null>(null)

function countOfReplicas(count: number): string {
  return count === 1 ? 'one replica' : `${count} replicas`
}

const pendingActionTitle = computed(() => {
  const pending = pendingAction.value
  if (pending === null) return ''
  if (pending.kind === 'undeploy-deployment') return `Undeploy ${deploymentName(pending.deployment)}`
  return `${pending.kind === 'restart' ? 'Restart' : 'Undeploy'} ${countOfReplicas(pending.replicaIds.length)}`
})

/** What the confirmation does, one entry per deployment it touches. */
const pendingActionScope = computed(() => {
  const pending = pendingAction.value
  if (pending === null) return []
  if (pending.kind === 'undeploy-deployment') {
    return [`Every replica of this deployment (${pending.deployment.replicas.length}) is stopped and removed. `
      + 'Clients can no longer reach the model through it.']
  }
  return describeReplicaAction(pending.kind, deployments.value ?? [], pending.replicaIds)
})

const redeployingId = ref<string | null>(null)
const pendingRedeploy = ref<Deployment | null>(null)
/** The deployment whose deploy profile the dialog shows; null when it is closed. */
const profileDialogDeployment = ref<Deployment | null>(null)
const redeployError = ref<string | null>(null)

/** What Redeploy does for this deployment, or why it cannot. */
function redeployTitle(deployment: Deployment): string {
  if (deployment.redeployUnavailableReason !== null) {
    return deployment.redeployUnavailableReason
  }
  return deployment.deployProfileChangedSinceDeploy
    ? 'The deploy profile changed since this was deployed: redeploy every replica with the new content'
    : 'Redeploy every replica with the deploy profile as its catalog holds it (unchanged since the deploy)'
}

async function confirmRedeploy(): Promise<void> {
  const deployment = pendingRedeploy.value
  if (deployment === null) return
  const name = deploymentName(deployment)
  busy.value = true
  redeployingId.value = deployment.inferenceServiceId
  redeployError.value = null
  try {
    const result = await redeployInferenceService(deployment.inferenceServiceId)
    toast.success(`Redeploying ${name}`, {
      description: result.warnings.length > 0 ? result.warnings.join(' ') : undefined,
    })
    pendingRedeploy.value = null
  } catch (error: unknown) {
    redeployError.value = showFailureToast(`Redeploy failed for ${name}`, error, 'The control plane did not accept the redeploy request')
  } finally {
    busy.value = false
    redeployingId.value = null
  }
}

function ask(action: PendingAction): void {
  pendingAction.value = action
  dialogErrorMessage.value = null
}

function closeDialog(): void {
  if (busy.value) return
  pendingAction.value = null
  dialogErrorMessage.value = null
}

/** Restart and Undeploy stop something, so they ask first; Retry only starts what failed. */
async function act(kind: ReplicaActionKind, replicas: DeploymentReplica[]): Promise<void> {
  const replicaIds = replicas.map((replica) => replica.inferenceServiceReplicaId)
  if (kind !== 'retry') {
    ask({ kind, replicaIds })
    return
  }
  busy.value = true
  try {
    await retryInferenceServiceReplicas(replicaIds)
    deselect(replicaIds)
    toast.success(`Retrying ${countOfReplicas(replicaIds.length)}`)
  } catch (error: unknown) {
    showFailureToast('Retry failed', error, 'The control plane did not accept the retry request')
  } finally {
    busy.value = false
  }
}

function deselect(replicaIds: string[]): void {
  selectedReplicaIds.value = selectedReplicaIds.value.filter((id) => !replicaIds.includes(id))
}

async function confirmAction(): Promise<void> {
  const pending = pendingAction.value
  if (pending === null) return
  const restarting = pending.kind === 'restart'
  busy.value = true
  dialogErrorMessage.value = null
  try {
    if (pending.kind === 'undeploy-deployment') {
      await undeployInferenceService(pending.deployment.inferenceServiceId)
      toast.success(`Undeploying ${deploymentName(pending.deployment)}`, {
        description: 'The downloaded model weights stay on the server.',
      })
    } else {
      if (restarting) await restartInferenceServiceReplicas(pending.replicaIds)
      else await undeployInferenceServiceReplicas(pending.replicaIds)
      deselect(pending.replicaIds)
      toast.success(`${restarting ? 'Restarting' : 'Undeploying'} ${countOfReplicas(pending.replicaIds.length)}`)
    }
    pendingAction.value = null
  } catch (error: unknown) {
    dialogErrorMessage.value = showFailureToast(
      restarting ? 'Restart failed' : 'Undeploy failed',
      error,
      `The control plane did not accept the ${restarting ? 'restart' : 'undeploy'} request`,
    )
  } finally {
    busy.value = false
  }
}
</script>
