<template>
  <div class="flex flex-col gap-4" data-testid="deploy-page">
    <header class="flex items-start gap-3">
      <ModelLogoTile :logo-url="placement?.deploy_profile_display_logo_url ?? null" :alt="profileName" size="lg" />
      <div class="min-w-0">
        <!-- The subtitle follows the name on the title's line, lighter; drawn empty until
             the control plane answers or when the profile has none. -->
        <h1 class="text-xl leading-tight">
          <span class="font-semibold" data-testid="deploy-page-title">{{ profileName }}</span>
          {{ ' ' }}<span class="text-sm text-muted-foreground" data-testid="deploy-page-subtitle">{{ placement?.deploy_profile_display_subtitle ?? '' }}</span>
        </h1>
        <p class="text-xs text-muted-foreground font-mono" data-testid="deploy-page-profile">
          {{ modelCatalogId ?? 'N/A' }} / {{ deployProfilePath ?? 'N/A' }}
        </p>
      </div>
    </header>

    <!-- A deploy of a named revision (`?revision=`): which one, and the running
         services that could move to it. A container of its own: it reads the
         profile's revisions itself, beside the form's reads. -->
    <DeployRevisionNotice
      v-if="modelCatalogId !== null && deployProfilePath !== null && revision !== null"
      :model-catalog-id="modelCatalogId"
      :deploy-profile-path="deployProfilePath"
      :model-catalog-revision-id="revision"
    />

    <!-- Said once for the whole profile: wherever its replicas land. What the deploy
         profile checker found is information here, never a reason the deploy waits. -->
    <ul
      v-if="placement !== null && placement.profile_warnings.length > 0"
      data-testid="deploy-page-profile-warnings"
      class="flex flex-col gap-1 rounded-md border border-amber-500/50 bg-amber-500/10 p-2 text-xs"
    >
      <li v-for="warning in placement.profile_warnings" :key="warning.message" class="flex items-start">
        <ReasonHeadline :headline="warning.headline" :message="warning.message" :code="warning.code" />
      </li>
    </ul>

    <ApiFailureMessage
      v-if="loadError !== null"
      :failure="loadError"
      data-testid="deploy-page-load-error"
      class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
    />

    <!-- What one replica needs, as the control plane read it from the deploy profile. -->
    <div class="mt-4 flex flex-wrap items-center gap-2 text-xs text-muted-foreground" data-testid="deploy-page-requirements">
      <span class="text-sm font-medium text-foreground">Requirements:</span>
      <span class="rounded-full bg-muted px-2 py-0.5">
        {{ placement === null ? '...' : placement.gpu_count_per_replica }} GPU{{ placement?.gpu_count_per_replica === 1 ? '' : 's' }} per replica
      </span>
      <span class="rounded-full bg-muted px-2 py-0.5">
        {{ placement === null ? '...' : formatMemorySize(placement.vram_allocated_bytes_per_gpu) }} allocated per GPU
      </span>
      <!-- What one replica books of its node's RAM: the profile's hardware.memory.host_bytes. -->
      <span class="inline-flex items-center gap-1 rounded-full bg-muted px-2 py-0.5" data-testid="deploy-page-host-ram-requirement">
        <Loader2 v-if="placement === null" class="h-3 w-3 animate-spin" aria-label="Waiting for the control plane" />
        <template v-else>{{ hostRamRequirementLabel }}</template>
      </span>
      <!-- The profile the new service runs: the catalog's, or its own edited copy. The
           edit applies to a new service only: a running one runs its own copy already. -->
      <span class="rounded-full bg-muted px-2 py-0.5" data-testid="deploy-page-profile-edit-state">
        {{ profileEditState }}
      </span>
      <Button
        variant="ghost"
        size="xs"
        class="h-6"
        :disabled="profileEditUnavailableReason !== null"
        :title="profileEditUnavailableReason ?? 'Change the GPU memory or the files of the deploy profile for this deploy'"
        data-testid="deploy-page-edit-profile"
        @click="profileEditDialogOpen = true"
      >
        <Pencil class="h-3 w-3" />
        Edit
      </Button>
      <InfoHint
        v-if="profileEditUnavailableReason !== null && targetInferenceServiceId !== null"
        :text="profileEditUnavailableReason"
        data-testid="deploy-page-edit-profile-unavailable"
      />
    </div>

    <!-- Where the list goes: one choice -- a new inference service, or one of this
         model's running services, which the control plane lists. Always drawn; with
         none running, a disabled option says so. -->
    <section class="mb-4 flex items-center gap-2" data-testid="deploy-target">
      <label for="deploy-target-service" class="shrink-0 text-sm font-medium">Inference service:</label>
      <select
        id="deploy-target-service"
        class="h-8 w-full min-w-0 max-w-xl rounded-md border border-input bg-background px-2 text-xs"
        data-testid="deploy-target-service"
        :value="targetInferenceServiceId ?? NEW_SERVICE_OPTION"
        :disabled="busy"
        @change="chooseTarget(($event.target as HTMLSelectElement).value)"
      >
        <option :value="NEW_SERVICE_OPTION" data-testid="deploy-target-new">New service</option>
        <option
          v-for="service in existingServices"
          :key="service.inference_service_id"
          :value="service.inference_service_id"
        >{{ serviceLabel(service) }}</option>
        <option
          v-if="existingServices.length === 0"
          disabled
          value="no-running-service"
          data-testid="deploy-target-none-running"
        >{{ placement === null ? 'Loading the running services...' : 'No running service with this profile' }}</option>
      </select>
    </section>

    <!-- Two lists side by side: every inference node's GPUs on the left, ticked and
         moved across as replicas; the Replicas list on the right, every replica this
         deploy creates. On a narrow screen they stack, the arrow pointing down. -->
    <div class="grid grid-cols-1 gap-4 lg:grid-cols-[minmax(0,1fr)_12rem_minmax(0,1fr)]">
      <section class="flex min-w-0 flex-col gap-2" data-testid="gpu-list">
        <div class="flex flex-wrap items-center gap-2">
          <h2 class="text-lg font-semibold">Available GPUs</h2>
          <div class="flex-1" />
          <!-- What the list shows: both off by default, so it opens on every GPU of
               the connected nodes. -->
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <Button
                variant="ghost"
                size="icon-sm"
                class="size-7"
                title="Show options"
                aria-label="Show options"
                data-testid="gpu-list-menu"
              >
                <MoreHorizontal class="h-4 w-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[200px]">
              <DropdownMenuLabel class="text-xs font-normal text-muted-foreground">Show</DropdownMenuLabel>
              <DropdownMenuCheckboxItem
                class="text-xs"
                data-testid="gpu-list-compatible-only"
                :model-value="compatibleOnly"
                @update:model-value="compatibleOnly = $event === true"
              >
                Compatible GPUs only
              </DropdownMenuCheckboxItem>
              <DropdownMenuCheckboxItem
                class="text-xs"
                data-testid="gpu-list-show-disconnected"
                :model-value="showDisconnected"
                @update:model-value="showDisconnected = $event === true"
              >
                Disconnected nodes
              </DropdownMenuCheckboxItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
        <p
          v-if="shownPlacementNodes.length === 0"
          class="rounded-md border border-dashed p-3 text-xs text-muted-foreground"
          data-testid="gpu-list-empty"
        >{{ gpuListEmptyMessage }}</p>
        <!-- A disconnected node: its name and nothing else, since what it reported
             last cannot take a replica now. -->
        <template v-for="node in shownPlacementNodes" :key="node.inference_node_id">
        <div
          v-if="!node.connected"
          class="flex items-center gap-2 rounded-md border border-dashed p-3 text-xs"
          :data-testid="`gpu-list-node-${node.inference_node_id}`"
        >
          <span class="font-medium">Server {{ node.display_name }}</span>
          <span class="text-muted-foreground" :data-testid="`gpu-list-node-disconnected-${node.inference_node_id}`">disconnected</span>
        </div>
        <div
          v-else
          class="flex flex-col gap-2 rounded-md border p-3 text-xs"
          :data-testid="`gpu-list-node-${node.inference_node_id}`"
        >
          <div class="flex flex-wrap items-center gap-2">
            <span class="font-medium">Server {{ node.display_name }}</span>
            <span class="text-muted-foreground">
              {{ node.replicas_that_fit }} more replica{{ node.replicas_that_fit === 1 ? '' : 's' }} fit
            </span>
          </div>
          <!-- A node in maintenance takes a replica, which starts when maintenance
               ends: the control plane's note, beside the GPUs. -->
          <p
            v-if="node.maintenance_note !== null"
            class="flex items-start gap-1 text-muted-foreground"
            :data-testid="`maintenance-node-${node.inference_node_id}`"
          >
            <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
            <span class="min-w-0 select-text">{{ node.maintenance_note }}</span>
          </p>
          <!-- A node that cannot take replicas stays listed with every reason. -->
          <ul
            v-if="node.unusable_reasons.length > 0"
            class="flex flex-col gap-0.5"
            :data-testid="`unusable-node-${node.inference_node_id}`"
          >
            <li
              v-for="reason in node.unusable_reasons"
              :key="reason"
              class="flex items-start gap-1 text-muted-foreground"
            >
              <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
              <span class="min-w-0 select-text">{{ reason }}</span>
            </li>
          </ul>
          <GpuChooser
            :node="node"
            :selected-gpu-uuids="selectedGpuUuidsOf(node.inference_node_id)"
            :own-replica-number="null"
            :disabled="busy"
            :suitable-only="compatibleOnly"
            :container-memory-limit-bytes="placement?.profile_largest_container_memory_limit_bytes ?? null"
            :test-id="`gpu-list-${node.inference_node_id}`"
            @update:selected-gpu-uuids="(gpuUuids) => selectGpus(node.inference_node_id, gpuUuids)"
          />
        </div>
        </template>
      </section>

      <!-- Between the lists, one round button: with no GPU ticked, + lets the control
           plane place a number of replicas (Add replica); with GPUs ticked, the arrow
           moves them across as replicas. -->
      <div class="flex flex-row items-center justify-center gap-2 lg:flex-col lg:pt-10" data-testid="move-to-deploy">
        <!-- The direction GPUs travel, from the left list to the right one (down when
             the lists stack). Decoration only; the button is the control. -->
        <ArrowRight
          class="hidden size-14 text-muted-foreground/60 lg:block"
          :stroke-width="3"
          aria-hidden="true"
          data-testid="move-to-deploy-direction"
        />
        <ArrowDown class="h-10 w-10 text-muted-foreground/60 lg:hidden" :stroke-width="3" aria-hidden="true" />
        <Button
          size="icon"
          :variant="canMoveToDeploy ? 'default' : 'secondary'"
          class="size-12 rounded-full [&_svg]:size-6"
          data-testid="move-to-deploy-submit"
          :disabled="!canMoveToDeploy"
          :title="moveToDeployLabel"
          :aria-label="moveToDeployLabel"
          @click="moveToDeploy"
        >
          <Plus v-if="selectedGpuCount === 0" />
          <template v-else>
            <ArrowRight class="hidden lg:inline" />
            <ArrowDown class="lg:hidden" />
          </template>
        </Button>
        <span
          class="max-w-48 text-center text-xs text-muted-foreground"
          data-testid="move-to-deploy-reason"
        >{{ moveToDeployReason }}</span>
      </div>

      <section class="flex min-w-0 flex-col gap-2" data-testid="replica-list">
        <div class="flex flex-wrap items-center gap-2">
          <h2 class="text-lg font-semibold">Replicas</h2>
          <div class="flex-1" />
          <span class="text-xs text-muted-foreground" data-testid="replica-list-total">
            {{ replicas.length }} replica{{ replicas.length === 1 ? '' : 's' }} ·
            {{ totalGpuCount }} GPU{{ totalGpuCount === 1 ? '' : 's' }} ·
            {{ inferenceNodeCount }} inference node{{ inferenceNodeCount === 1 ? '' : 's' }}
          </span>
        </div>
        <p v-if="replicas.length === 0" class="rounded-md border border-dashed p-3 text-xs text-muted-foreground">
          {{ targetService === null
            ? 'No replicas yet.'
            : 'No replicas: this change undeploys the service.' }} Tick GPUs on the left and
          move them here with the arrow, or choose + to let the control plane place a
          number of replicas.
        </p>
        <ol v-else class="flex flex-col gap-2">
          <li
            v-for="(replica, index) in replicas"
            :key="replica.key"
            class="flex flex-col gap-2 rounded-md border p-3 text-xs"
            :data-testid="`replica-entry-${index + 1}`"
          >
            <div class="flex items-center gap-2">
              <span class="font-medium">Replica {{ index + 1 }}</span>
              <span class="text-muted-foreground">on</span>
              <span class="font-medium" :data-testid="`replica-entry-${index + 1}-node`">
                {{ nodeById(replica.inferenceNodeId)?.display_name ?? replica.inferenceNodeId }}
              </span>
              <!-- A fact about the entry, never a different kind of entry: it behaves
                   exactly like every other one. -->
              <span
                v-if="replica.running"
                class="rounded-full bg-muted px-2 py-0.5 text-muted-foreground"
                :data-testid="`replica-entry-${index + 1}-running`"
              >running</span>
              <div class="flex-1" />
              <Button
                variant="ghost"
                size="xs"
                :disabled="busy"
                :aria-label="`Remove replica ${index + 1}`"
                :data-testid="`replica-entry-${index + 1}-remove`"
                @click="removeReplica(index)"
              ><X class="h-3 w-3" /></Button>
            </div>
            <ul class="flex flex-col gap-0.5" :data-testid="`replica-entry-${index + 1}-gpus`">
              <li
                v-for="gpuUuid in replica.gpuUuids"
                :key="gpuUuid"
                class="flex min-w-0 items-center gap-2"
              >
                <span class="truncate">{{ gpuName(replica.inferenceNodeId, gpuUuid) }}</span>
                <ShortUuid :uuid="gpuUuid" />
              </li>
            </ul>
            <!-- The entry's own env files: always drawn, "none" when it has none; edited
                 one step away in a dialog. -->
            <div class="flex min-w-0 items-start gap-2" :data-testid="`replica-entry-${index + 1}-env-files`">
              <span class="text-muted-foreground">Env files:</span>
              <span class="min-w-0 flex-1 break-words font-mono" :data-testid="`replica-entry-${index + 1}-env-files-summary`">
                {{ envFilesSummary(replica) }}
              </span>
              <Button
                variant="outline"
                size="xs"
                :disabled="busy || replica.running"
                :title="replica.running ? 'A running replica keeps the env files it runs with; remove it and add it again to change them, or restart it under Servers to pick up newer versions.' : undefined"
                :data-testid="`replica-entry-${index + 1}-env-files-edit`"
                @click="openEnvFilesDialog(index)"
              >Env files</Button>
            </div>
            <!-- What the control plane judged about this entry, before the deploy: why
                 its node takes no replica, then each warning as a bold headline with the
                 complete text one click away. -->
            <ul
              v-if="entryUnusableReasons(index).length > 0 || entryWarnings(index).length > 0"
              class="flex flex-col gap-0.5"
              :data-testid="`replica-entry-${index + 1}-warnings`"
            >
              <li
                v-for="reason in entryUnusableReasons(index)"
                :key="reason"
                class="flex items-start gap-1 text-amber-700 dark:text-amber-500"
              >
                <AlertTriangle class="mt-0.5 h-3 w-3 flex-shrink-0" />
                <span class="min-w-0 select-text">{{ reason }}</span>
              </li>
              <li
                v-for="warning in entryWarnings(index)"
                :key="warning.message"
                class="flex items-start"
              >
                <ReasonHeadline :headline="warning.headline" :message="warning.message" :code="warning.code" />
              </li>
            </ul>
          </li>
        </ol>
      </section>
    </div>

    <DeployProfileEditDialog
      v-if="modelCatalogId !== null && deployProfilePath !== null && placement !== null"
      :open="profileEditDialogOpen"
      :model-catalog-id="modelCatalogId"
      :deploy-profile-path="deployProfilePath"
      :model-catalog-revision-id="revision"
      :replacements="profileFileReplacements"
      :memory-bytes-per-device="placement.vram_allocated_bytes_per_gpu"
      @update:open="(open: boolean) => { profileEditDialogOpen = open }"
      @apply="applyProfileFileReplacements"
    />
    <DeployReplicaEnvFilesDialog
      :open="envFilesDialogIndex !== null"
      :replica-label="envFilesDialogIndex === null ? '' : `replica ${envFilesDialogIndex + 1}`"
      :env-files="envFiles"
      :load-error="envFilesLoadError"
      :env-file-ids="envFilesDialogReplica?.envFileIds ?? []"
      :env-file-mounts="envFilesDialogReplica?.envFileMounts ?? []"
      @update:open="(open: boolean) => { if (!open) envFilesDialogIndex = null }"
      @apply="applyEnvFiles"
    />

    <!-- Add replica: the control plane places a number of replicas. -->
    <Dialog v-model:open="addReplicaDialogOpen">
      <DialogContent class="sm:max-w-md">
        <DialogHeader data-testid="add-replica-dialog">
          <DialogTitle>Auto-Allocate GPUs to Replicas</DialogTitle>
        </DialogHeader>
        <div class="flex flex-col gap-3">
          <label class="flex items-center gap-2 text-sm">
            <span>Add</span>
            <input
              type="number"
              min="1"
              :max="Math.max(maxAutomatic, 1)"
              class="h-9 w-20 rounded-md border border-input bg-background px-2 text-sm"
              data-testid="add-automatically-count"
              :value="automaticCount"
              :disabled="busy || maxAutomatic === 0"
              @input="automaticCount = Number(($event.target as HTMLInputElement).value)"
            />
            <span data-testid="add-automatically-max">
              replica{{ automaticCount === 1 ? '' : 's' }} of at most {{ maxAutomatic }} more
            </span>
          </label>
          <div class="flex items-center justify-end gap-2">
            <span
              v-if="!canAddAutomatically"
              class="mr-auto flex items-center gap-1 text-sm"
              data-testid="add-automatically-disabled-reason"
            >
              <Info class="h-4 w-4" />{{ automaticDisabledReason }}
            </span>
            <Button
              data-testid="add-automatically-submit"
              :disabled="!canAddAutomatically"
              @click="addAutomatically()"
            >
              <Loader2 v-if="proposing" class="h-4 w-4 animate-spin" />
              <Plus v-else class="h-4 w-4" />
              Add
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>

    <!-- The control plane's refusals are complete operator-facing sentences; they
         are shown whole and selectable, and the page keeps the list behind them. -->
    <ApiFailureMessage
      v-if="errorMessage !== null"
      :failure="errorMessage"
      data-testid="deploy-page-error"
      class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
    />

    <footer class="flex flex-wrap items-center justify-end gap-2 border-t pt-4">
      <span
        v-if="!canDeploy && !busy"
        class="mr-auto flex items-center gap-1 text-xs text-muted-foreground"
        data-testid="deploy-disabled-reason"
      >
        <Info class="h-3 w-3" />{{ deployDisabledReason }}
      </span>
      <Button data-testid="deploy-submit" :disabled="!canDeploy" @click="startDeploy">
        <Loader2 v-if="busy" class="h-4 w-4 animate-spin" />
        {{ submitLabel }}
      </Button>
    </footer>
  </div>
