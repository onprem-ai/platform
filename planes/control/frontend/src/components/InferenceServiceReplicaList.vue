<!-- src/components/InferenceServiceReplicaList.vue -->
<template>
  <div class="flex flex-col gap-2">
    <div
      v-for="replica in replicas"
      :key="replica.inference_service_replica_id"
      class="relative flex items-start gap-3 rounded border p-4"
      :class="hasInferenceServiceReplicaFailed(replica) ? 'border-destructive/50' : 'border-border/90'"
    >
      <!-- The replica's actions, in the card's upper right corner. Retry stays
           an inline button beside the phase: it is the one action a failed
           replica asks for, and only a failed one offers it. -->
      <DropdownMenu>
        <DropdownMenuTrigger as-child>
          <Button
            variant="ghost"
            size="icon-sm"
            class="absolute right-2 top-2 size-7"
            :data-testid="`replica-actions-${replica.inference_service_replica_id}`"
            :title="`Actions for ${deployProfileName(replica)}`"
            :aria-label="`Actions for ${deployProfileName(replica)}`"
          >
            <MoreHorizontal class="h-4 w-4" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" class="min-w-[160px]">
          <!-- Live logs: the running model's output, followed on request for
               as long as the dialog is open. Offered on every replica: whether
               anything runs is the inference node's to say, and it says so in
               the stream itself. -->
          <DropdownMenuItem
            class="cursor-pointer text-xs"
            :data-testid="`replica-live-logs-${replica.inference_service_replica_id}`"
            @click="openLiveLogs(replica)"
          >
            <Activity class="h-3.5 w-3.5" />
            Live logs
          </DropdownMenuItem>
          <!-- Always drawn (DEVELOPMENT.md, UI: no conditional elements). A
               replica without a deployment log shows the item disabled, with
               an info icon saying why; the icon takes the pointer back from
               the disabled item so its explanation can be read. -->
          <DropdownMenuItem
            class="cursor-pointer text-xs"
            :data-testid="`replica-console-log-${replica.inference_service_replica_id}`"
            :disabled="!replica.console_log_stream_id"
            @click="openConsoleLog(replica)"
          >
            <SquareTerminal class="h-3.5 w-3.5" />
            Deployment log
            <Tooltip v-if="!replica.console_log_stream_id">
              <TooltipTrigger as-child>
                <span
                  class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                  :aria-label="NO_DEPLOYMENT_LOG_REASON"
                  :data-testid="`replica-console-log-unavailable-${replica.inference_service_replica_id}`"
                >
                  <Info class="h-3.5 w-3.5" />
                </span>
              </TooltipTrigger>
              <TooltipContent class="max-w-xs">{{ NO_DEPLOYMENT_LOG_REASON }}</TooltipContent>
            </Tooltip>
          </DropdownMenuItem>
          <!-- The replica's error reports: the Error reports page, opened filtered by
               this replica's id. Always drawn; disabled with its reason only for a
               replica without an id, which the control plane never sends. -->
          <DropdownMenuItem
            as-child
            class="cursor-pointer text-xs"
            :data-testid="`replica-error-reports-${replica.inference_service_replica_id}`"
            :disabled="!replica.inference_service_replica_id"
          >
            <router-link :to="replicaErrorReportsPath(replica)">
              <FileWarning class="h-3.5 w-3.5" />
              Error reports
              <Tooltip v-if="!replica.inference_service_replica_id">
                <TooltipTrigger as-child>
                  <span
                    class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                    :aria-label="NO_REPLICA_ID_REASON"
                  >
                    <Info class="h-3.5 w-3.5" />
                  </span>
                </TooltipTrigger>
                <TooltipContent class="max-w-xs">{{ NO_REPLICA_ID_REASON }}</TooltipContent>
              </Tooltip>
            </router-link>
          </DropdownMenuItem>
          <DropdownMenuSeparator />
          <!-- Restart and Undeploy stay drawn on a replica that was undeployed and
               is stopping; they are disabled, with an info icon saying why. -->
          <DropdownMenuItem
            class="cursor-pointer text-xs"
            :data-testid="`replica-restart-${replica.inference_service_replica_id}`"
            :disabled="busyReplicaId !== null || replica.removal_requested_at !== null"
            @click="ask('restart', replica)"
          >
            <RotateCw class="h-3.5 w-3.5" />
            Restart
            <Tooltip v-if="replica.removal_requested_at !== null">
              <TooltipTrigger as-child>
                <span
                  class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                  :aria-label="REPLICA_UNDEPLOYED_REASON"
                  :data-testid="`replica-restart-unavailable-${replica.inference_service_replica_id}`"
                >
                  <Info class="h-3.5 w-3.5" />
                </span>
              </TooltipTrigger>
              <TooltipContent class="max-w-xs">{{ REPLICA_UNDEPLOYED_REASON }}</TooltipContent>
            </Tooltip>
          </DropdownMenuItem>
          <DropdownMenuItem
            class="cursor-pointer text-xs text-destructive focus:text-destructive"
            :data-testid="`replica-undeploy-${replica.inference_service_replica_id}`"
            :disabled="busyReplicaId !== null || replica.removal_requested_at !== null"
            @click="ask('undeploy', replica)"
          >
            <PackageX class="h-3.5 w-3.5" />
            Undeploy
            <Tooltip v-if="replica.removal_requested_at !== null">
              <TooltipTrigger as-child>
                <span
                  class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                  :aria-label="REPLICA_UNDEPLOYED_REASON"
                  :data-testid="`replica-undeploy-unavailable-${replica.inference_service_replica_id}`"
                >
                  <Info class="h-3.5 w-3.5" />
                </span>
              </TooltipTrigger>
              <TooltipContent class="max-w-xs">{{ REPLICA_UNDEPLOYED_REASON }}</TooltipContent>
            </Tooltip>
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <ModelLogoTile
        :logo-url="profileDisplayOf(replica)?.logo_url ?? null"
        :alt="deployProfileName(replica)"
        size="lg"
      />
      <div class="min-w-0 w-full space-y-1.5">
        <div class="flex min-w-0 flex-wrap items-center gap-2 pr-7">
          <DeployProfileMention
            class="truncate text-sm font-medium"
            :model-catalog-id="replica.model_catalog_id"
            :deploy-profile-path="replica.deploy_profile_path"
            :display-name="deployProfileName(replica)"
          />
          <span
            v-if="profileDisplayOf(replica)?.subtitle"
            :data-testid="`replica-deploy-profile-subtitle-${replica.inference_service_replica_id}`"
            class="truncate text-sm text-muted-foreground"
          >{{ profileDisplayOf(replica)?.subtitle }}</span>
        </div>
        <!-- The replica's state on its own line under its name: its phase, whether
             it is retrying, whether the API gateway serves it, and Retry when failed. -->
        <div
          class="flex min-w-0 flex-wrap items-center gap-2"
          :data-testid="`replica-badges-${replica.inference_service_replica_id}`"
        >
          <span
            class="inline-flex items-center gap-1 whitespace-nowrap rounded-full px-2 py-0.5 text-xs font-medium"
            :class="describeInferenceServiceReplicaPhase(replica.phase).pillClass"
          >
            <Loader2
              v-if="describeInferenceServiceReplicaPhase(replica.phase).inProgress"
              class="h-3 w-3 animate-spin"
            />
            {{ describeInferenceServiceReplicaPhase(replica.phase).label }}
            <!-- The failure, whole, behind the pill's alert icon (DEVELOPMENT.md, UI:
                 compact inline, depth in a dialog): the complete sanitized failure
                 text, the container's last log output, and the error report line,
                 always drawn -- the id of the report the inference node wrote for
                 exactly this failure, or N/A when the failure carries none. -->
            <InfoHint
              v-if="inferenceServiceReplicaErrorMessage(replica)"
              tone="alert"
              :title="`${deployProfileName(replica)}: ${replica.error_headline ?? describeInferenceServiceReplicaPhase(replica.phase).label}`"
              :text="inferenceServiceReplicaErrorMessage(replica)!"
              :data-testid="`replica-error-open-${replica.inference_service_replica_id}`"
            >
              <div class="space-y-2">
                <p
                  :data-testid="`replica-error-${replica.inference_service_replica_id}`"
                  class="whitespace-pre-wrap break-words"
                >{{ inferenceServiceReplicaErrorMessage(replica) }}</p>
                <pre
                  v-if="inferenceServiceReplicaLogOutput(replica) !== null"
                  :data-testid="`replica-error-log-output-${replica.inference_service_replica_id}`"
                  class="max-h-64 overflow-auto whitespace-pre-wrap break-words rounded bg-foreground/[0.04] px-2 py-1.5 font-mono text-[11px] leading-snug text-foreground/80"
                >{{ inferenceServiceReplicaLogOutput(replica) }}</pre>
                <!-- A failure that mentions GPU memory takes the operator straight to
                     what is holding it: the GPU process view for this node. -->
                <DialogClose
                  v-if="isGpuMemoryFailure(replica) || mentionsGpuMemory(inferenceServiceReplicaErrorMessage(replica)) || mentionsGpuMemory(inferenceServiceReplicaLogOutput(replica))"
                  as-child
                >
                  <button
                    class="inline-flex items-center gap-1 rounded border px-1.5 py-0.5 text-xs text-foreground transition-colors hover:bg-accent"
                    data-testid="replica-view-gpu-processes"
                    @click="gpuProcessesOpen = true"
                  >View GPU processes</button>
                </DialogClose>
                <p class="text-xs" :data-testid="`replica-error-report-${replica.inference_service_replica_id}`">
                  Error report ID:
                  <!-- Short form linking to the report, and a copy of the complete id:
                       the id is what an operator sends to support. -->
                  <ShortUuid
                    v-if="inferenceServiceReplicaErrorReportId(replica) !== null"
                    :uuid="inferenceServiceReplicaErrorReportId(replica)!"
                    :to="errorReportDetailPath(inferenceServiceReplicaErrorReportId(replica)!)"
                    :link-title="`Error report ${inferenceServiceReplicaErrorReportId(replica)}: an error report was generated for this failure; open it, or copy the id and send it to support`"
                  />
                  <span
                    v-else
                    class="font-mono"
                    title="No error report id was recorded with this failure"
                  >N/A</span>
                </p>
                <p
                  v-if="replica.error?.code"
                  class="text-xs text-muted-foreground"
                  :data-testid="`replica-error-code-${replica.inference_service_replica_id}`"
                >Code: <code class="select-text font-mono">{{ replica.error.code }}</code></p>
              </div>
            </InfoHint>
          </span>
          <!-- Why, in a few words, bold beside the pill: operators scan this line, not
               the message behind the icon. The control plane's words for the failure's
               code (control_plane/replica_reasons.py). -->
          <span
            v-if="replica.error_headline !== null && inferenceServiceReplicaErrorMessage(replica)"
            class="inline-flex items-center gap-1 text-sm font-semibold"
            :class="hasInferenceServiceReplicaFailed(replica) ? 'text-destructive' : 'text-amber-700 dark:text-amber-500'"
            :data-testid="`replica-error-headline-${replica.inference_service_replica_id}`"
          >
            <AlertTriangle class="h-3.5 w-3.5 flex-shrink-0" aria-hidden="true" />
            {{ replica.error_headline }}
          </span>
          <span
            v-if="isRetrying(replica)"
            class="whitespace-nowrap rounded-full bg-muted px-2 py-0.5 text-xs text-muted-foreground"
          >Retrying...</span>
          <!-- Where the replica is on its way to serving: the control plane's deploy
               stage, the same one the APIs page counts, with its reason on the info
               icon. Preparing and Starting are expected work, not a warning; amber is
               kept for a replica that should serve and does not. It is not the
               containers' state or their health check, which the Containers list
               below states as such. The "API:" prefix tells it apart from the phase
               pill beside it: "Running" there and "API: Starting" here are two facts,
               the inference node's and the API gateway's. -->
          <span
            class="inline-flex items-center gap-1 whitespace-nowrap rounded-full px-2 py-0.5 text-xs font-medium"
            :class="describeDeployStage(replica.deploy_stage).pillClass"
            :data-testid="`replica-deploy-stage-${replica.inference_service_replica_id}`"
          >API: {{ describeDeployStage(replica.deploy_stage).label }}<Tooltip>
              <TooltipTrigger as-child>
                <button
                  type="button"
                  class="inline-flex transition-colors hover:text-foreground"
                  :aria-label="deployStageExplanation(replica)"
                  :data-testid="`replica-deploy-stage-reason-${replica.inference_service_replica_id}`"
                >
                  <Info class="h-3 w-3" />
                </button>
              </TooltipTrigger>
              <TooltipContent class="max-w-xs">{{ deployStageExplanation(replica) }}</TooltipContent>
            </Tooltip></span>
          <!-- The API gateway's refusal of the replica's route: the fact inline,
               the gateway's complete reason behind the icon. -->
          <span
            v-if="replica.inference_gateway_route?.error?.message"
            class="inline-flex items-center gap-1 whitespace-nowrap text-xs font-medium text-destructive"
            :data-testid="`replica-gateway-error-${replica.inference_service_replica_id}`"
          >
            Route rejected
            <InfoHint
              tone="alert"
              :title="`${deployProfileName(replica)}: route rejected by the API gateway`"
              :text="replica.inference_gateway_route.error.message"
              :data-testid="`replica-gateway-error-open-${replica.inference_service_replica_id}`"
            />
          </span>
          <!-- The control plane's refusal of the last Retry, kept until Retry is
               pressed again; the toast already faded by the time an operator looks
               back. The complete reason is behind the icon. -->
          <span
            v-if="retryErrorMessage(replica)"
            class="inline-flex items-center gap-1 whitespace-nowrap text-xs font-medium text-destructive"
            :data-testid="`replica-retry-error-${replica.inference_service_replica_id}`"
          >
            Retry refused
            <InfoHint
              tone="alert"
              :title="`${deployProfileName(replica)}: retry refused`"
              :text="retryErrorMessage(replica)!"
              :data-testid="`replica-retry-error-open-${replica.inference_service_replica_id}`"
            />
          </span>
          <Button
            v-if="hasInferenceServiceReplicaFailed(replica)"
            variant="outline"
            size="xs"
            class="ml-auto flex-shrink-0"
            :data-testid="`replica-retry-${replica.inference_service_replica_id}`"
            :disabled="busyReplicaId !== null"
            @click="retry(replica)"
          >Retry</Button>
        </div>

        <!-- The control plane's short line for the replica's phase, drawn while the
             inference node reports a detail line for it; the detail itself (the
             dependency wait with every missing artifact, the health check error) is
             the stage reason behind the info icon on the API pill. A failure's reason
             is behind the alert icon on the phase pill, whole and with its error
             report, so no line is drawn for it. -->
        <div
          v-if="replica.status_message && !inferenceServiceReplicaErrorMessage(replica)"
          :data-testid="`replica-status-message-${replica.inference_service_replica_id}`"
          class="text-xs text-muted-foreground"
        >{{ replica.status_summary }}</div>

        <!-- The deploy's progress on its way to Running: the control plane
             answers a number only then (null once the model runs, is stopped or
             failed, and while the progress is not known), and the phases stay. -->
        <div v-if="replica.progress_percent !== null" class="h-1 w-full overflow-hidden rounded-[1px] bg-secondary">
          <div
            class="h-full rounded-[1px] bg-primary transition-all"
            :data-testid="`replica-progress-${replica.inference_service_replica_id}`"
            :style="{ width: `${replica.progress_percent}%` }"
          />
        </div>

        <!-- The inference service's and the replica's ids, always drawn: several
             services can be made from one deploy profile, and one service runs
             several replicas, so the profile name alone never says which one a
             button acts on. Short form with the complete id copied, as GPU UUIDs. -->
        <div
          class="flex flex-wrap items-center gap-x-4 gap-y-0.5 text-xs text-muted-foreground"
          :data-testid="`replica-ids-${replica.inference_service_replica_id}`"
        >
          <span
            class="inline-flex items-center gap-1"
            :data-testid="`replica-service-id-${replica.inference_service_replica_id}`"
          >Service ID: <ShortUuid :uuid="replica.inference_service_id" /></span>
          <span
            class="inline-flex items-center gap-1"
            :data-testid="`replica-replica-id-${replica.inference_service_replica_id}`"
          >Replica ID: <ShortUuid :uuid="replica.inference_service_replica_id" /></span>
        </div>

        <div v-if="replica.routing_model_id" class="text-xs text-muted-foreground">
          API routing id: <code class="font-mono font-medium text-foreground">{{ replica.routing_model_id }}</code>
          <CopyButton class="ml-1" :value="replica.routing_model_id" label="the API routing id" />
        </div>

        <!-- Two lists under their own headings, so each line carries only its facts. -->
        <div
          v-if="replica.desired_gpu_allocations.length > 0"
          class="space-y-0.5 text-xs text-muted-foreground"
          :data-testid="`replica-gpus-${replica.inference_service_replica_id}`"
        >
          <div class="font-medium text-foreground">GPUs</div>
          <ul class="space-y-0.5">
            <li
              v-for="gpu in gpuLines(replica)"
              :key="gpu.gpuUuid"
              class="flex min-w-0 items-center gap-2"
              :data-testid="`replica-gpu-${gpu.gpuUuid}`"
            >
              <ShortUuid :uuid="gpu.gpuUuid" />
              <span
                class="inline-flex items-center gap-1 whitespace-nowrap"
                :data-testid="`replica-gpu-vram-${replica.inference_service_replica_id}-${gpu.gpuUuid}`"
              >
                <span>VRAM:</span>
                <!-- Values bright and words muted, as the Machine tab's GPU memory line
                     reads; the total stays muted. -->
                <span v-if="gpu.usedBytes !== null">
                  <span :class="gpu.usedAboveAllocated ? 'text-amber-600' : 'text-foreground'">{{ formatMemorySize(gpu.usedBytes) }}</span> used
                </span>
                <span v-else class="inline-flex items-center gap-1">
                  <span><span class="text-foreground">?</span> used</span>
                  <Tooltip>
                    <TooltipTrigger as-child>
                      <button
                        type="button"
                        class="text-muted-foreground transition-colors hover:text-foreground"
                        aria-label="Not measured yet"
                        data-testid="replica-gpu-vram-not-measured"
                      >
                        <Info class="h-3 w-3" />
                      </button>
                    </TooltipTrigger>
                    <TooltipContent>Not measured yet</TooltipContent>
                  </Tooltip>
                </span>
                <span>/ <span class="text-foreground">{{ formatMemorySize(gpu.allocatedBytes) }}</span> allocated</span>
                <span>/ {{ gpu.capacityBytes !== null ? formatMemorySize(gpu.capacityBytes) : 'N/A' }} total</span>
                <Tooltip v-if="gpu.usedAboveAllocated || gpu.engineLimitBytes === null">
                  <TooltipTrigger as-child>
                    <button
                      type="button"
                      class="text-amber-600 transition-colors hover:text-foreground"
                      :aria-label="gpu.usedAboveAllocated ? 'Uses more than it allocated' : 'Allocation not enforced'"
                      :data-testid="`replica-gpu-vram-warning-${gpu.gpuUuid}`"
                    >
                      <AlertTriangle class="h-3 w-3" />
                    </button>
                  </TooltipTrigger>
                  <TooltipContent class="max-w-xs">
                    {{ gpu.usedAboveAllocated
                      ? 'This replica uses more GPU memory than it allocated, so other replicas on this GPU may run out of memory.'
                      : 'Allocated, not enforced by this engine: it sets no GPU memory limit of its own and may use more.' }}
                  </TooltipContent>
                </Tooltip>
              </span>
            </li>
          </ul>
        </div>

        <div
          v-if="replica.containers.length > 0"
          class="space-y-0.5 text-xs text-muted-foreground"
          :data-testid="`replica-containers-${replica.inference_service_replica_id}`"
        >
          <div class="font-medium text-foreground">Containers</div>
          <ul class="space-y-0.5">
            <!-- One line per container: its status, uptime, CPU and memory. The rest of what
                 the control plane joined onto it (the health check's answer or why
                 it stopped, its image, its ports) opens from the info icon. -->
            <li
              v-for="container in replica.containers"
              :key="container.name"
              class="flex items-center gap-1"
              :data-testid="`replica-container-${replica.inference_service_replica_id}-${container.name}`"
            >
              <span data-testid="replica-container-status">
                {{ describeContainerStatus(container) }}<template v-if="container.started_at && container.state === 'CONTAINER_STATE_RUNNING'"> · <span
                  :title="`Started ${new Date(container.started_at).toLocaleString()}`"
                  data-testid="replica-container-uptime"
                >up {{ formatUptime(container.started_at) }}</span></template>
              </span>
              <!-- Its CPU (share of the whole machine) and the memory it uses now,
                   on the same line; always drawn, N/A until the first samples. -->
              <span
                class="whitespace-nowrap tabular-nums"
                :title="containerUsageTitle(replica, container.name)"
                :data-testid="`replica-container-usage-${replica.inference_service_replica_id}-${container.name}`"
              >· CPU <span class="text-foreground">{{ latestCpuLabel(replica, container.name) }}</span>
                · RAM <span class="text-foreground">{{ latestMemoryLabel(replica, container.name) }}</span> used</span>
              <button
                type="button"
                class="text-muted-foreground transition-colors hover:text-foreground"
                :aria-label="`Details of container ${container.name}`"
                :title="`Details of container ${container.name}`"
                data-testid="replica-container-details"
                @click="containerDetailsTarget = { inferenceServiceReplicaId: replica.inference_service_replica_id, containerName: container.name }"
              >
                <Info class="h-3 w-3" />
              </button>
            </li>
          </ul>
        </div>

        <!-- Ports no reported container publishes (a direct-process engine's port):
             still shown, so no address the node reported goes missing. -->
        <div
          v-if="replica.port_allocations_without_container.length > 0"
          class="space-y-0.5 text-xs text-muted-foreground"
          :data-testid="`replica-ports-${replica.inference_service_replica_id}`"
        >
          <div class="font-medium text-foreground">Ports</div>
          <PublishedPortLine
            v-for="port in replica.port_allocations_without_container"
            :key="`${port.container_port}/${port.protocol}`"
            class="pl-3"
            :port="port"
          />
        </div>

        <!-- The env files the replica runs with, in plan order, at the version it was
             pinned to. A newer version reaches it only on a restart or a redeploy, so a
             pin behind the newest says so; a pinned version that was deleted says that
             too, because the replica cannot start with it again. -->
        <div
          v-for="pinned in replica.pinned_env_files"
          :key="pinned.position"
          :data-testid="`replica-env-file-${replica.inference_service_replica_id}-${pinned.position}`"
          class="flex min-w-0 flex-wrap items-center gap-2 text-xs text-muted-foreground"
        >
          <span class="font-mono">{{ pinned.env_file_name_as_rendered }}</span>
          <span :data-testid="`replica-env-file-usage-${replica.inference_service_replica_id}-${pinned.position}`">
            {{ pinned.container_path === null ? 'variables' : `mounted at ${pinned.container_path}` }}
          </span>
          <span>version {{ pinned.env_file_version_number }}</span>
          <span
            class="truncate font-mono"
            :title="`SHA-256 ${pinned.env_file_sha256}`"
          >{{ pinned.env_file_sha256.slice(0, 12) }}</span>
          <span
            v-if="pinned.env_file_version_deleted"
            class="whitespace-nowrap rounded-full border border-destructive/50 px-2 py-0.5 text-destructive"
            :title="pinnedEnvFileRemovedTitle(pinned)"
          >removed</span>
          <span
            v-else-if="pinned.behind_newest_env_file_version"
            class="whitespace-nowrap rounded-full border border-amber-500/50 px-2 py-0.5 text-amber-700 dark:text-amber-400"
            :title="`Version ${pinned.newest_env_file_version_number} of ${pinned.env_file_name} is newer; restart the replica to use it.`"
          >behind</span>
        </div>
      </div>
    </div>

    <div
      v-if="liveStats.inferenceServiceInventory === null"
      class="flex items-center gap-1 text-xs text-muted-foreground"
    >
      <Loader2 class="h-3 w-3 animate-spin" />
      <span>Loading deployed models...</span>
    </div>

    <!-- Nothing deployed: the same empty box as the cached lists, with the way to
         deploy one. -->
    <div
      v-else-if="replicas.length === 0"
      class="rounded border border-border/90 p-4 text-xs text-muted-foreground"
      data-testid="deployed-models-none"
    >
      None.
      <router-link
        :to="{ name: RouteNames.Models }"
        class="underline underline-offset-2 hover:text-foreground"
      >Deploy a model</router-link>
    </div>

    <!-- The deploy's console log, live, in a large dialog. The panel mounts
         with the dialog and owns its subscription through the composable's
         refcount, so closing the dialog ends the subscription. The stream id
         and the name are captured when it opens, so the log stays readable if
         the replica leaves the snapshot while the operator reads it. -->
    <!-- One large dialog for both logs of a replica: the deployment log (a
         finished or running deployment's stream, read from its archive once
         the live window is gone) and the live logs (the running model's output,
         followed while the dialog is open; closing it stops the follow). -->
    <Dialog :open="consoleLogTarget !== null" @update:open="(open: boolean) => { if (!open) consoleLogTarget = null }">
      <DialogContent
        v-if="consoleLogTarget !== null"
        class="flex h-[85vh] max-w-[min(1400px,95vw)] flex-col"
      >
        <Button
          variant="ghost"
          size="icon-sm"
          class="absolute right-4 top-4"
          data-testid="replica-console-log-close"
          title="Close"
          aria-label="Close"
          @click="consoleLogTarget = null"
        >
          <X class="h-4 w-4" />
        </Button>
        <DialogHeader>
          <DialogTitle class="pr-8">
            {{ consoleLogTarget.kind === 'live' ? 'Live logs' : 'Deployment log' }}: {{ consoleLogTarget.name }}
          </DialogTitle>
          <DialogDescription v-if="consoleLogTarget.kind === 'live'">
            The model's recent output, then new output as it happens, while this window is
            open. Closing it stops following.
          </DialogDescription>
          <DialogDescription v-else>
            The containers' output from their start until the deployment finished
            (running, failed or stopped). For the model's output while it serves, open
            Live logs.
          </DialogDescription>
        </DialogHeader>
        <ReplicaLiveLogPanel
          v-if="consoleLogTarget.kind === 'live'"
          :key="`live-${consoleLogTarget.inferenceServiceReplicaId}`"
          :inference-service-replica-id="consoleLogTarget.inferenceServiceReplicaId"
          height-class="h-[calc(85vh-9rem)]"
        />
        <ConsoleLogPanel
          v-else
          :key="consoleLogTarget.consoleLogStreamId"
          class="min-h-0 flex-1"
          :console-log-stream-id="consoleLogTarget.consoleLogStreamId"
          title="Deployment log"
          height-class="h-[calc(85vh-9rem)]"
          :archived="true"
          :show-header="true"
        />
      </DialogContent>
    </Dialog>

    <ContainerDetailsDialog
      :container="containerDetails"
      :inference-node-id="inferenceNodeId"
      :inference-service-replica-id="containerDetailsTarget?.inferenceServiceReplicaId ?? null"
      @close="containerDetailsTarget = null"
    />

    <Dialog :open="pendingAction !== null" @update:open="(open: boolean) => { if (!open) closeDialog() }">
      <DialogContent v-if="pendingAction !== null">
        <DialogHeader>
          <DialogTitle>
            {{ pendingAction.kind === 'undeploy' ? 'Undeploy' : 'Restart' }} one replica of
            {{ deployProfileName(pendingAction.replica) }}
          </DialogTitle>
          <!-- Always drawn: which service this acts on, whatever else was made from
               the same deploy profile. -->
          <DialogDescription data-testid="replica-action-service-id">
            This is inference service {{ pendingAction.replica.inference_service_id }}. Other
            services made from the same deploy profile are not touched.
          </DialogDescription>
          <DialogDescription data-testid="replica-action-scope">{{ pendingActionScope }}</DialogDescription>
          <DialogDescription v-if="pendingAction.kind === 'undeploy'">
            Its GPUs are freed. Downloaded model weights are kept.
          </DialogDescription>
          <DialogDescription v-else>
            It loads the weights into GPU memory once more and answers no request until then.
          </DialogDescription>
        </DialogHeader>

        <!-- The control plane's refusal is a complete operator-facing sentence; it is
             shown whole and selectable, and the dialog stays open behind it. -->
        <p
          v-if="dialogErrorMessage !== null"
          data-testid="replica-action-error"
          class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
        >{{ dialogErrorMessage }}</p>

        <DialogFooter>
          <Button variant="outline" :disabled="busyReplicaId !== null" @click="closeDialog">
            Cancel
          </Button>
          <Button
            data-testid="replica-action-confirm"
            :variant="pendingAction.kind === 'undeploy' ? 'destructive' : 'default'"
            :disabled="busyReplicaId !== null"
            @click="confirm"
          >
            {{ pendingAction.kind === 'undeploy' ? 'Undeploy' : 'Restart' }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>

<!-- The GPU process view, opened from a failed replica's error message when it
     mentions GPU memory -- the operator sees what holds the VRAM. -->
<ComputeDeviceProcessesDialog
  v-model:open="gpuProcessesOpen"
  :node-name="inferenceNodeId"
  :inference-node-id="inferenceNodeId"
/>
</template>

<script setup lang="ts">
import DeployProfileMention from '@/components/DeployProfileMention.vue'
/**
 * The inference service replicas of one inference node, as its server card shows them.
 *
 * Everything rendered here comes from the `inference_service_inventory` channel, which
 * the hosting page subscribes to; this component reads the store and never fetches.
 * The three actions are the command endpoints, and each acts on the card's replica alone:
 * Undeploy removes it and leaves the model weights, Restart asks the node to start its
 * containers again, Retry attempts a failed replica once more. The service's other
 * replicas, on this server or another, are not touched.
 *
 * Retry needs its own affordance because the reported phase and error stay as they
 * were until the node reports back: the request is remembered per replica together
 * with the phase and observation time it was made against, and the "Retrying..." label
 * clears as soon as either changes.
 */
import { computed, ref, watch } from 'vue'
import { toast } from 'vue-sonner'
import { Activity, AlertTriangle, FileWarning, Info, Loader2, MoreHorizontal, PackageX, RotateCw, SquareTerminal, X } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import ConsoleLogPanel from '@/components/ConsoleLogPanel.vue'
import ContainerDetailsDialog from '@/components/ContainerDetailsDialog.vue'
import ReplicaLiveLogPanel from '@/components/ReplicaLiveLogPanel.vue'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import ModelLogoTile from '@/components/ModelLogoTile.vue'
import PublishedPortLine from '@/components/PublishedPortLine.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import InfoHint from '@/components/InfoHint.vue'
import { DialogClose } from 'reka-ui'
import CopyButton from '@/components/CopyButton.vue'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import {
  useLiveStatsStore,
  type InferenceServiceReplicaView,
  type ContainerUsageHistory,
  type PinnedEnvFileView,
} from '@/stores/liveStats'
import { errorReportDetailPath, errorReportsListPath } from '@/utils/errorReports'
import { deploymentsOf, describeReplicaAction } from '@/utils/deployments'
import { describeDeployStage } from '@/utils/deployStages'
import { RouteNames } from '@/router/route-names'
import { showFailureToast } from '@/utils/error'
import { formatMemorySize } from '@/utils/formatSize'
import { formatEta } from '@/utils/modelArtifactPhases'
import {
  describeContainerStatus,
  describeInferenceServiceReplicaPhase,
  hasInferenceServiceReplicaFailed,
  inferenceServiceReplicaLogOutput,
  inferenceServiceReplicaErrorMessage,
  inferenceServiceReplicaErrorReportId,
  inferenceServiceReplicasOnInferenceNode,
} from '@/utils/inferenceServiceReplicaPhases'
import ComputeDeviceProcessesDialog from '@/components/ComputeDeviceProcessesDialog.vue'
import { deployProfileKey, type DeployProfileDisplay } from '@/utils/modelCatalogDeployProfiles'
import {
  restartInferenceServiceReplicas,
  retryInferenceServiceReplicas,
  undeployInferenceServiceReplicas,
} from '@/utils/inferenceServiceCommands'

const props = defineProps<{
  inferenceNodeId: string
  /** Deploy profile name, subtitle and logo (the marker's display block) per
   * `deployProfileKey(model_catalog_id, deploy_profile_path)`, from the shared deploy
   * profile list. A profile missing from it falls back to its path. */
  deployProfilesById: Record<string, Pick<DeployProfileDisplay, 'name' | 'subtitle' | 'logo_url'>>
}>()

/** A replica's profile as the list shows it, by its catalog and its path: a catalog and
 * its draft share paths. */
function profileDisplayOf(
  replica: InferenceServiceReplicaView,
): Pick<DeployProfileDisplay, 'name' | 'subtitle' | 'logo_url'> | undefined {
  if (replica.model_catalog_id === null) return undefined
  return props.deployProfilesById[deployProfileKey(replica.model_catalog_id, replica.deploy_profile_path)]
}

const liveStats = useLiveStatsStore()

/** Whether the GPU process view is open (opened from a failed replica's error). */
const gpuProcessesOpen = ref(false)

/** Whether an error message is about GPU memory -- the actionable's trigger. */
/** The failure codes that are about GPU memory: the replica ran out of it, or it was
 * not freed in time. */
const GPU_MEMORY_FAILURE_CODES = new Set([
  'inference-service-replica-gpu-out-of-memory',
  'gpu-vram-drain-timeout',
])

function isGpuMemoryFailure(replica: InferenceServiceReplicaView): boolean {
  return GPU_MEMORY_FAILURE_CODES.has(replica.error?.code ?? '')
}

function mentionsGpuMemory(message: string | null | undefined): boolean {
  if (!message) return false
  const lowered = message.toLowerCase()
  return lowered.includes('vram') || lowered.includes('gib') || lowered.includes('gpu')
}

const replicas = computed(() =>
  inferenceServiceReplicasOnInferenceNode(
    liveStats.inferenceServiceInventory,
    props.inferenceNodeId,
  ),
)

function deployProfileName(replica: InferenceServiceReplicaView): string {
  return profileDisplayOf(replica)?.name ?? replica.deploy_profile_path
}

/** The stage's info text: the control plane's reason, whole; a serving replica has
 * no reason, so the text says what Serving means. */
function deployStageExplanation(replica: InferenceServiceReplicaView): string {
  return replica.deploy_stage_reason
    ?? 'Clients reach this model through the API gateway. The same state the APIs page counts.'
}

/** Each GPU's memory capacity by UUID, from the control plane's VRAM ledger for this
 * node, which reads it from the node's hardware inventory. */
const gpuCapacityBytesByUuid = computed(() => {
  const ledger = liveStats.inferenceServiceInventory
    ?.inference_nodes_by_id[props.inferenceNodeId]?.gpu_vram_by_uuid ?? {}
  return new Map(Object.values(ledger).map((gpu) => [gpu.gpu_uuid, gpu.total_vram_bytes]))
})

/** One line per GPU the replica holds: the VRAM it is measured using there, the VRAM it
 * allocated there at deploy, and the GPU's capacity
 * (`VRAM: 61 GiB used / 84 GiB allocated / 96 GiB total`). The control plane joined the
 * measured use onto the booking and judged whether it exceeds it; a `null` use renders
 * as `?` with the reason on hover.
 */
function gpuLines(replica: InferenceServiceReplicaView) {
  return replica.desired_gpu_allocations.map((desired) => ({
    gpuUuid: desired.gpu_uuid,
    usedBytes: desired.vram_used_bytes,
    allocatedBytes: desired.vram_allocated_bytes,
    engineLimitBytes: desired.vram_engine_limit_bytes,
    usedAboveAllocated: desired.vram_used_above_allocated,
    capacityBytes: gpuCapacityBytesByUuid.value.get(desired.gpu_uuid) ?? null,
  }))
}

/** One container's usage window from the Servers page's usage feed; null until it
 * arrives or while the container has no samples yet. */
function containerUsage(replica: InferenceServiceReplicaView, containerName: string): ContainerUsageHistory | null {
  const node = liveStats.inferenceNodeUsageHistory?.inference_nodes_by_id[props.inferenceNodeId]
  return node?.containers.find(
    (entry) => entry.inference_service_replica_id === replica.inference_service_replica_id
      && entry.container_name === containerName,
  ) ?? null
}
function latestCpuLabel(replica: InferenceServiceReplicaView, containerName: string): string {
  const points = containerUsage(replica, containerName)?.cpu_utilization_percent ?? []
  return points.length > 0 ? `${Math.round(points[points.length - 1]!.value)}%` : 'N/A'
}
function latestMemoryLabel(replica: InferenceServiceReplicaView, containerName: string): string {
  const points = containerUsage(replica, containerName)?.memory_used_bytes ?? []
  return points.length > 0 ? formatMemorySize(points[points.length - 1]!.value) : 'N/A'
}
function containerUsageTitle(replica: InferenceServiceReplicaView, containerName: string): string {
  const limit = containerUsage(replica, containerName)?.memory_limit_bytes ?? null
  return 'CPU as a share of the whole machine, like the server\'s own CPU. RAM is the memory '
    + 'the container uses now. '
    + (limit === null ? 'No memory limit is set.' : `Its memory limit is ${formatMemorySize(limit)}.`)
}

/** Which container's details dialog is open, by replica id and container name rather
 * than a copy of the container: the dialog reads the live snapshot, so what it shows
 * keeps up with the inference node's reports while it is open, and it closes itself
 * when the container leaves the snapshot.
 */
const containerDetailsTarget = ref<{ inferenceServiceReplicaId: string; containerName: string } | null>(null)
const containerDetails = computed(() => {
  const target = containerDetailsTarget.value
  if (target === null) return null
  const replica = replicas.value.find(
    (candidate) => candidate.inference_service_replica_id === target.inferenceServiceReplicaId,
  )
  return replica?.containers.find((container) => container.name === target.containerName) ?? null
})

/** How long a container has run, from the start time the inference node reported:
 * `3h 12m`. Recomputed whenever the inventory pushes, which is often enough for a
 * figure shown to the minute.
 */
function formatUptime(startedAt: string): string {
  const started = Date.parse(startedAt)
  if (Number.isNaN(started)) return startedAt
  return formatEta(Math.max(0, Math.floor((Date.now() - started) / 1000)))
}

// What the replica looked like when Retry was pressed, per replica id.
const pendingRetries = ref<Record<string, { phase: string; observedAt: string | null }>>({})

// Stale entries are pruned here, on the snapshot changing, rather than from
// `isRetrying` itself: a template expression must stay a pure read, never a write.
watch(replicas, (currentReplicas) => {
  const byReplicaId = new Map(
    currentReplicas.map((replica) => [replica.inference_service_replica_id, replica]),
  )
  for (const replicaId of Object.keys(pendingRetries.value)) {
    const replica = byReplicaId.get(replicaId)
    const pending = pendingRetries.value[replicaId]
    if (
      replica === undefined
      || pending.phase !== replica.phase
      || pending.observedAt !== replica.observed_at
    ) {
      delete pendingRetries.value[replicaId]
    }
  }
})

function isRetrying(replica: InferenceServiceReplicaView): boolean {
  const pending = pendingRetries.value[replica.inference_service_replica_id]
  if (pending === undefined) return false
  if (pending.phase !== replica.phase || pending.observedAt !== replica.observed_at) {
    return false
  }
  return true
}

// Why the Deployment log item is disabled. The inference node names a
// replica's deployment log only for deployments it ran itself since it last
// started, and only for models that run in containers.
const NO_DEPLOYMENT_LOG_REASON =
  'No deployment log for this model: the inference node records one only for container models it deployed since it last restarted. Restart the model to record a new one.'

// Why Error reports is disabled: a replica without an id names nothing to filter by.
/** Why Restart and Undeploy are disabled on a replica that was undeployed. */
const REPLICA_UNDEPLOYED_REASON =
  'This replica was undeployed and the inference node is stopping it. It leaves this list '
  + 'when the stop is done.'

const NO_REPLICA_ID_REASON =
  'This model has no replica id yet, so its error reports cannot be listed. Open Error reports from the menu and filter by inference node instead.'

function replicaErrorReportsPath(replica: InferenceServiceReplicaView): string {
  if (!replica.inference_service_replica_id) return errorReportsListPath({})
  return errorReportsListPath({ inference_service_replica_id: replica.inference_service_replica_id })
}

// The log open in the dialog. Captured at open time, not looked up from the
// snapshot: the operator reading a failed deploy's output is mid-diagnosis,
// and the channel's pushes must not close it.
type ConsoleLogTarget =
  | { kind: 'deployment'; consoleLogStreamId: string; name: string }
  | { kind: 'live'; inferenceServiceReplicaId: string; name: string }
const consoleLogTarget = ref<ConsoleLogTarget | null>(null)
function openConsoleLog(replica: InferenceServiceReplicaView): void {
  if (!replica.console_log_stream_id) return
  consoleLogTarget.value = {
    kind: 'deployment',
    consoleLogStreamId: replica.console_log_stream_id,
    name: deployProfileName(replica),
  }
}
function openLiveLogs(replica: InferenceServiceReplicaView): void {
  consoleLogTarget.value = {
    kind: 'live',
    inferenceServiceReplicaId: replica.inference_service_replica_id,
    name: deployProfileName(replica),
  }
}

const busyReplicaId = ref<string | null>(null)
const pendingAction = ref<{ kind: 'undeploy' | 'restart'; replica: InferenceServiceReplicaView } | null>(null)
/** What the confirmation does to this replica and what its service keeps, on every server. */
const pendingActionScope = computed(() => {
  const action = pendingAction.value
  const snapshot = liveStats.inferenceServiceInventory
  if (action === null || snapshot === null) return ''
  return describeReplicaAction(
    action.kind, deploymentsOf(snapshot), [action.replica.inference_service_replica_id],
  ).join(' ')
})
// The control plane's refusal of the open dialog's last confirm, shown inline; a
// toast alone does not stay around long enough to read and copy at leisure.
const dialogErrorMessage = ref<string | null>(null)
// The control plane's refusal of the last Retry, per replica id.
const retryErrorsByReplicaId = ref<Record<string, string>>({})

function ask(kind: 'undeploy' | 'restart', replica: InferenceServiceReplicaView): void {
  pendingAction.value = { kind, replica }
  dialogErrorMessage.value = null
}

function closeDialog(): void {
  pendingAction.value = null
  dialogErrorMessage.value = null
}

function retryErrorMessage(replica: InferenceServiceReplicaView): string | null {
  return retryErrorsByReplicaId.value[replica.inference_service_replica_id] ?? null
}

/** Shows the complete sanitized reason as a toast and returns it, so a caller can
 * also keep it next to the control that was pressed. Skips the toast when the error
 * report interceptor already showed one for this exact failure -- a second toast
 * for the same 500 would tell the operator nothing new, only twice.
 */
function reportFailure(title: string, error: unknown, fallback: string): string {
  return showFailureToast(title, error, fallback)
}

async function retry(replica: InferenceServiceReplicaView): Promise<void> {
  const replicaId = replica.inference_service_replica_id
  busyReplicaId.value = replicaId
  const { [replicaId]: _removed, ...rest } = retryErrorsByReplicaId.value
  retryErrorsByReplicaId.value = rest
  try {
    await retryInferenceServiceReplicas([replicaId])
    pendingRetries.value = {
      ...pendingRetries.value,
      [replicaId]: {
        phase: replica.phase,
        observedAt: replica.observed_at,
      },
    }
    toast.success(`Retrying ${deployProfileName(replica)}`)
  } catch (error: unknown) {
    retryErrorsByReplicaId.value = {
      ...retryErrorsByReplicaId.value,
      [replicaId]: reportFailure(
        `Retry failed for ${deployProfileName(replica)}`,
        error,
        'The control plane did not accept the retry request',
      ),
    }
  } finally {
    busyReplicaId.value = null
  }
}

async function confirm(): Promise<void> {
  const action = pendingAction.value
  if (action === null) return
  const { kind, replica } = action
  dialogErrorMessage.value = null
  busyReplicaId.value = replica.inference_service_replica_id
  try {
    if (kind === 'undeploy') {
      await undeployInferenceServiceReplicas([replica.inference_service_replica_id])
      toast.success(`Undeploying one replica of ${deployProfileName(replica)}`, {
        description: 'The downloaded model weights stay on the inference node.',
      })
    } else {
      await restartInferenceServiceReplicas([replica.inference_service_replica_id])
      toast.success(`Restarting one replica of ${deployProfileName(replica)}`)
    }
    pendingAction.value = null
  } catch (error: unknown) {
    dialogErrorMessage.value = reportFailure(
      `${kind === 'undeploy' ? 'Undeploy' : 'Restart'} failed for ${deployProfileName(replica)}`,
      error,
      `The control plane did not accept the ${kind} request`,
    )
  } finally {
    busyReplicaId.value = null
  }
}

function pinnedEnvFileRemovedTitle(pinned: PinnedEnvFileView): string {
  const next =
    pinned.newest_env_file_version_number === null
      ? `Save a new version of ${pinned.env_file_name} under Configuration → Env files, then restart the replica.`
      : `Restart the replica to use version ${pinned.newest_env_file_version_number}.`
  return `Version ${pinned.env_file_version_number} of ${pinned.env_file_name} was deleted; the replica cannot start with it again. ${next}`
}
</script>