</template>

<script setup lang="ts">
/**
 * Deploy one deploy profile as one inference service with a list of replicas, on its
 * own page: `/deploy?catalog=<model catalog id>&profile=<deploy profile path>`. A deploy
 * profile id is unique only within its model catalog, so the link names the pair.
 *
 * Above the lists one dropdown chooses where the list goes: a new inference service,
 * or one of the model's running services the control plane lists. Below, two lists
 * side by side: on the left every inference node's GPUs, which the operator ticks -- a
 * multiple of the profile's GPU count per node -- and moves across; the control plane
 * cuts them into replicas. On the right the Replicas list, every replica the service
 * should run. Add replica lets the control plane place a number of replicas
 * instead. The list's menu chooses what it shows, both off by default: "Compatible
 * GPUs only" hides the GPUs the control plane does not call suitable, and
 * "Disconnected nodes" lists the nodes without a live connection, by name alone.
 *
 * For a running service the Replicas list starts from the replicas it runs now, marked
 * "running" and otherwise like every other entry: x removes any entry. The page sends
 * the whole list (`set-replicas`) and the control plane decides what changes: an entry
 * on the same node and GPUs as a running replica keeps it, every other running replica
 * is undeployed, every other entry deployed; the nodes stop what leaves before they
 * start what comes. An empty list undeploys the service. Each new entry carries its own
 * env files, chosen in a dialog: variables env files in order, and mounted env files at
 * a container path; a running entry keeps the env files it runs with. Everything this page
 * shows about GPUs (free VRAM, why a GPU is not offered, how many replicas still fit,
 * each entry's warnings) is the control plane's answer to `propose-replica-placement`
 * for the list as it stands, asked again after every change; the page renders it and
 * computes none of it -- the profile's name, subtitle and logo included.
 *
 * GPU choices warn and never refuse, with one exception the control plane enforces: a
 * GPU runs at most one replica of a service, so a GPU another entry already uses cannot
 * be ticked again. The button stays disabled from the first click until the answer
 * arrives. Every attempt of one deploy carries the same deploy request id, so a retried
 * request never creates a second service; the same replica list sent twice changes
 * nothing. The page cannot be left while a deploy is
 * in flight.
 */
import { computed, ref, watch } from 'vue'
import { onBeforeRouteLeave, useRouter } from 'vue-router'
import { toast } from 'vue-sonner'
import { toastBody } from '@/components/ui/sonner/toastBody'
import { AlertTriangle, ArrowDown, ArrowRight, Info, Loader2, MoreHorizontal, Pencil, Plus, X } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuLabel,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import GpuChooser from '@/components/DeployGpuChooser.vue'
import DeployReplicaEnvFilesDialog from '@/components/DeployReplicaEnvFilesDialog.vue'
import DeployProfileEditDialog from '@/components/DeployProfileEditDialog.vue'
import DeployRevisionNotice from '@/components/DeployRevisionNotice.vue'
import InfoHint from '@/components/InfoHint.vue'
import ReasonHeadline from '@/components/ReasonHeadline.vue'
import ModelLogoTile from '@/components/ModelLogoTile.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import {
  Dialog, DialogContent, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { RouteNames } from '@/router/route-names'
import { useLiveStream } from '@/stores/liveStats'
import { copyToClipboard } from '@/utils/clipboard'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import {
  apiFailureOf,
  errorReportIdOf,
  formatApiErrorWithReport,
  localFailure,
  showFailureToast,
  type ApiFailure,
} from '@/utils/error'
import { formatDateShort } from '@/utils/formatDate'
import { formatMemorySize } from '@/utils/formatSize'
import { shortUuid } from '@/utils/shortUuid'
import {
  beginDeploy,
  deployInferenceService,
  proposeReplicaPlacement,
  setInferenceServiceReplicas,
  type DeployInferenceServiceReplicaCommand,
  type DeployProfileFileReplacement,
  type ExistingInferenceServiceView,
  type PlacementInferenceNodeView,
  type ProposeReplicaPlacementResult,
  type ReplicaEnvFileMount,
  type ReplicaWarning,
} from '@/utils/inferenceServiceCommands'
import { listEnvFiles, type EnvFileView } from '@/utils/envFileCommands'

// The pair arrives as route props from `?catalog=` and `?profile=`; null when the link
// names none, and the page then says why Deploy is disabled.
const props = defineProps<{
  /** The model catalog the profile was listed from; a deploy profile path is unique
   * only within its catalog, so every request names the pair. */
  modelCatalogId: string | null
  deployProfilePath: string | null
  /** The running inference service to preselect (`?service=`, from the Deployments
   * page's +); null, or a service no longer running, preselects the first running
   * service the control plane lists, and a new service when none runs. */
  inferenceServiceId?: string | null
  /** The catalog commit to deploy the profile at (`?revision=`, from the profile's
   * Revisions tab); null or absent deploys the catalog's current revision. With one,
   * the form is for a new service: no running service is preselected. */
  modelCatalogRevisionId?: string | null
}>()

/** The named revision, or null for the catalog's current one. */
const revision = computed(() => props.modelCatalogRevisionId ?? null)

const router = useRouter()
// The placement answer is asked again whenever the live inventories move, so the
// figures keep up with other operators' deploys and nodes coming and going.
const liveStats = useLiveStream('inference_service_inventory')
useLiveStream('inference_node_inventory')

interface DraftReplica {
  /** Stable across edits, for Vue's list keys. */
  key: number
  inferenceNodeId: string
  gpuUuids: string[]
  /** Loaded from the running service: a fact shown on the entry, nothing more. The
   * control plane decides what runs on: an entry on the same node and GPUs as a running
   * replica keeps it, with the env files it runs with. */
  running: boolean
  /** The replica's own variables env files, in order, and its mounted env files. */
  envFileIds: string[]
  envFileMounts: ReplicaEnvFileMount[]
}

const replicas = ref<DraftReplica[]>([])
/** The files of the deploy profile a new service runs instead of the catalog's
 * (`deploy_profile_file_replacements`); empty runs the catalog's profile. */
const profileFileReplacements = ref<DeployProfileFileReplacement[]>([])
const profileEditDialogOpen = ref(false)
/** Every env file the dialog offers; null until the control plane listed them. */
const envFiles = ref<EnvFileView[] | null>(null)
const envFilesLoadError = ref<ApiFailure | null>(null)
/** The Replicas list entry whose env files the dialog edits; null when it is closed. */
const envFilesDialogIndex = ref<number | null>(null)
const envFilesDialogReplica = computed<DraftReplica | null>(() =>
  envFilesDialogIndex.value === null ? null : replicas.value[envFilesDialogIndex.value] ?? null,
)
/** The GPUs ticked in the left list, per inference node; the control plane cuts them
 * into replicas (`selected_replicas`) or says why they cannot be. */
const selectedGpuUuidsByNode = ref<Record<string, string[]>>({})
/** "Compatible GPUs only": hide the GPUs the control plane does not call suitable. */
const compatibleOnly = ref(false)
/** "Disconnected nodes": list the nodes without a live connection, by name alone. */
const showDisconnected = ref(false)
/** The Add replica dialog: the control plane places a number of replicas. */
const addReplicaDialogOpen = ref(false)
const automaticCount = ref(1)
const placement = ref<ProposeReplicaPlacementResult | null>(null)

/** What one replica books of its node's RAM, as the control plane read it from the
 * profile; the profile may state none. */
const hostRamRequirementLabel = computed(() => {
  const booking = placement.value?.host_ram_allocated_bytes_per_replica ?? null
  return booking === null
    ? 'No host RAM allocated'
    : `${formatMemorySize(booking)} host RAM allocated per replica`
})
/** The select's value for a new service: no inference service id ever looks like it. */
const NEW_SERVICE_OPTION = 'new'
/** The running inference service the list adds to; null deploys a new service. */
const targetInferenceServiceId = ref<string | null>(null)
const loadError = ref<ApiFailure | null>(null)
const errorMessage = ref<ApiFailure | null>(null)
const busy = ref(false)
const proposing = ref(false)
let nextKey = 1
/** Set once the control plane accepted the deploy: the page may then be left. */
let deployed = false
/** Minted by the control plane each time the page opens on a profile (`begin-deploy`) and sent
 * with every attempt of its deploy; null until it arrives, which keeps Deploy
 * disabled. The browser mints nothing: its random-UUID source exists only in a
 * secure context, and an operator on a plain-http LAN address has none. */
const deployRequestId = ref<string | null>(null)
/** Why no deploy request id could be obtained; the page shows it and Deploy
 * stays disabled until the page is opened again. */
const beginDeployError = ref<string | null>(null)
/** Answers to a superseded open are dropped, never used. */
let openNumber = 0
/** Answers to superseded placement requests are dropped, never rendered. */
let placementRequestNumber = 0
/** Set by each open until a rendered placement answer has preselected a running service. */
let preselectPending = false

/** The profile's name as the control plane read it from the catalog; the id until
 * the answer arrives. */
const profileName = computed(
  () => placement.value?.deploy_profile_display_name ?? props.deployProfilePath ?? 'model',
)

/** Why the profile cannot be edited here; null when it can. */
const profileEditUnavailableReason = computed<string | null>(() => {
  if (targetInferenceServiceId.value !== null) {
    return 'A running service runs its own copy of the profile, and its new replicas run it too. '
      + 'To deploy an edited profile, choose New service.'
  }
  if (props.modelCatalogId === null || props.deployProfilePath === null) {
    return 'The link names no deploy profile'
  }
  if (placement.value === null) return 'Loading the deploy profile'
  return null
})

/** Which profile a new service runs, said in one chip. */
const profileEditState = computed(() => {
  const count = profileFileReplacements.value.length
  return count === 0
    ? 'Profile as in the catalog'
    : `Profile edited for this deploy (${count} file${count === 1 ? '' : 's'})`
})

function applyProfileFileReplacements(replacements: DeployProfileFileReplacement[]): void {
  profileFileReplacements.value = replacements
  void refreshPlacement()
}

/** The model's running services the list can add to, as the control plane listed them. */
const existingServices = computed<ExistingInferenceServiceView[]>(
  () => placement.value?.existing_inference_services ?? [],
)

/** `<short id> · 2 replicas on gpu-01, gpu-02 · since Sep 28`, all the control plane's facts. */
function serviceLabel(service: ExistingInferenceServiceView): string {
  const replicaWords = `${service.replica_count} replica${service.replica_count === 1 ? '' : 's'}`
  const nodes = service.inference_node_display_names.length === 0
    ? ''
    : ` on ${service.inference_node_display_names.join(', ')}`
  return `${shortUuid(service.inference_service_id)} · ${replicaWords}${nodes} · since ${formatDateShort(service.requested_at)}`
}

/** The running service the list adds to, as the control plane last listed it. */
const targetService = computed<ExistingInferenceServiceView | null>(() =>
  existingServices.value.find(
    (service) => service.inference_service_id === targetInferenceServiceId.value,
  ) ?? null,
)
/** The list a running service starts from: the replicas it runs now. */
function runningReplicasOf(service: ExistingInferenceServiceView | null): DraftReplica[] {
  return (service?.replicas ?? []).map((running) => ({
    key: nextKey++,
    inferenceNodeId: running.inference_node_id,
    gpuUuids: [...running.gpu_uuids],
    running: true,
    envFileIds: [...running.inference_service_replica_env_file_ids],
    envFileMounts: running.inference_service_replica_env_file_mounts.map((mount) => ({ ...mount })),
  }))
}

/** One line for an entry's env files, by filename; "none" when it has none. */
function envFilesSummary(replica: DraftReplica): string {
  if (replica.envFileIds.length === 0 && replica.envFileMounts.length === 0) return 'none'
  const nameOf = (envFileId: string): string =>
    envFiles.value?.find((envFile) => envFile.env_file_id === envFileId)?.env_file_name ?? envFileId
  return [
    ...replica.envFileIds.map(nameOf),
    ...replica.envFileMounts.map((mount) => `${nameOf(mount.env_file_id)} at ${mount.container_path}`),
  ].join(', ')
}

function openEnvFilesDialog(index: number): void {
  envFilesDialogIndex.value = index
  if (envFiles.value === null) void loadEnvFiles()
}

function applyEnvFiles(envFileIds: string[], envFileMounts: ReplicaEnvFileMount[]): void {
  const index = envFilesDialogIndex.value
  if (index === null) return
  replicas.value = replicas.value.map((replica, position) =>
    position === index ? { ...replica, envFileIds, envFileMounts } : replica,
  )
}

async function loadEnvFiles(): Promise<void> {
  envFilesLoadError.value = null
  try {
    envFiles.value = await listEnvFiles()
  } catch (error: unknown) {
    envFilesLoadError.value = apiFailureOf(error, 'The env files could not be listed')
  }
}

function chooseTarget(inferenceServiceId: string | null): void {
  targetInferenceServiceId.value =
    inferenceServiceId === '' || inferenceServiceId === NEW_SERVICE_OPTION ? null : inferenceServiceId
  // The list is the service's whole set, starting from what it runs now; a new service
  // starts empty.
  replicas.value = runningReplicasOf(targetService.value)
  selectedGpuUuidsByNode.value = {}
  // The service's running replicas take their GPUs: ask again for the figures.
  void refreshPlacement()
}

const submitLabel = computed(() => {
  const count = `${replicas.value.length} replica${replicas.value.length === 1 ? '' : 's'}`
  if (targetInferenceServiceId.value === null) return busy.value ? 'Deploying...' : `Deploy ${count}`
  if (busy.value) return 'Applying...'
  return replicas.value.length === 0 ? 'Undeploy the service' : `Apply ${count}`
})

const placementNodes = computed<PlacementInferenceNodeView[]>(
  () => placement.value?.inference_nodes ?? [],
)
/** The nodes the GPU list shows: the disconnected ones only when asked for. */
const shownPlacementNodes = computed<PlacementInferenceNodeView[]>(() =>
  placementNodes.value.filter((node) => node.connected || showDisconnected.value),
)
const gpuListEmptyMessage = computed(() => {
  if (placement.value === null) return 'Loading the inference nodes...'
  if (placementNodes.value.length === 0) return 'No inference node is registered.'
  return 'No inference node is connected. Show Disconnected nodes in the list menu to see the others.'
})
const selectedGpuCount = computed(() =>
  Object.values(selectedGpuUuidsByNode.value).reduce((count, gpus) => count + gpus.length, 0),
)
const selectedReplicaCount = computed(() => placement.value?.selected_replicas.length ?? 0)

function selectedGpuUuidsOf(inferenceNodeId: string): string[] {
  return selectedGpuUuidsByNode.value[inferenceNodeId] ?? []
}

function selectGpus(inferenceNodeId: string, gpuUuids: string[]): void {
  selectedGpuUuidsByNode.value = { ...selectedGpuUuidsByNode.value, [inferenceNodeId]: gpuUuids }
  void refreshPlacement()
}

/** The GPU's name as its node reports it, for the Replicas list; the id when unknown. */
function gpuName(inferenceNodeId: string, gpuUuid: string): string {
  return nodeById(inferenceNodeId)?.gpus.find((gpu) => gpu.gpu_uuid === gpuUuid)?.display_name ?? 'GPU'
}
const maxAutomatic = computed(() => placement.value?.replicas_that_still_fit ?? 0)
const totalGpuCount = computed(() =>
  replicas.value.reduce((count, replica) => count + replica.gpuUuids.length, 0),
)
const inferenceNodeCount = computed(
  () => new Set(replicas.value.map((replica) => replica.inferenceNodeId)).size,
)

function nodeById(inferenceNodeId: string): PlacementInferenceNodeView | null {
  return placementNodes.value.find((node) => node.inference_node_id === inferenceNodeId) ?? null
}

/** Why this entry cannot be deployed at all: its node can take no replicas. */
function entryUnusableReasons(index: number): string[] {
  const replica = replicas.value[index]
  const node = nodeById(replica.inferenceNodeId)
  return node === null
    ? ['This inference node is no longer registered; choose another one']
    : node.unusable_reasons
}

/** Why the control plane's latest answer says this entry deserves a second look. */
function entryWarnings(index: number): ReplicaWarning[] {
  return placement.value?.draft_replicas[index]?.warnings ?? []
}

const entriesOnUnusableNodes = computed(() =>
  replicas.value.filter((replica) => {
    const node = nodeById(replica.inferenceNodeId)
    return node === null || node.unusable_reasons.length > 0
  }).length,
)

/** Why the ticked GPUs cannot be added: the control plane's own sentence. */
const selectionDisabledReason = computed(() => {
  if (placement.value === null) return 'Loading the inference nodes...'
  if (proposing.value) return 'Asking the control plane...'
  return placement.value.selection_unusable_reason ?? ''
})
const canAddSelected = computed(
  () => !busy.value && selectionDisabledReason.value === '' && selectedReplicaCount.value > 0,
)

/** With more replicas still fitting than this, + asks how many in a dialog; with this
 * many or fewer, each click adds one, and clicking again is quicker than a dialog. */
const ASK_COUNT_ABOVE_REPLICAS_THAT_FIT = 8

/** The round button between the lists is one of two actions, decided by the ticks:
 * none ticked, + adds a replica the control plane places (or, with many still fitting,
 * asks how many); any ticked, it moves them across as replicas. */
const moveToDeployLabel = computed(() => {
  if (selectedGpuCount.value === 0) {
    return maxAutomatic.value > ASK_COUNT_ABOVE_REPLICAS_THAT_FIT ? 'Add replicas' : 'Add replica'
  }
  const count = selectedReplicaCount.value
  return `Add ${count} replica${count === 1 ? '' : 's'}`
})
/** Why + cannot open Add replica: the answer is not there yet, or the control plane
 * says no more replica fits anywhere. Empty when it can. */
const addReplicaUnavailableReason = computed(() => {
  if (placement.value === null) return 'Loading the inference nodes...'
  if (maxAutomatic.value === 0) return 'No more replicas fit on GPUs of this model\'s product with enough free memory'
  return ''
})
const canMoveToDeploy = computed(() => (
  selectedGpuCount.value === 0
    ? !busy.value && addReplicaUnavailableReason.value === ''
    : canAddSelected.value
))
/** Under the button: why it cannot act, or with GPUs ticked what it adds. With nothing
 * ticked and + usable, nothing: the button's own name says what it does. */
const moveToDeployReason = computed(() => {
  if (selectedGpuCount.value === 0) return addReplicaUnavailableReason.value
  return selectionDisabledReason.value === '' ? moveToDeployLabel.value : selectionDisabledReason.value
})

function moveToDeploy(): void {
  if (selectedGpuCount.value > 0) void addSelectedReplicas()
  else if (maxAutomatic.value > ASK_COUNT_ABOVE_REPLICAS_THAT_FIT) addReplicaDialogOpen.value = true
  else void addAutomatically(1)
}

const automaticDisabledReason = computed(() => {
  if (placement.value === null) return 'Loading the inference nodes...'
  if (maxAutomatic.value === 0) {
    return 'No more replicas fit on GPUs of this model\'s product with enough free memory'
  }
  if (!Number.isInteger(automaticCount.value) || automaticCount.value < 1
    || automaticCount.value > maxAutomatic.value) {
    return `Choose between 1 and ${maxAutomatic.value}`
  }
  return ''
})
const canAddAutomatically = computed(
  () => !busy.value && !proposing.value && automaticDisabledReason.value === '',
)

const deployDisabledReason = computed(() => {
  if (props.deployProfilePath === null) return 'No model is chosen; choose Deploy on a model\'s card on the Models page'
  if (beginDeployError.value !== null) return beginDeployError.value
  if (deployRequestId.value === null) return 'Preparing the deploy with the control plane'
  if (replicas.value.length === 0 && targetInferenceServiceId.value === null) {
    return 'Add at least one replica'
  }
  if (entriesOnUnusableNodes.value > 0) {
    return 'A replica is on an inference node that cannot take it; change or remove it'
  }
  if (replicas.value.some((replica) => replica.gpuUuids.length === 0)) {
    return 'A replica has no GPU; select GPUs for it or remove it'
  }
  return ''
})
const canDeploy = computed(() => !busy.value && deployDisabledReason.value === '')

async function refreshPlacement(replicaCountToAdd = 0): Promise<ProposeReplicaPlacementResult | null> {
  const { modelCatalogId, deployProfilePath } = props
  if (deployProfilePath === null) return null
  const requestNumber = ++placementRequestNumber
  try {
    const answer = await proposeReplicaPlacement({
      ...(modelCatalogId === null ? {} : { model_catalog_id: modelCatalogId }),
      deploy_profile_path: deployProfilePath,
      draft_replicas: replicas.value.map((replica) => ({
        inference_node_id: replica.inferenceNodeId,
        gpu_uuids: [...replica.gpuUuids],
      })),
      replica_count_to_add: replicaCountToAdd,
      selected_gpus: Object.entries(selectedGpuUuidsByNode.value)
        .filter(([, gpuUuids]) => gpuUuids.length > 0)
        .map(([inferenceNodeId, gpuUuids]) => ({ inference_node_id: inferenceNodeId, gpu_uuids: [...gpuUuids] })),
      // A new service reads the profile at the named revision; a running one runs its
      // own copy of the profile, whatever the link names.
      ...(targetInferenceServiceId.value === null
        ? {
            deploy_profile_file_replacements: profileFileReplacements.value.map((replacement) => ({ ...replacement })),
            ...(revision.value === null ? {} : { model_catalog_revision_id: revision.value }),
          }
        : { inference_service_id: targetInferenceServiceId.value }),
    })
    if (requestNumber !== placementRequestNumber) return null
    placement.value = answer
    // The first answer rendered after an open selects a running service, as choosing it
    // in the select would: the one `?service=` names, else the first the control plane
    // lists. With none running, the page stays on a new service. Not only the opening
    // request's answer: a live inventory update right after the open supersedes that one.
    if (preselectPending) {
      preselectPending = false
      // A named revision is deployed as a new service: nothing is preselected.
      const services = revision.value === null ? answer.existing_inference_services : []
      const preselected = services.find((service) => service.inference_service_id === props.inferenceServiceId)
        ?? services[0]
      if (preselected !== undefined) {
        chooseTarget(preselected.inference_service_id)
        return answer
      }
    }
    // A service undeployed meanwhile is no longer a target: back to a new service.
    if (
      targetInferenceServiceId.value !== null
      && !answer.existing_inference_services.some(
        (service) => service.inference_service_id === targetInferenceServiceId.value,
      )
    ) {
      targetInferenceServiceId.value = null
      replicas.value = replicas.value.filter((replica) => !replica.running)
    }
    loadError.value = null
    if (automaticCount.value > answer.replicas_that_still_fit) {
      automaticCount.value = Math.max(answer.replicas_that_still_fit, 1)
    }
    return answer
  } catch (error: unknown) {
    if (requestNumber === placementRequestNumber) {
      loadError.value = apiFailureOf(error, 'The control plane could not say where replicas fit')
    }
    return null
  }
}

function removeReplica(index: number): void {
  replicas.value = replicas.value.filter((_, position) => position !== index)
  void refreshPlacement()
}

/** Move the ticked GPUs across as the replicas the control plane cut them into. */
async function addSelectedReplicas(): Promise<void> {
  if (!canAddSelected.value) return
  proposing.value = true
  errorMessage.value = null
  try {
    // Asked once more for the list as it stands, so what moves is what the answer says.
    const answer = await refreshPlacement()
    if (answer === null || answer.selection_unusable_reason !== null) return
    replicas.value = [
      ...replicas.value,
      ...answer.selected_replicas.map((selected) => ({
        key: nextKey++,
        inferenceNodeId: selected.inference_node_id,
        gpuUuids: [...selected.gpu_uuids],
        running: false,
        envFileIds: [],
        envFileMounts: [],
      })),
    ]
    selectedGpuUuidsByNode.value = {}
    await refreshPlacement()
  } finally {
    proposing.value = false
  }
}

/** The control plane places `count` replicas; the dialog's count when omitted. */
async function addAutomatically(count: number = automaticCount.value): Promise<void> {
  const fromDialog = addReplicaDialogOpen.value
  if (fromDialog ? !canAddAutomatically.value : busy.value || proposing.value || count > maxAutomatic.value) return
  proposing.value = true
  errorMessage.value = null
  try {
    const answer = await refreshPlacement(count)
    if (answer === null) return
    replicas.value = [
      ...replicas.value,
      ...answer.proposed_replicas.map((proposed) => ({
        key: nextKey++,
        inferenceNodeId: proposed.inference_node_id,
        gpuUuids: [...proposed.gpu_uuids],
        running: false,
        envFileIds: [],
        envFileMounts: [],
      })),
    ]
    addReplicaDialogOpen.value = false
    if (answer.proposed_replicas.length < count) {
      errorMessage.value = localFailure(
        `Only ${answer.proposed_replicas.length} of the ${count} replicas fit; the others were not added.`,
      )
    }
    await refreshPlacement()
  } finally {
    proposing.value = false
  }
}

async function startDeploy(): Promise<void> {
  const { modelCatalogId, deployProfilePath } = props
  const requestId = deployRequestId.value
  if (deployProfilePath === null || requestId === null || !canDeploy.value) return
  const name = profileName.value
  const target = targetInferenceServiceId.value
  errorMessage.value = null
  busy.value = true
  const count = replicas.value.length
  const replicaWords = `${count} replica${count === 1 ? '' : 's'}`
  const doing = target === null
    ? `Deploying ${name}`
    : count === 0 ? `Undeploying ${name}` : `Setting ${name} to ${replicaWords}`
  const toastId = toast.loading(target === null ? `Deploying ${name} as ${replicaWords}` : doing)
  const replicaCommands: DeployInferenceServiceReplicaCommand[] = replicas.value.map((replica) => ({
    inference_node_id: replica.inferenceNodeId,
    gpu_uuids: [...replica.gpuUuids],
    inference_service_replica_env_file_ids: [...replica.envFileIds],
    inference_service_replica_env_file_mounts: replica.envFileMounts.map((mount) => ({ ...mount })),
  }))
  try {
    const { warnings } = target === null
      ? await deployInferenceService({
        deploy_request_id: requestId,
        ...(modelCatalogId === null ? {} : { model_catalog_id: modelCatalogId }),
        deploy_profile_path: deployProfilePath,
        ...(revision.value === null ? {} : { model_catalog_revision_id: revision.value }),
        replicas: replicaCommands,
        deploy_profile_file_replacements: profileFileReplacements.value.map((replacement) => ({ ...replacement })),
      })
      : await setInferenceServiceReplicas({
        inference_service_id: target,
        replicas: replicaCommands,
      })
    if (warnings.length === 0) {
      toast.success(doing, {
        id: toastId,
        ...toastBody('Follow its replicas on each inference node\'s server card.', [
          { label: 'Open servers', primary: true, onClick: () => void router.push({ name: RouteNames.Servers, params: { tab: 'work' } }) },
        ]),
      })
    } else {
      // The change went ahead; the advice stays until dismissed, because it names what
      // to do if a replica does not come up. The toast lists the headlines, one per
      // line; Copy carries the complete messages.
      const headlines = [...new Set(warnings.map((warning) => `• ${warning.headline}`))].join('\n')
      const complete = warnings.map((warning) => `${warning.headline}\n${warning.message}`).join('\n\n')
      toast.warning(`${doing}, with warnings`, {
        id: toastId,
        duration: Infinity,
        ...toastBody(headlines, [
          { label: 'Copy details', primary: true, onClick: () => void copyToClipboard(complete) },
        ]),
      })
    }
    deployed = true
    // Back to the models, where the card shows the service.
    void router.push({ name: RouteNames.Models })
  } catch (error: unknown) {
    // One failure toast replaces the loading toast: the sentence, and the error
    // report's link whenever the control plane wrote one.
    errorMessage.value = {
      message: showFailureToast(
        target === null ? `Deploy of ${name} failed to start` : `Changing the replicas of ${name} failed`,
        error,
        'The control plane did not accept the change',
        { toastId },
      ),
      errorReportId: errorReportIdOf(error),
    }
  } finally {
    busy.value = false
  }
}

// A deploy in flight holds the page: leaving it would drop the answer, and with it the
// report of what went wrong. Once the deploy is accepted, the page may go.
onBeforeRouteLeave(() => deployed || !busy.value)

// Every profile the page opens on starts from an empty list and a fresh deploy request
// id: a list left from another profile would deploy something unintended.
watch(
  () => [props.modelCatalogId, props.deployProfilePath, props.inferenceServiceId, revision.value] as const,
  async () => {
    deployed = false
    replicas.value = []
    profileFileReplacements.value = []
    profileEditDialogOpen.value = false
    envFilesDialogIndex.value = null
    selectedGpuUuidsByNode.value = {}
    addReplicaDialogOpen.value = false
    automaticCount.value = 1
    placement.value = null
    targetInferenceServiceId.value = null
    errorMessage.value = null
    loadError.value = null
    deployRequestId.value = null
    beginDeployError.value = null
    const thisOpen = ++openNumber
    void beginDeploy().then(
      (answer) => {
        if (thisOpen === openNumber) deployRequestId.value = answer.deploy_request_id
      },
      (error: unknown) => {
        if (thisOpen === openNumber) {
          beginDeployError.value = formatApiErrorWithReport(
            error,
            'The control plane could not prepare the deploy; reload the page to try again',
          )
        }
      },
    )
    preselectPending = true
    void loadEnvFiles()
    await refreshPlacement()
  },
  { immediate: true },
)

// Another operator's deploy, a node connecting or leaving: ask again. The inventory
// snapshot is the signal only; the figures are the control plane's answer.
watch(
  () => liveStats.inferenceServiceInventory?.generated_at,
  () => {
    if (!busy.value && !proposing.value) void refreshPlacement()
  },
)
</script>
