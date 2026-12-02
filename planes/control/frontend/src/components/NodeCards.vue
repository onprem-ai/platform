<template>
  <div class="space-y-4">
    <!-- Header -->
    <div class="flex justify-between items-center">
      <div class="flex items-center gap-2">
        <Server class="h-[22px] w-[22px] text-muted-foreground" />
        <h1 class="text-2xl font-semibold">AI Server Fleet</h1>
      </div>
      <div class="flex items-center gap-2">
        <!-- The name search: keeps the servers whose name (nickname or hostname)
             contains the text; kept in the address as ?search=. -->
        <div class="relative">
          <!-- Above the input: in the dark theme the input's backdrop blur paints it
               over earlier elements, so the icon needs its own layer. -->
          <Search class="pointer-events-none absolute left-2 top-1/2 z-10 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
          <input
            v-model="nodeSearch"
            type="text"
            placeholder="Search servers..."
            aria-label="Search servers by name"
            class="h-8 w-48 rounded-md border border-input bg-card shadow-card pl-7 pr-2 text-xs dark:bg-background/40 dark:backdrop-blur-sm placeholder:text-muted-foreground focus:outline-none focus:ring-1 focus:ring-ring"
            data-testid="servers-search"
          />
        </div>
        <!-- The tab strip, in the header before the page menu: one control for
             every server card below. A tab shows its panel in every card at
             once; the arrow after the tabs collapses and expands them. -->
        <Tabs
          :model-value="detailTab || undefined"
          @update:model-value="(value) => setDetailTab(String(value))"
        >
          <TabsList class="gap-1" data-testid="servers-detail-tabs">
            <TabsTrigger value="work" data-testid="tab-work">
              Work
            </TabsTrigger>
            <TabsTrigger value="load" data-testid="tab-load">
              Load
            </TabsTrigger>
            <TabsTrigger value="machine" data-testid="tab-machine">
              Machine
            </TabsTrigger>
            <TabsTrigger value="config" data-testid="tab-config">
              Config
            </TabsTrigger>
            <!-- Collapse and expand, always drawn: an up arrow while a tab is
                 open hides every card's details, a down arrow while they are
                 hidden opens the tab that was open last. -->
            <button
              type="button"
              class="inline-flex h-full shrink-0 items-center justify-center rounded-[5px] px-3 text-sm font-medium text-muted-foreground transition-colors hover:text-foreground"
              :aria-label="detailTab ? 'Hide the server details' : 'Show the server details'"
              :title="detailTab ? 'Hide the server details' : 'Show the server details'"
              :aria-expanded="detailTab !== ''"
              data-testid="servers-detail-toggle"
              @click="toggleDetails"
            >
              <ChevronUp v-if="detailTab" class="h-3.5 w-3.5" data-testid="servers-detail-toggle-up" />
              <ChevronDown v-else class="h-3.5 w-3.5" data-testid="servers-detail-toggle-down" />
            </button>
          </TabsList>
        </Tabs>
        <!-- The page menu: what is one step away from the fleet, such as the
             removed inference nodes. -->
        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <button
              type="button"
              class="control inline-flex h-8 items-center justify-center px-2"
              title="More options"
              aria-label="More options"
              data-testid="servers-page-menu"
            >
              <Menu class="h-4 w-4" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="min-w-[180px]">
            <DropdownMenuItem
              class="cursor-pointer text-xs"
              data-testid="menu-add-inference-node"
              @click="onAddNode"
            >
              <Plus class="h-3.5 w-3.5" />
              Add inference node
            </DropdownMenuItem>
            <DropdownMenuItem
              class="cursor-pointer text-xs"
              data-testid="list-removed-inference-nodes"
              @click="removedNodesDialogOpen = true"
            >
              List removed nodes
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </div>

    <div
      v-if="error || storageError"
      class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    >
      <ApiFailureMessage v-if="error" :failure="error" />
      <div v-if="storageError">{{ storageError }}</div>
    </div>

    <div v-if="loading && nodes.length === 0" class="text-center py-8 text-muted-foreground">
      Loading nodes...
    </div>

    <div v-else-if="nodes.length === 0" class="text-center py-8 text-muted-foreground">
      No inference nodes are connected to the control plane yet.
    </div>

    <!-- Node cards stacked vertically. Each card sits inside its own error
         boundary: a card this page cannot draw (a snapshot that lacks a
         required field the release reads, as when the control plane and this
         page are on different versions) fails that one card, which says why
         in its own place, and the rest of the list keeps drawing. The page
         draws no summary counts of its own, so nothing outside the cards can
         throw over one bad snapshot. -->
    <div
      v-else-if="visibleNodes.length === 0"
      class="text-center py-8 text-muted-foreground"
      data-testid="servers-search-no-match"
    >
      No server name contains "{{ nodeSearch.trim() }}".
    </div>

    <div v-if="visibleNodes.length > 0" class="flex flex-col gap-4">
      <NodeCardErrorBoundary
        v-for="node in visibleNodes"
        :key="node.inference_node_id"
        :inference-node-id="node.inference_node_id"
        :inference-node-display-name="node.display_name"
      >
        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <Button
              variant="ghost"
              size="icon"
              class="absolute right-4 top-4 z-10"
              :title="`Actions for ${node.display_name}`"
              :aria-label="`Actions for ${node.display_name}`"
            >
              <MoreHorizontal class="h-4 w-4" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="min-w-[180px]">
            <DropdownMenuItem
              class="cursor-pointer text-xs"
              :disabled="!node.hardware_inventory"
              @click="openHardwareDetails(node)"
            >
              Hardware details
            </DropdownMenuItem>
            <!-- Available to every signed-in operator: reading who holds a GPU is
                 diagnosis, and the refusal to stop anything is the inference node's to
                 make, not this menu's. Stopping stays administrator-only. -->
            <DropdownMenuItem
              class="cursor-pointer text-xs"
              @click="openGpuProcesses(node)"
            >
              GPU processes
            </DropdownMenuItem>
            <template v-if="auth.can('inference-nodes:write')">
              <DropdownMenuSeparator />
              <DropdownMenuItem
                class="cursor-pointer text-xs"
                data-testid="software-update-menu-item"
                @click="softwareUpdateNode = node"
              >
                Software update…
              </DropdownMenuItem>
              <DropdownMenuItem
                class="cursor-pointer text-xs"
                data-testid="restart-menu-item"
                @click="restartNode(node)"
              >
                Restart service…
              </DropdownMenuItem>
              <!-- Both drawn always; the one that does not apply now is disabled
                   with the control plane's reason behind its info icon. -->
              <DropdownMenuItem
                class="cursor-pointer text-xs"
                :data-testid="`maintenance-start-${node.inference_node_id}`"
                :disabled="node.maintenance_display.start_unavailable_reason !== null || maintenanceCommandNodeIds.has(node.inference_node_id)"
                @click="openMaintenanceDialog(node)"
              >
                Start maintenance…
                <Tooltip v-if="node.maintenance_display.start_unavailable_reason !== null">
                  <TooltipTrigger as-child>
                    <span
                      class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                      :aria-label="node.maintenance_display.start_unavailable_reason"
                      :data-testid="`maintenance-start-unavailable-${node.inference_node_id}`"
                    ><Info class="h-3.5 w-3.5" /></span>
                  </TooltipTrigger>
                  <TooltipContent class="max-w-xs">{{ node.maintenance_display.start_unavailable_reason }}</TooltipContent>
                </Tooltip>
              </DropdownMenuItem>
              <DropdownMenuItem
                class="cursor-pointer text-xs"
                :data-testid="`maintenance-end-${node.inference_node_id}`"
                :disabled="node.maintenance_display.end_unavailable_reason !== null || maintenanceCommandNodeIds.has(node.inference_node_id)"
                @click="endMaintenance(node)"
              >
                End maintenance
                <Tooltip v-if="node.maintenance_display.end_unavailable_reason !== null">
                  <TooltipTrigger as-child>
                    <span
                      class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                      :aria-label="node.maintenance_display.end_unavailable_reason"
                      :data-testid="`maintenance-end-unavailable-${node.inference_node_id}`"
                    ><Info class="h-3.5 w-3.5" /></span>
                  </TooltipTrigger>
                  <TooltipContent class="max-w-xs">{{ node.maintenance_display.end_unavailable_reason }}</TooltipContent>
                </Tooltip>
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <DropdownMenuItem
                class="cursor-pointer text-xs text-destructive focus:text-destructive"
                @click="removeNode(node)"
              >
                Remove
              </DropdownMenuItem>
            </template>
          </DropdownMenuContent>
        </DropdownMenu>

        <!-- The card's Tabs root holds only the panels: the page's tab strip
             above every card is their single control, one state for all. -->
        <Tabs
          :model-value="detailTab || undefined"
          :unmount-on-hide="false"
        >
        <CardHeader class="pb-4">
          <!-- The server's identity: the machine's image, the platform logo
                beside its hostname and its status; an error line appears
                when something is failing. The page's tab strip above the
                cards controls the detail body. -->
           <div class="flex items-center justify-center" :class="cardColumnGapClass">
             <div class="flex shrink-0 items-center">
               <img
                 :src="deviceImageForNode(node).src"
                 :alt="deviceImageForNode(node).alt"
                 class="h-[104px] w-auto max-w-[360px] rounded-md object-contain object-left"
               />
             </div>

             <div class="mx-6 min-w-0 space-y-4">
                 <CardItem>
                   <div class="min-w-0" :data-testid="`node-identity-${node.inference_node_id}`">
                     <!-- The node's name as the control plane derives it (its
                          nickname, or the hostname it reports), the same name every
                          other page shows; the id is only ever a key.
                          The operating system's logo sits beside it as the
                          platform cue, rendered only when the node reported
                          an operating system we have a logo for. -->
                     <div class="flex flex-wrap items-center gap-3">
                       <img
                         v-if="osLogoForNode(node)"
                         :src="osLogoForNode(node)!.src"
                         :alt="`${osLogoForNode(node)!.alt} logo`"
                         class="mr-1 h-9 w-9 shrink-0 object-contain"
                         :class="osLogoForNode(node)!.className"
                       >
                       <CardTitle class="truncate text-4xl font-semibold tracking-tight">{{ node.display_name }}</CardTitle>
                       <!-- Always drawn; for an operator who is not an administrator it is
                            disabled and says why. -->
                       <Button
                         variant="ghost"
                         size="icon"
                         class="-ml-2 h-7 w-7 shrink-0 text-muted-foreground"
                         :disabled="!auth.can('inference-nodes:write')"
                         :title="auth.can('inference-nodes:write') ? `Edit the nickname of ${node.display_name}` : 'Changing a nickname needs the permission inference-nodes:write (the Administrator role)'"
                         :aria-label="`Edit the nickname of ${node.display_name}`"
                         :data-testid="`node-nickname-edit-${node.inference_node_id}`"
                         @click="openNicknameDialog(node)"
                       ><Pencil class="h-4 w-4" /></Button>
                       <!-- The connection badge; its info icon opens each connection with
                            its state and reason, the same box as the machine tab's. -->
                       <span
                         class="ml-4 inline-flex items-center gap-1 rounded-full border py-1 pl-2.5 pr-1 text-xs font-medium"
                         :class="nodeStatusClass(node)"
                         :title="nodeStatusTitle(node)"
                         :data-testid="`node-status-${node.inference_node_id}`"
                       >
                         <span>{{ nodeStatusLabel(node) }}</span>
                         <button
                           type="button"
                           class="inline-flex h-4 w-4 items-center justify-center rounded-full opacity-70 hover:opacity-100 focus:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                           :title="`The connections of ${node.display_name}`"
                           :aria-label="`The connections of ${node.display_name}`"
                           :data-testid="`node-connectivity-info-${node.inference_node_id}`"
                           @click="connectivityDialogNode = node"
                         ><Info class="h-3.5 w-3.5" /></button>
                       </span>
                       <!-- The node's maintenance as a badge beside the connection badge,
                            while the node is entering or in it, the update_required
                            badge's pattern (a conditional element the human approved,
                            docs/architecture/inference-node-maintenance.md). The control
                            plane's sentence says why, who asked, until when, and what
                            comes back. -->
                       <span
                         v-if="node.maintenance_display.in_maintenance"
                         class="inline-flex items-center gap-1 rounded-full border px-2.5 py-1 text-xs font-medium"
                         :class="MAINTENANCE_BADGE_CLASS"
                         :title="node.maintenance_display.message"
                         :data-testid="`node-maintenance-${node.inference_node_id}`"
                       >
                         <Wrench class="h-3.5 w-3.5" aria-hidden="true" />
                         <span>{{ node.maintenance_display.label }}</span>
                         <!-- The grace period's countdown, ticking from the deadline the
                              node reported: the one value the page counts itself, as
                              the download retry countdown does. -->
                         <span
                           v-if="maintenanceCountdown(node) !== null"
                           class="tabular-nums"
                           :data-testid="`node-maintenance-countdown-${node.inference_node_id}`"
                         >· stops work in {{ maintenanceCountdown(node) }}</span>
                         <span class="sr-only">: {{ node.maintenance_display.message }}</span>
                       </span>
                       <!-- A maintenance command on its way to this node: a spinner beside
                            the connection badge until the node answers. -->
                       <Loader2
                         v-if="maintenanceCommandNodeIds.has(node.inference_node_id)"
                         class="h-4 w-4 animate-spin text-muted-foreground"
                         aria-label="Waiting for the inference node to answer the maintenance command"
                         :data-testid="`maintenance-command-pending-${node.inference_node_id}`"
                       />
                       <!-- The update_required state as a badge beside the connection
                            badge: the node's software is too old for this control plane.
                            The badge opens the control plane's sentence with the next
                            step; one this release expects and the snapshot does not
                            carry renders as the page's absence marker. -->
                       <span
                         v-if="node.update_required"
                         class="inline-flex"
                         :data-testid="`update-required-${node.inference_node_id}`"
                       >
                         <Dialog>
                           <DialogTrigger as-child>
                             <button
                               type="button"
                               class="inline-flex cursor-pointer items-center gap-1 rounded-full border border-destructive/40 bg-destructive/10 px-2.5 py-1 text-xs font-medium text-destructive hover:bg-destructive/15 focus:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                               :data-testid="`update-required-open-${node.inference_node_id}`"
                             >
                               <AlertTriangle class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                               <span>Update required</span>
                             </button>
                           </DialogTrigger>
                           <DialogContent class="max-w-xl">
                             <DialogHeader>
                               <DialogTitle class="flex items-center gap-2 leading-snug">
                                 <AlertTriangle class="h-5 w-5 shrink-0 text-destructive" aria-hidden="true" />
                                 {{ node.display_name }}: update required
                               </DialogTitle>
                               <DialogDescription
                                 class="mt-2 select-text whitespace-pre-wrap break-words text-sm text-foreground"
                                 :data-testid="`update-required-reason-${node.inference_node_id}`"
                               >
                                 {{ node.update_required_reason ?? 'N/A' }}
                               </DialogDescription>
                             </DialogHeader>
                           </DialogContent>
                         </Dialog>
                       </span>
                     </div>

                    <!-- What is wrong with the node, one short line each: the fact
                         inline, and the control plane's complete sentence with its
                         error report behind the line's icon, in a dialog (DEVELOPMENT.md,
                         UI: compact inline, depth in a dialog). Each line is drawn only
                         while its subject exists; one failure never hides another. -->
                    <div
                      v-if="nodeProblemCount(node) > 0"
                      class="mt-3 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs font-medium"
                      :data-testid="`node-problems-${node.inference_node_id}`"
                    >
                      <!-- A connection a software update explains: the restart the
                           operator asked for, or the update that did not bring the node
                           back. For a failed update the error report line is always
                           drawn, with the report to open or N/A. -->
                      <span
                        v-if="nodeUpdateConnection(node)"
                        class="inline-flex items-center gap-1"
                        :class="node.operator_connection_status.status === 'update_failed'
                          ? 'text-destructive'
                          : 'text-sky-700 dark:text-sky-300'"
                        :data-testid="`node-update-connection-${node.inference_node_id}`"
                      >
                        {{ node.operator_connection_status.label }}
                        <InfoHint
                          :tone="node.operator_connection_status.status === 'update_failed' ? 'alert' : 'info'"
                          :title="`${node.display_name}: ${node.operator_connection_status.label}`"
                          :text="node.operator_connection_status.message"
                          :data-testid="`node-update-connection-open-${node.inference_node_id}`"
                        >
                          <div class="space-y-2" :data-testid="`node-update-connection-details-${node.inference_node_id}`">
                            <p class="whitespace-pre-wrap break-words">{{ node.operator_connection_status.message }}</p>
                            <p
                              v-if="node.operator_connection_status.status === 'update_failed'"
                              class="text-xs"
                              :data-testid="`node-update-error-report-${node.inference_node_id}`"
                            >
                              Error report ID:
                              <router-link
                                v-if="node.operator_connection_status.error_report_id"
                                :to="errorReportDetailPath(node.operator_connection_status.error_report_id)"
                                class="font-mono underline"
                              >{{ node.operator_connection_status.error_report_id }}</router-link>
                              <span v-else>N/A</span>
                            </p>
                          </div>
                        </InfoHint>
                      </span>
                      <!-- Why the node is not connected, when a failure ended its
                           connection. A refusal that wrote no report (a node newer than
                           the control plane) draws the report line with N/A. -->
                      <span
                        v-if="node.last_connection_failure"
                        class="inline-flex items-center gap-1 text-destructive"
                        :data-testid="`connection-failure-${node.inference_node_id}`"
                      >
                        Connection ended by a failure
                        <InfoHint
                          tone="alert"
                          :title="`${node.display_name}: connection ended by a failure`"
                          :text="node.last_connection_failure.message"
                          :data-testid="`connection-failure-open-${node.inference_node_id}`"
                        >
                          <div class="space-y-2" :data-testid="`connection-failure-details-${node.inference_node_id}`">
                            <p class="whitespace-pre-wrap break-words">{{ node.last_connection_failure.message }}</p>
                            <p class="text-xs" :data-testid="`connection-failure-report-${node.inference_node_id}`">
                              Error report ID:
                              <router-link
                                v-if="node.last_connection_failure.error_report_id"
                                :to="errorReportDetailPath(node.last_connection_failure.error_report_id)"
                                class="font-mono underline"
                              >{{ node.last_connection_failure.error_report_id }}</router-link>
                              <span v-else title="This refusal is resolved by an update and wrote no error report">N/A</span>
                            </p>
                          </div>
                        </InfoHint>
                      </span>
                      <!-- The GPU health monitor that should run and does not: the
                           exporter's own error rides in the reason, the next step names
                           the restart, and the report is one click away. -->
                      <span
                        v-if="node.gpu_health_monitoring_state === 'failed'"
                        class="inline-flex items-center gap-1 text-destructive"
                        :data-testid="`gpu-health-monitoring-failure-${node.inference_node_id}`"
                      >
                        GPU health monitoring failed
                        <InfoHint
                          tone="alert"
                          :title="`${node.display_name}: GPU health monitoring failed`"
                          :text="`${node.gpu_health_monitoring_failure_reason} Fix what it names and restart the inference node to retry.`"
                          :data-testid="`gpu-health-monitoring-failure-open-${node.inference_node_id}`"
                        >
                          <div class="space-y-2" :data-testid="`gpu-health-monitoring-failure-details-${node.inference_node_id}`">
                            <p class="whitespace-pre-wrap break-words">
                              {{ node.gpu_health_monitoring_failure_reason }} Fix what it names and
                              restart the inference node to retry.
                            </p>
                            <p class="text-xs">
                              Error report ID:
                              <router-link
                                v-if="node.gpu_health_monitoring_error_report_id"
                                :to="errorReportDetailPath(node.gpu_health_monitoring_error_report_id)"
                                class="font-mono underline"
                              >{{ node.gpu_health_monitoring_error_report_id }}</router-link>
                              <span v-else>N/A</span>
                            </p>
                          </div>
                        </InfoHint>
                      </span>
                      <!-- The node's own errors: the desired state it could not apply,
                           and its API gateway and metrics connections. Each is its own
                           line, so one never hides another. -->
                      <span
                        v-for="problem in nodeReportedErrors(node)"
                        :key="problem.key"
                        class="inline-flex items-center gap-1 text-destructive"
                        :data-testid="`node-reported-error-${problem.key}-${node.inference_node_id}`"
                      >
                        {{ problem.label }}
                        <InfoHint
                          tone="alert"
                          :title="`${node.display_name}: ${problem.label.toLowerCase()}`"
                          :text="problem.message"
                          :data-testid="`node-reported-error-${problem.key}-open-${node.inference_node_id}`"
                        />
                      </span>
                    </div>
                    <div
                      v-if="adoptionProposalOf(node)"
                      class="mt-3 rounded-md border border-primary/40 bg-primary/5 p-3 text-xs"
                      :data-testid="`adoption-proposal-${node.inference_node_id}`"
                    >
                      <template v-if="adoptionProposalOf(node)!.match_status === 'single_candidate'">
                        <div class="font-medium text-foreground">
                          This looks like the machine previously registered as
                          {{ adoptionProposalOf(node)!.candidates[0]?.display_name ?? 'an unnamed record' }}
                        </div>
                        <div class="mt-1 text-muted-foreground">
                          Matched on {{ adoptionTierWords(adoptionProposalOf(node)!.matched_tier) }}; that record was
                          last heard from {{ formatLastContact(adoptionProposalOf(node)!.candidates[0]?.last_contact_at) }}.
                          Use that record, so this machine's history stays under one id?
                        </div>
                        <div class="mt-2 flex flex-wrap gap-2">
                          <button
                            type="button"
                            class="inline-flex h-7 items-center justify-center rounded-md bg-primary px-3 text-xs font-medium text-primary-foreground transition-colors hover:bg-primary/90 disabled:pointer-events-none disabled:opacity-50"
                            :disabled="adoptionBusy"
                            :data-testid="`adoption-confirm-${node.inference_node_id}`"
                            @click="confirmAdoption(node)"
                          >
                            Use that record
                          </button>
                          <button
                            type="button"
                            class="inline-flex h-7 items-center justify-center rounded-md border border-input px-3 text-xs font-medium transition-colors hover:bg-accent hover:text-accent-foreground disabled:pointer-events-none disabled:opacity-50"
                            :disabled="adoptionBusy"
                            :data-testid="`adoption-decline-${node.inference_node_id}`"
                            @click="declineAdoption(node)"
                          >
                            Keep as a new machine
                          </button>
                        </div>
                      </template>
                      <template v-else>
                        <div class="font-medium text-foreground">
                          This machine's identity matches several records; none was picked for it
                        </div>
                        <div class="mt-1 text-muted-foreground">
                          Matched on {{ adoptionTierWords(adoptionProposalOf(node)!.matched_tier) }}:
                          {{ adoptionProposalOf(node)!.candidates.map((candidate) => candidate.display_name ?? candidate.inference_node_id).join(', ') }}.
                        </div>
                        <div class="mt-2 flex flex-wrap gap-2">
                          <button
                            type="button"
                            class="inline-flex h-7 items-center justify-center rounded-md border border-input px-3 text-xs font-medium transition-colors hover:bg-accent hover:text-accent-foreground disabled:pointer-events-none disabled:opacity-50"
                            :disabled="adoptionBusy"
                            :data-testid="`adoption-decline-${node.inference_node_id}`"
                            @click="declineAdoption(node)"
                          >
                            None of these
                          </button>
                        </div>
                      </template>
                      <ApiFailureMessage
                        v-if="adoptionErrorOf(node.inference_node_id) !== null"
                        :failure="adoptionErrorOf(node.inference_node_id)!"
                        class="mt-2 text-destructive"
                      />
                    </div>
                  </div>
                </CardItem>
              </div>
          </div>
        </CardHeader>

        <!-- The detail body: the page's tab strip is its single control; no tab is selected by default — the fleet page
             reads as a list of identity rows. Every panel is mounted and
             the unselected ones hidden (unmount-on-hide false, no value
             selected while closed), so the whole card stays one DOM the
             tests and the info dialogs can read without switching tabs
             first. -->
        <CardContent
          class="p-4 pt-0"
          :class="detailTab ? 'pb-4' : 'pb-0'"
          :data-testid="`node-card-body-${node.inference_node_id}`"
        >

            <!-- Load: how busy the machine is -- the last minutes of its CPU
                 and RAM, and of its GPUs' power with the GPU measure the chart's
                 menu picks (temperature, utilization, compute, memory
                 bandwidth), full width.
                 The charts are always drawn: a node with nothing measured
                 shows the charts' own "No data". -->
            <TabsContent value="load" :data-testid="`tab-panel-load-${node.inference_node_id}`">
              <div
                class="space-y-4"
                :data-testid="`node-usage-charts-${node.inference_node_id}`"
              >
                <div
                  v-if="usageHistoryError"
                  class="rounded-md border border-destructive/40 bg-destructive/10 p-3 text-xs text-destructive"
                  :data-testid="`node-usage-charts-error-${node.inference_node_id}`"
                >
                  {{ usageHistoryError }}
                </div>
                <Sparkline
                  :data="usageHistoryForNode(node)?.memory_utilization_percent ?? []"
                  :secondary-data="usageHistoryForNode(node)?.cpu_utilization_percent ?? []"
                  :x-domain="usageHistoryXDomain"
                  :data-step="usageHistoryStepSeconds"
                  :height="84"
                  :top-marker-interval-seconds="60"
                  variant="bar"
                  color="var(--muted-foreground)"
                  secondary-color="var(--foreground)"
                  secondary-line-curve="stepAfter"
                  :square-corners="true"
                  label="RAM"
                  secondary-label="CPU"
                  unit=" %"
                  :decimals="0"
                  :y-max="100"
                  :grid-lines="[25, 50, 75]"
                >
                  <!-- How far back every server's usage charts reach: one window
                       for the page, picked from any node's chart. -->
                  <template #actions>
                    <LiveChartWindowPicker
                      :window-minutes="usageWindowMinutes"
                      :window-minutes-choices="usageWindowMinutesChoices"
                      unavailable-reason="The usage charts are still loading."
                      :test-id="`usage-chart-window-${node.inference_node_id}`"
                      @select="(minutes: number) => emit('select-usage-window', minutes)"
                    />
                  </template>
                </Sparkline>
                <GpuUsageChart
                  :power-data="usageHistoryForNode(node)?.gpu_power_usage_watts ?? []"
                  :gpus="usageHistoryForNode(node)?.gpus ?? []"
                  :power-y-max="usageHistoryForNode(node)?.gpu_power_axis_maximum_watts ?? 100"
                  :x-domain="usageHistoryXDomain"
                  :data-step="usageHistoryStepSeconds"
                  :height="84"
                  :top-marker-interval-seconds="60"
                  :window-minutes="usageWindowMinutes"
                  :window-minutes-choices="usageWindowMinutesChoices"
                  :test-id="`gpu-chart-${node.inference_node_id}`"
                  @select-window="(minutes: number) => emit('select-usage-window', minutes)"
                />
              </div>
            </TabsContent>

            <!-- Models: the models on this node — the deployments on the
                 left, the storage they come from (model weights and
                 container images) on the right. -->
            <TabsContent value="work" :data-testid="`tab-panel-work-${node.inference_node_id}`">
              <div class="grid gap-4 lg:grid-cols-2">
                <div class="min-w-0 space-y-2">
                  <div class="text-sm font-semibold text-muted-foreground">Deployed models:</div>
                  <InferenceServiceReplicaList
                    :inference-node-id="node.inference_node_id"
                    :deploy-profiles-by-id="deployProfilesById"
                  />
                  <!-- The models whose downloads are all on this node, none of them
                       deployed here: ready to deploy without a download. The control
                       plane decides which; the section is always drawn. Styled as the
                       cached model weights and container images are: a title above one
                       card, one quiet line per model with its icon, hover marks it. -->
                  <div
                    class="space-y-2 pt-2"
                    :data-testid="`ready-to-deploy-${node.inference_node_id}`"
                  >
                    <div class="text-sm font-semibold text-muted-foreground">Cached models:</div>
                    <div class="rounded border border-border/90 p-4">
                      <div
                        v-if="readyToDeployOf(node.inference_node_id) === null"
                        class="text-xs text-muted-foreground"
                      >Loading...</div>
                      <div
                        v-else-if="readyToDeployOf(node.inference_node_id)!.length === 0"
                        class="text-xs text-muted-foreground"
                        :data-testid="`ready-to-deploy-none-${node.inference_node_id}`"
                      >None</div>
                      <div v-else class="-mx-2 flex flex-col">
                        <div
                          v-for="profile in readyToDeployOf(node.inference_node_id) ?? []"
                          :key="`${profile.model_catalog_id}/${profile.deploy_profile_path}`"
                          class="flex items-center gap-2 rounded-md px-2 py-0.5 transition-colors hover:bg-accent/50"
                          :data-testid="`ready-to-deploy-${node.inference_node_id}-${profile.deploy_profile_path}`"
                        >
                          <Brain
                            class="h-3.5 w-3.5 flex-shrink-0 text-muted-foreground"
                            aria-label="Model"
                          />
                          <DeployProfileMention
                            class="truncate text-sm text-muted-foreground"
                            :model-catalog-id="profile.model_catalog_id"
                            :deploy-profile-path="profile.deploy_profile_path"
                            :display-name="profile.deploy_profile_display_name"
                          />
                          <span class="min-w-0 flex-1 truncate text-xs text-muted-foreground/70">
                            {{ profile.deploy_profile_display_subtitle ?? '' }}
                          </span>
                          <!-- The same actions menu as a cached weight or image. -->
                          <DropdownMenu>
                            <DropdownMenuTrigger as-child>
                              <Button
                                variant="ghost"
                                size="icon-sm"
                                class="size-6 flex-shrink-0"
                                :title="`Actions for ${profile.deploy_profile_display_name ?? profile.deploy_profile_path}`"
                                :aria-label="`Actions for ${profile.deploy_profile_display_name ?? profile.deploy_profile_path}`"
                                :disabled="removingCachedModelKey === cachedModelKey(node.inference_node_id, profile)"
                                :data-testid="`ready-to-deploy-${node.inference_node_id}-${profile.deploy_profile_path}-actions`"
                              >
                                <RefreshCw
                                  v-if="removingCachedModelKey === cachedModelKey(node.inference_node_id, profile)"
                                  class="h-4 w-4 animate-spin"
                                />
                                <MoreHorizontal v-else class="h-4 w-4" />
                              </Button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent align="end" class="min-w-[160px]">
                              <DropdownMenuItem
                                class="cursor-pointer text-xs"
                                :data-testid="`ready-to-deploy-${node.inference_node_id}-${profile.deploy_profile_path}-deploy`"
                                @click="openDeployPage(profile)"
                              >
                                <Rocket class="h-3.5 w-3.5" />
                                Deploy
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                class="cursor-pointer text-xs text-destructive focus:text-destructive"
                                :data-testid="`ready-to-deploy-${node.inference_node_id}-${profile.deploy_profile_path}-delete`"
                                @click="deleteCachedModel(node, profile)"
                              >
                                <Trash2 class="h-3.5 w-3.5" />
                                Delete
                              </DropdownMenuItem>
                            </DropdownMenuContent>
                          </DropdownMenu>
                        </div>
                      </div>
                    </div>
                  </div>
                </div>

                

<div class="min-w-0 space-y-2">
                  <!-- Downloads on this inference node: model weights and
                       container images, active and downloaded. The panel
                       reads the shared store; InfrastructurePage owns the
                       `model_artifact_inventory` subscription. -->
                  <ModelArtifactsPanel
                    :inference-node-id="node.inference_node_id"
                  />
                </div>
              </div>
            </TabsContent>

            <!-- Machine: the machine itself and what runs on it -- the
                 hardware on the left (its system, processors, utilization,
                 the per-GPU cards, the vendor checks), the software on the
                 right (operating system, the node's own version,
                 connectivity, engines, container runtime). -->
            <TabsContent value="machine" :data-testid="`tab-panel-machine-${node.inference_node_id}`">
              <div class="grid gap-4 lg:grid-cols-2">
                <!-- Hardware: the machine itself -- the system product and its
                     processors, their load, the GPUs, and the GPU hardware
                     check. -->
                <div class="min-w-0 space-y-2" :data-testid="`machine-hardware-${node.inference_node_id}`">
                  <div class="text-sm font-semibold text-muted-foreground">Hardware:</div>
                  <div
                    v-if="node.hardware_inventory"
                   class="space-y-3 rounded-md border bg-muted/20 p-4"
                 >
                  <div>
                    <div class="text-sm font-semibold text-foreground">
                      {{ systemProductLabel(node) }}
                    </div>
                    <div class="mt-0.5 text-xs text-muted-foreground">
                      {{ systemSummaryLabel(node) }}
                    </div>
                  </div>

                  <div
                    v-for="processor in Object.values(node.hardware_inventory.processors_by_id)"
                    :key="processor.processor_id ?? `${processor.model}-${processor.architecture}`"
                    class="text-xs"
                  >
                    <div class="font-medium text-foreground">
                      {{ processor.display_name ?? processor.model ?? 'Processor' }}
                    </div>
                    <div class="text-muted-foreground">
                      {{ processorSummaryLabel(processor) }}
                    </div>
                  </div>

                </div>

                <div class="flex flex-wrap items-start gap-4 pt-2 text-xs text-muted-foreground">
                  <!-- CPU and RAM share one fixed width, so the boxes stay the
                       same size whatever the percentages read; the label is
                       muted and the value in the foreground colour. -->
                  <div class="w-56 shrink-0 space-y-1 rounded-md border p-3" :data-testid="`host-cpu-${node.inference_node_id}`">
                    <div class="flex items-baseline gap-2">
                      <span>CPU</span>
                      <span class="text-foreground" :data-testid="`host-cpu-value-${node.inference_node_id}`">{{ hostUtilizationLabel(node, 'cpu') }}</span>
                    </div>
                    <!-- The machine's CPUs as installed, from its inventory. -->
                    <div :data-testid="`host-cpu-counts-${node.inference_node_id}`">
                      <span class="text-foreground">{{ countLabel(node.hardware_inventory?.physical_cpu_core_count) }}</span> cores
                      · <span class="text-foreground">{{ countLabel(node.hardware_inventory?.logical_cpu_count) }}</span> threads
                    </div>
                  </div>
                  <div class="w-56 shrink-0 space-y-1 rounded-md border p-3" :data-testid="`host-ram-${node.inference_node_id}`">
                    <div class="flex items-baseline gap-2">
                      <span>RAM</span>
                      <span class="text-foreground" :data-testid="`host-ram-value-${node.inference_node_id}`">{{ hostUtilizationLabel(node, 'memory') }}</span>
                    </div>
                    <!-- In use now, of the total as installed; swap the same way. -->
                    <div :data-testid="`host-ram-used-${node.inference_node_id}`">
                      <span class="text-foreground">{{ memoryAmountLabel(telemetryForNode(node)?.host.memory_used_bytes) }}</span>
                      of {{ memoryAmountLabel(node.hardware_inventory?.memory_total_bytes) }}
                    </div>
                    <div :data-testid="`host-swap-${node.inference_node_id}`">
                      Swap <span class="text-foreground">{{ memoryAmountLabel(telemetryForNode(node)?.host.swap_used_bytes) }}</span>
                      of {{ memoryAmountLabel(node.hardware_inventory?.swap_total_bytes) }}
                    </div>
                    <!-- The host RAM ledger, as the control plane computed it: what the
                         node's replicas booked at deploy, what a deploy may still book
                         (overbooked when negative, as for GPU memory), and the largest
                         container memory limit with its verdict against the RAM. Always
                         drawn: a spinner until the control plane has answered. The why
                         and the per-replica figures open from the info icon. -->
                    <div class="flex items-center gap-1" :data-testid="`host-ram-allocated-${node.inference_node_id}`">
                      Allocated
                      <Loader2 v-if="hostRamFor(node) === undefined" class="h-3 w-3 animate-spin" aria-label="Waiting for the control plane" />
                      <span v-else class="text-foreground">{{ hostRamAllocatedLabel(hostRamFor(node)!) }}</span>
                    </div>
                    <div class="flex items-center gap-1" :data-testid="`host-ram-free-${node.inference_node_id}`">
                      Free to allocate
                      <Loader2 v-if="hostRamFor(node) === undefined" class="h-3 w-3 animate-spin" aria-label="Waiting for the control plane" />
                      <template v-else>
                        <AlertTriangle
                          v-if="hostRamOverbooked(hostRamFor(node)!)"
                          class="h-3 w-3 shrink-0 text-amber-700 dark:text-amber-400"
                          aria-hidden="true"
                        />
                        <span
                          :class="hostRamOverbooked(hostRamFor(node)!) ? 'text-amber-700 dark:text-amber-400' : 'text-foreground'"
                          :data-testid="`host-ram-free-value-${node.inference_node_id}`"
                        >{{ hostRamFreeLabel(hostRamFor(node)!) }}</span>
                        <InfoHint
                          :title="`${node.display_name}: host RAM`"
                          :text="hostRamSummary(node, hostRamFor(node)!)"
                          :data-testid="`host-ram-details-${node.inference_node_id}`"
                        >
                          <div class="space-y-2 text-sm" :data-testid="`host-ram-details-body-${node.inference_node_id}`">
                            <p>{{ hostRamSummary(node, hostRamFor(node)!) }}</p>
                            <p class="text-muted-foreground">
                              Each replica books its model's host RAM when it is deployed, and
                              keeps the booking until it is removed, also while it is stopped or
                              failed. Free to allocate is the RAM less, per replica, the larger of
                              its booking and its containers' memory. It is advice: a deploy that
                              does not fit goes ahead with a warning.
                            </p>
                            <p class="text-muted-foreground">
                              Not counted: RAM kept for the operating system and the platform,
                              memory other programs use, and memory the GPU driver maps for a
                              replica outside its container's accounting.
                            </p>
                            <ul class="space-y-1">
                              <li v-if="hostRamFor(node)!.replica_bookings.length === 0">No replica on this node.</li>
                              <li
                                v-for="booking in hostRamFor(node)!.replica_bookings"
                                :key="booking.inference_service_replica_id"
                                class="font-mono text-xs"
                              >{{ hostRamBookingLine(booking) }}</li>
                            </ul>
                          </div>
                        </InfoHint>
                      </template>
                    </div>
                    <div class="flex items-center gap-1" :data-testid="`host-ram-limit-${node.inference_node_id}`">
                      Container limit
                      <Loader2 v-if="hostRamFor(node) === undefined" class="h-3 w-3 animate-spin" aria-label="Waiting for the control plane" />
                      <template v-else>
                        <AlertTriangle
                          v-if="hostRamFor(node)!.container_memory_limit_above_total_host_ram"
                          class="h-3 w-3 shrink-0 text-amber-700 dark:text-amber-400"
                          aria-hidden="true"
                        />
                        <span
                          :class="hostRamFor(node)!.container_memory_limit_above_total_host_ram ? 'text-amber-700 dark:text-amber-400' : 'text-foreground'"
                          :title="hostRamLimitTitle(hostRamFor(node)!)"
                          :data-testid="`host-ram-limit-value-${node.inference_node_id}`"
                        >{{ hostRamLimitLabel(hostRamFor(node)!) }}</span>
                      </template>
                    </div>
                  </div>
                  <!-- Storage: one line per local filesystem, by the mount point
                       it is read by, with how full it is now; the device, the
                       type, the disk and every other mount point behind the
                       line's info icon. Always drawn: "N/A" when the node
                       reports no filesystems. A filesystem the node could not
                       measure says so in the box's muted grey, never 0%. -->
                  <div class="rounded-md border p-3" :data-testid="`storage-${node.inference_node_id}`">
                    <div>Storage</div>
                    <div v-if="storageLinesForNode(node).length === 0" class="mt-1">N/A</div>
                    <ul v-else class="mt-1 space-y-0.5">
                      <li
                        v-for="line in storageLinesForNode(node)"
                        :key="line.device"
                        class="flex items-center gap-2"
                        :data-testid="`storage-filesystem-${node.inference_node_id}-${line.mountPoint}`"
                      >
                        <span class="font-mono text-foreground" :title="line.mountPoint">{{ line.label }}</span>
                        <span
                          v-if="line.error === null"
                          :class="line.usedPercent !== null && line.usedPercent >= 90 ? 'text-amber-600 dark:text-amber-400' : ''"
                        >{{ line.usageLabel }}</span>
                        <span v-else>not measured</span>
                        <Tooltip>
                          <TooltipTrigger as-child>
                            <button
                              type="button"
                              class="inline-flex transition-colors hover:text-foreground"
                              :aria-label="`Details of ${line.label}`"
                              :data-testid="`storage-filesystem-info-${node.inference_node_id}-${line.mountPoint}`"
                            >
                              <Info class="h-3 w-3" />
                            </button>
                          </TooltipTrigger>
                          <TooltipContent class="max-w-sm">
                            <div class="space-y-0.5 text-xs">
                              <div v-for="detail in line.details" :key="detail">{{ detail }}</div>
                            </div>
                          </TooltipContent>
                        </Tooltip>
                      </li>
                    </ul>
                  </div>
                </div>
                <div v-if="gpuCardsForNode(node).length > 0" class="grid gap-3 pt-2">
                  <div
                    v-for="gpu in gpuCardsForNode(node)"
                    :key="gpu.computeDeviceId"
                    class="w-full rounded-md border p-4 text-xs"
                  >
                    <div class="flex min-w-0 items-center gap-8">
                      <div
                        class="flex h-32 w-32 shrink-0 items-center justify-center rounded-md"
                        :class="gpu.image ? '' : 'border border-dashed bg-muted/20'"
                      >
                        <img
                          v-if="gpu.image"
                          :src="gpu.image.src"
                          :alt="gpu.image.alt"
                          class="h-full w-full object-contain"
                        />
                      </div>
                      <div class="min-w-0 flex-1 space-y-2">
                        <div class="truncate font-medium text-foreground" :title="gpu.displayName">
                          {{ gpu.displayName }}
                        </div>
                        <div class="truncate text-muted-foreground" :title="gpu.hardwareSummary">
                          {{ gpu.hardwareSummary || 'N/A' }}
                        </div>
                        <div class="grid min-w-0 grid-cols-[max-content_minmax(0,1fr)] gap-x-3 gap-y-1 text-muted-foreground">
                          <span>ID</span>
                          <span class="truncate font-mono text-foreground" :title="gpu.deviceId">{{ gpu.deviceId }}</span>
                          <template v-if="gpu.computeCapability">
                            <span>Compute capability</span>
                            <span class="truncate text-foreground">{{ gpu.computeCapability }}</span>
                          </template>
                          <span>Memory</span>
                          <span
                            class="truncate text-muted-foreground"
                            :title="gpuMemoryLabel(gpu)"
                            :data-testid="`gpu-memory-${gpu.gpuUuid}`"
                          ><template v-for="(part, index) in gpuMemoryParts(gpu)" :key="part.label"><template v-if="index > 0"> / </template><span class="text-foreground">{{ part.value }}</span> {{ part.label }}</template></span>
                          <span>Hardware product</span>
                          <span
                            class="flex min-w-0 items-center gap-1 text-foreground"
                            :data-testid="`hardware-product-${gpu.gpuUuid}`"
                          >
                            <span class="truncate" :title="hardwareProductTitle(gpu)">{{ hardwareProductLabel(gpu) }}</span>
                            <Tooltip v-if="hardwareProductMismatches(gpu).length > 0">
                              <TooltipTrigger as-child>
                                <button
                                  type="button"
                                  class="text-amber-600 transition-colors hover:text-foreground"
                                  aria-label="Differs from the hardware catalog"
                                  :data-testid="`hardware-product-mismatch-${gpu.gpuUuid}`"
                                >
                                  <AlertTriangle class="h-3 w-3" />
                                </button>
                              </TooltipTrigger>
                              <TooltipContent class="max-w-xs whitespace-pre-line">{{ hardwareProductMismatches(gpu).join('\n\n') }}</TooltipContent>
                            </Tooltip>
                          </span>
                          <span>Free to allocate</span>
                          <span
                            class="truncate text-foreground"
                            :title="gpuFreeVramTitle(gpu)"
                            :data-testid="`gpu-free-vram-${gpu.gpuUuid}`"
                          >{{ gpuFreeVramLabel(gpu) }}</span>
                          <span>GPU utilization</span>
                          <span class="truncate text-foreground">{{ gpuUtilizationLabel(gpu) }}</span>
                          <span>Temperature</span>
                          <span class="truncate text-foreground">{{ gpuTemperatureLabel(gpu) }}</span>
                          <span>Power</span>
                          <span class="truncate text-foreground">{{ gpuPowerLabel(gpu) }}</span>
                          <!-- The GPU's limits and link, each always drawn: N/A when the
                               node did not report it. The hover title says what the
                               value means and why it can be absent. -->
                          <span>Power limit</span>
                          <span
                            class="truncate text-foreground"
                            :title="gpuPowerLimitTitle(gpu)"
                            :data-testid="`gpu-power-limit-${gpu.gpuUuid}`"
                          >{{ gpuPowerLimitLabel(gpu) }}</span>
                          <span>Memory temperature</span>
                          <span
                            class="truncate text-foreground"
                            title="The GPU memory's temperature, separate from the GPU chip's. HBM GPUs (H100, H200) report it; GDDR GPUs (RTX PRO 6000) do not."
                            :data-testid="`gpu-memory-temperature-${gpu.gpuUuid}`"
                          >{{ gpuMemoryTemperatureLabel(gpu) }}</span>
                          <span>Temperature limits</span>
                          <span
                            class="truncate text-foreground"
                            title="The GPU temperature at which the driver slows the GPU down, and the one at which it shuts the GPU off."
                            :data-testid="`gpu-temperature-limits-${gpu.gpuUuid}`"
                          >{{ gpuTemperatureLimitsLabel(gpu) }}</span>
                          <span>Fan</span>
                          <span
                            class="truncate text-foreground"
                            title="The fan speed the driver asks for. A passively cooled GPU has no fan of its own: the machine's fans cool it."
                            :data-testid="`gpu-fan-${gpu.gpuUuid}`"
                          >{{ gpuFanLabel(gpu) }}</span>
                          <span>Performance state</span>
                          <span
                            class="truncate text-foreground"
                            title="P0 is full performance; higher numbers are lower power states an idle GPU drops to."
                            :data-testid="`gpu-performance-state-${gpu.gpuUuid}`"
                          >{{ gpuPerformanceStateLabel(gpu) }}</span>
                          <span>PCIe link</span>
                          <span
                            class="truncate text-foreground"
                            title="The link's generation and width now, and at most. An idle GPU lowers its generation to save power, which is normal. A width below the maximum (x8 instead of x16) is not: check how the GPU is seated."
                            :data-testid="`gpu-pcie-link-${gpu.gpuUuid}`"
                          >{{ gpuPcieLinkLabel(gpu) }}</span>
                          <span>Maximum clocks</span>
                          <span
                            class="truncate text-foreground"
                            :data-testid="`gpu-maximum-clocks-${gpu.gpuUuid}`"
                          >{{ gpuMaximumClocksLabel(gpu) }}</span>
                          <span>VBIOS</span>
                          <span
                            class="truncate font-mono text-foreground"
                            :data-testid="`gpu-vbios-${gpu.gpuUuid}`"
                          >{{ gpu.inventoryDevice?.vbios_version ?? 'N/A' }}</span>
                          <!-- How the GPU is attached to the machine, each always
                               drawn: N/A when the node did not report it. -->
                          <span>Attached to</span>
                          <span
                            class="truncate text-foreground"
                            title="The NUMA nodes whose memory is closest to this GPU, and the CPUs closest to it. A process feeding the GPU runs best on these CPUs."
                            :data-testid="`gpu-numa-${gpu.gpuUuid}`"
                          >{{ gpuNumaLabel(gpu) }}</span>
                          <span>NVLink</span>
                          <span
                            class="truncate text-foreground"
                            title="The GPU's NVLink links, the ones active now, and where they lead. On NVSwitch boards (HGX) the fabric's state follows: a fabric not completed means no working NVLink."
                            :data-testid="`gpu-nvlink-${gpu.gpuUuid}`"
                          >{{ gpuNvlinkLabel(gpu) }}</span>
                          <span>IOMMU</span>
                          <span
                            class="truncate text-foreground"
                            :title="gpuIommuTitle"
                            :data-testid="`gpu-iommu-${gpu.gpuUuid}`"
                          >{{ gpu.inventoryDevice?.iommu_mode ? titleCaseIdentifier(gpu.inventoryDevice.iommu_mode) : 'N/A' }}</span>
                        </div>
                      </div>
                    </div>
                  </div>
                </div>
                <!-- How the GPUs connect to each other: one line per pair, the
                     details (each kind of direct copy, the NVLink links) behind its
                     info icon. Always drawn: N/A with fewer than two GPUs or when
                     the node reported none. -->
                <div
                  class="mt-3 rounded-md border p-3 text-xs"
                  :data-testid="`gpu-connections-${node.inference_node_id}`"
                >
                  <div class="text-foreground">GPU connections</div>
                  <div v-if="gpuPairConnectionsForNode(node).length === 0" class="mt-1 text-muted-foreground">N/A</div>
                  <ul v-else class="mt-1 space-y-0.5 text-muted-foreground">
                    <li
                      v-for="pair in gpuPairConnectionsForNode(node)"
                      :key="`${pair.compute_device_id_a}/${pair.compute_device_id_b}`"
                      class="flex flex-wrap items-center gap-x-2"
                      :data-testid="`gpu-connection-${pair.compute_device_id_a}-${pair.compute_device_id_b}`"
                    >
                      <span class="text-foreground">{{ gpuPairEndLabel(node, pair.compute_device_id_a) }} and {{ gpuPairEndLabel(node, pair.compute_device_id_b) }}</span>
                      <span>{{ gpuPairLabel(pair) }}</span>
                      <span>{{ gpuPairP2PLabel(pair) }}</span>
                      <InfoHint
                        :title="`${gpuPairEndLabel(node, pair.compute_device_id_a)} and ${gpuPairEndLabel(node, pair.compute_device_id_b)}`"
                        :text="`${gpuPairLabel(pair)}; ${gpuPairP2PLabel(pair)}`"
                        :data-testid="`gpu-connection-info-${pair.compute_device_id_a}-${pair.compute_device_id_b}`"
                      >
                        <dl class="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-3 gap-y-1 text-sm">
                          <dt class="text-muted-foreground">GPUs</dt>
                          <dd class="break-all font-mono">{{ pair.compute_device_id_a }}<br>{{ pair.compute_device_id_b }}</dd>
                          <dt class="text-muted-foreground">PCIe path</dt>
                          <dd>{{ pair.pcie_path ? (pciePathLabels[pair.pcie_path] ?? pair.pcie_path) : 'N/A' }}</dd>
                          <dt class="text-muted-foreground">NVLink between them</dt>
                          <dd>{{ pair.nvlink_direct_link_count ?? 'N/A' }} direct links, {{ pair.nvlink_through_nvswitch === null ? 'NVSwitch N/A' : pair.nvlink_through_nvswitch ? 'and through NVSwitch' : 'no NVSwitch' }}</dd>
                          <dt class="text-muted-foreground">Direct copies</dt>
                          <dd>read {{ pair.p2p_read ?? 'N/A' }}, write {{ pair.p2p_write ?? 'N/A' }}, atomics {{ pair.p2p_atomics ?? 'N/A' }}, over NVLink {{ pair.p2p_nvlink ?? 'N/A' }}, over PCIe {{ pair.p2p_pcie ?? 'N/A' }}</dd>
                        </dl>
                        <p class="mt-3 text-xs text-muted-foreground">
                          This is what the GPU driver reports. Inside a virtual machine it is the
                          hypervisor's layout, not the machine's. "ok" for direct copies is the
                          driver's view: with the IOMMU in translated mode, or PCI ACS on, copies
                          can still hang or slow down.
                        </p>
                      </InfoHint>
                    </li>
                  </ul>
                </div>

                <div
                  v-if="hardwareDetectionsReportedForNode(node)"
                  class="space-y-2 pt-2"
                  :data-testid="`hardware-capabilities-${node.inference_node_id}`"
                >
                  <!-- The hardware check: every vendor this node's platform
                       checked, one row each — detected with its mark and GPU
                       count, absent with a cross, a check that never
                       completed with its warning words. The detailed
                       capability blocks follow for the vendors that found
                       hardware; an absent vendor carries no capability
                       matrix because every capability would only repeat the
                       one reason (the reason itself opens from the row's
                       info icon). -->
                  <div
                    class="rounded-md border p-3 text-xs"
                    :data-testid="`hardware-check-${node.inference_node_id}`"
                  >
                    <div class="mb-2 font-medium text-foreground">GPU Hardware check:</div>
                    <div class="grid min-w-0 gap-x-3 gap-y-1">
                      <div
                        v-for="detection in hardwareCheckDetectionsForNode(node)"
                        :key="detection.provider_name"
                        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
                        :data-testid="`hardware-check-${detection.provider_name}-${node.inference_node_id}`"
                      >
                        <span class="text-muted-foreground">{{ hardwareProviderDisplayName(detection.provider_name) }}</span>
                        <span class="flex min-w-0 items-center gap-1.5">
                          <span
                            class="truncate font-medium"
                            :class="hardwareCheckMarkClass(detection)"
                            :title="hardwareCheckTitle(detection) || hardwareCheckMark(detection)"
                          >{{ hardwareCheckMark(detection) }}</span>
                           <!-- The details behind the mark: an info icon that
                                opens the node's own complete text — the exact
                                error, what was looked for, and the next step —
                                plus what the node ran and what came back, in a
                                dialog. Shown exactly when there is something
                                to read: a reason (every verdict but the
                                healthy one) or the record of what ran. -->
                          <button
                            v-if="hardwareCheckReasons(detection).length > 0 || detection.probe_evidence.length > 0"
                            class="shrink-0 text-muted-foreground/70 transition-colors hover:text-foreground"
                            :title="`Details for ${hardwareProviderDisplayName(detection.provider_name)}`"
                            :aria-label="`Details for ${hardwareProviderDisplayName(detection.provider_name)}`"
                            :data-testid="`hardware-check-info-${detection.provider_name}-${node.inference_node_id}`"
                            @click="openHardwareCheckInfo(detection)"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </button>
                        </span>
                      </div>
                    </div>
                  </div>
                  <div
                    v-for="detection in hardwareProvidersForNode(node)"
                    :key="detection.provider_name"
                    class="rounded-md border p-3 text-xs"
                    :data-testid="`hardware-provider-${detection.provider_name}-${node.inference_node_id}`"
                  >
                    <div class="flex min-w-0 items-center gap-1.5">
                      <div class="truncate font-medium text-foreground">
                        {{ hardwareProviderHeadline(detection) }}
                      </div>
                      <!-- The whole provider box's record: the reasons and
                           every check it ran — the NVML initialization, the
                           GPU enumeration, the shared Docker probe -- the
                           evidence behind the headline, the dependency
                           versions, and the devices alike. The dependency
                           rows share this one record: their versions come
                           from these reads, not from per-row probes, and
                           the modal says exactly whose record it is. -->
                      <button
                        v-if="detection.probe_evidence.length > 0 || hardwareCheckReasons(detection).length > 0"
                        class="shrink-0 text-muted-foreground/70 transition-colors hover:text-foreground"
                        :title="`Details for ${hardwareProviderDisplayName(detection.provider_name)}`"
                        :aria-label="`Details for ${hardwareProviderDisplayName(detection.provider_name)}`"
                        :data-testid="`hardware-provider-info-${detection.provider_name}-${node.inference_node_id}`"
                        @click="openHardwareCheckInfo(detection)"
                      >
                        <Info class="h-3.5 w-3.5" />
                      </button>
                    </div>
                    <!-- The provider's state in a few words, the node's complete
                         reason behind the info icon: "Not supported" for
                         hardware this release cannot drive, "macOS only" for
                         a provider that does not apply to this platform. -->
                    <div
                      v-if="hardwareProviderSubline(detection) !== null"
                      class="flex min-w-0 items-center gap-1.5"
                      :class="hardwareProviderSubline(detection)!.className"
                      :data-testid="`hardware-provider-subline-${detection.provider_name}-${node.inference_node_id}`"
                    >
                      <span class="truncate">{{ hardwareProviderSubline(detection)!.label }}</span>
                      <Tooltip>
                        <TooltipTrigger as-child>
                          <button
                            type="button"
                            class="inline-flex shrink-0 text-muted-foreground/70 transition-colors hover:text-foreground"
                            :aria-label="`Why ${hardwareProviderDisplayName(detection.provider_name)}: ${hardwareProviderSubline(detection)!.label}`"
                            :data-testid="`hardware-provider-subline-reason-${detection.provider_name}-${node.inference_node_id}`"
                          >
                            <Info class="h-3 w-3" />
                          </button>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-sm">{{ hardwareProviderSubline(detection)!.reason }}</TooltipContent>
                      </Tooltip>
                    </div>
                    <div class="mt-2 grid min-w-0 gap-x-3 gap-y-1">
                      <!-- The device's own facts, exactly as the platform
                           stated them in its hardware report: the GPU and
                           its core count. Rendered only when the platform
                           stated them — NVIDIA's devices carry no core
                           count, and its GPUs name themselves through the
                           cards above, so the NVIDIA box stays exactly its
                           dependency stack. -->
                      <template
                        v-for="device in detection.devices"
                        :key="`device-facts-${device.device_identifier}`"
                      >
                        <div
                          v-if="device.gpu_core_count > 0"
                          class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
                          :data-testid="`hardware-device-gpu-${device.device_identifier}-${node.inference_node_id}`"
                        >
                          <span class="text-muted-foreground">GPU</span>
                          <span class="truncate font-medium" :title="device.model_name">{{ device.model_name }}</span>
                        </div>
                        <div
                          v-if="device.gpu_core_count > 0"
                          class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
                          :data-testid="`hardware-device-cores-${device.device_identifier}-${node.inference_node_id}`"
                        >
                          <span class="text-muted-foreground">GPU cores</span>
                          <span class="truncate font-medium">{{ device.gpu_core_count }}</span>
                        </div>
                      </template>
                      <!-- The component rows, grouped by the
                           responsibility surface (docs/proposals/
                           operator-responsibility-surface.md): host and
                           containerized, the form boundary that decides the
                           maintenance and modularity profile, the node's
                           reported order holding within each group. This is
                           the whole box: derived capabilities are inner
                           machinery and are not listed here. Every row's
                           hover title carries its one-sentence gloss, and
                           the details dialog carries the same glosses. -->
                      <div
                        v-for="groupName in (['host', 'containerized'] as const)"
                        :key="`dependency-group-${groupName}`"
                      >
                        <div
                          v-if="detection.dependency_versions.some(d => hardwareDependencyGroup(d) === groupName)"
                          class="mb-0.5 text-[10px] font-medium uppercase tracking-wide text-muted-foreground/70"
                          :data-testid="`hardware-dependency-group-${groupName}-${node.inference_node_id}`"
                        >
                          {{ groupName }}
                        </div>
                        <div
                          v-for="dependency in detection.dependency_versions.filter(d => hardwareDependencyGroup(d) === groupName)"
                          :key="`dependency-${dependency.name}`"
                          class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
                          :data-testid="`hardware-dependency-${dependency.name}-${node.inference_node_id}`"
                        >
                        <span
                          class="text-muted-foreground"
                          :title="hardwareDependencyGloss(dependency.name)"
                        >{{ hardwareDependencyDisplayName(dependency.name) }}</span>
                        <!-- Every expected dependency carries a row
                             whatever its verdict: the version when the
                             gate passed, the verdict and its reason when
                             it did not. An absent row was the confusion
                             this removes: the container-gated rows
                             disappeared exactly when the container
                             runtime probe failed, which is the fact the
                             operator most needed to see. No em dashes in
                             any UI string. -->
                        <!-- The value column: the dependency's verdict, and for
                             the DCGM exporter also whether it runs right now,
                             because being installed does not mean running. -->
                        <span class="flex min-w-0 items-baseline gap-1.5">
                        <span
                          v-if="dependency.state === 'available'"
                          class="truncate font-medium"
                        >
                          <span class="text-emerald-600">✓ </span>
                          <span class="font-mono">{{ dependency.version }}</span>
                        </span>
                        <!-- A verdict other than available: its short words in grey,
                             the node's complete reason behind the info icon. -->
                        <span
                          v-else
                          class="flex min-w-0 items-center gap-1.5 font-medium text-muted-foreground"
                          :data-testid="`hardware-dependency-state-${dependency.name}-${node.inference_node_id}`"
                        >
                          <span class="truncate">{{ hardwareDependencyStateLabel(dependency) }}</span>
                          <Tooltip v-if="dependency.reason">
                            <TooltipTrigger as-child>
                              <button
                                type="button"
                                class="inline-flex shrink-0 text-muted-foreground/70 transition-colors hover:text-foreground"
                                :aria-label="`Why ${hardwareDependencyDisplayName(dependency.name)} is ${hardwareDependencyStateLabel(dependency)}`"
                                :data-testid="`hardware-dependency-reason-${dependency.name}-${node.inference_node_id}`"
                              >
                                <Info class="h-3 w-3" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent class="max-w-sm">{{ dependency.reason }}</TooltipContent>
                          </Tooltip>
                        </span>
                        <span
                          v-if="dependency.name === 'dcgm-exporter'"
                          class="shrink-0 font-medium"
                          :title="gpuHealthMonitoringTitle(node)"
                          :data-testid="`gpu-health-monitoring-${node.inference_node_id}`"
                        >
                          <span class="text-muted-foreground">· </span>
                          <span :class="gpuHealthMonitoringMarkClass(node.gpu_health_monitoring_state)">{{ gpuHealthMonitoringMark(node.gpu_health_monitoring_state) }} </span>
                          <span class="text-muted-foreground">{{ gpuHealthMonitoringLabel(node.gpu_health_monitoring_state) }}</span>
                        </span>
                        </span>
                        </div>
                      </div>
                      <!-- Rows whose form did not travel render after the
                           groups, unheadinged, never guessed into one. -->
                      <div
                        v-for="dependency in detection.dependency_versions.filter(d => hardwareDependencyGroup(d) === 'unspecified')"
                        :key="`dependency-unspecified-${dependency.name}`"
                        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
                        :data-testid="`hardware-dependency-${dependency.name}-${node.inference_node_id}`"
                      >
                        <span
                          class="text-muted-foreground"
                          :title="hardwareDependencyGloss(dependency.name)"
                        >{{ hardwareDependencyDisplayName(dependency.name) }}</span>
                        <span class="flex min-w-0 items-baseline gap-1.5">
                        <span
                          v-if="dependency.state === 'available'"
                          class="truncate font-medium"
                        >
                          <span class="text-emerald-600">✓ </span>
                          <span class="font-mono">{{ dependency.version }}</span>
                        </span>
                        <!-- A verdict other than available: its short words in grey,
                             the node's complete reason behind the info icon. -->
                        <span
                          v-else
                          class="flex min-w-0 items-center gap-1.5 font-medium text-muted-foreground"
                          :data-testid="`hardware-dependency-state-${dependency.name}-${node.inference_node_id}`"
                        >
                          <span class="truncate">{{ hardwareDependencyStateLabel(dependency) }}</span>
                          <Tooltip v-if="dependency.reason">
                            <TooltipTrigger as-child>
                              <button
                                type="button"
                                class="inline-flex shrink-0 text-muted-foreground/70 transition-colors hover:text-foreground"
                                :aria-label="`Why ${hardwareDependencyDisplayName(dependency.name)} is ${hardwareDependencyStateLabel(dependency)}`"
                                :data-testid="`hardware-dependency-reason-${dependency.name}-${node.inference_node_id}`"
                              >
                                <Info class="h-3 w-3" />
                              </button>
                            </TooltipTrigger>
                            <TooltipContent class="max-w-sm">{{ dependency.reason }}</TooltipContent>
                          </Tooltip>
                        </span>
                        <span
                          v-if="dependency.name === 'dcgm-exporter'"
                          class="shrink-0 font-medium"
                          :title="gpuHealthMonitoringTitle(node)"
                          :data-testid="`gpu-health-monitoring-${node.inference_node_id}`"
                        >
                          <span class="text-muted-foreground">· </span>
                          <span :class="gpuHealthMonitoringMarkClass(node.gpu_health_monitoring_state)">{{ gpuHealthMonitoringMark(node.gpu_health_monitoring_state) }} </span>
                          <span class="text-muted-foreground">{{ gpuHealthMonitoringLabel(node.gpu_health_monitoring_state) }}</span>
                        </span>
                        </span>
                      </div>
                      </div>
                   </div>
                 </div>
                </div>

                <!-- Software: what runs on the machine and what it reaches --
                     the operating system and the inference node version on
                     top, then the Connectivity box, then the Inference engines
                     box: the host-process engines, each checked for presence,
                     with the container runtime (the substrate container
                     engines such as vLLM depend on) as its last row. The
                     container engines themselves (vLLM, SGLang) never appear
                     as rows: they arrive as model images, never as host
                     processes. -->
                <div class="min-w-0 space-y-2" :data-testid="`machine-software-${node.inference_node_id}`">
                  <div class="text-sm font-semibold text-muted-foreground">Software:</div>
                <div
                  v-if="engineDetectionsForNode(node).length > 0 || operatingSystemFor(node)"
                  class="space-y-2"
                  :data-testid="`inference-engines-${node.inference_node_id}`"
                >
                  <div class="flex flex-wrap gap-4">
                    <!-- The operating system card: the base of the whole
                         runtime environment, its kernel named on the second
                         line ("Darwin 25.4.0"), the logo beside the text as
                         the old header card carried it. -->
                    <div
                      v-if="operatingSystemFor(node)"
                      class="w-fit rounded-md border p-3"
                      :data-testid="`operating-system-${node.inference_node_id}`"
                    >
                      <div class="flex items-center gap-2">
                        <img
                          v-if="osLogoForNode(node)"
                          :src="osLogoForNode(node)!.src"
                          :alt="`${osLogoForNode(node)!.alt} logo`"
                          class="h-8 w-8 shrink-0 object-contain"
                          :class="osLogoForNode(node)!.className"
                        >
                        <div class="space-y-0.5 min-w-0">
                          <div class="text-xs font-medium text-muted-foreground">Operating system</div>
                          <div class="truncate font-medium" :title="operatingSystemLabel(node)">
                            {{ operatingSystemLabel(node) }}
                          </div>
                          <div
                            v-if="operatingSystemKernelLabel(node)"
                            class="truncate text-xs text-muted-foreground/70"
                            :title="operatingSystemKernelLabel(node)"
                          >
                            {{ operatingSystemKernelLabel(node) }}
                          </div>
                        </div>
                      </div>
                    </div>

                    <!-- The node's own software version: the release of the
                         software serving this Software section, never a blank
                         for an unreported value. -->
                    <div
                      class="w-fit rounded-md border p-3"
                      :data-testid="`inference-node-version-${node.inference_node_id}`"
                    >
                      <div class="space-y-0.5 min-w-0">
                        <div class="text-xs font-medium text-muted-foreground">Inference node version</div>
                        <div class="flex items-center gap-1.5 min-w-0">
                          <div class="truncate font-mono text-xs text-muted-foreground/70"
                            :title="node.lifecycle_manager_version || 'Not reported'">
                            {{ node.lifecycle_manager_version || 'Not reported' }}
                          </div>
                          <!-- The development badge: this node runs from a
                               working tree, not an installed release -- the
                               reason its version reads as a stamp. -->
                          <span
                            v-if="node.installation === 'development'"
                            class="shrink-0 rounded-full border border-amber-500/40 bg-amber-500/10 px-1.5 py-0.5 text-[10px] font-medium text-amber-600"
                            :data-testid="`inference-node-dev-badge-${node.inference_node_id}`"
                            title="This inference node runs from a development tree, not an installed release"
                          >
                            dev
                          </span>
                          <span
                            v-if="softwareUpdatePhaseFor(node.inference_node_id)"
                            class="shrink-0 rounded-full border px-1.5 py-0.5 text-[10px] font-medium text-muted-foreground"
                            :data-testid="`software-update-phase-${node.inference_node_id}`"
                            :title="softwareUpdateNoticeFor(node.inference_node_id)?.message ?? ''"
                          >
                            {{ softwareUpdatePhaseFor(node.inference_node_id) }}
                          </span>
                        </div>
                      </div>
                    </div>
                  </div>
                </div>
                  <div class="space-y-2" :data-testid="`node-runtime-connections-${node.inference_node_id}`">
                    <NodeConnectivity :node="node" />
                   <div class="rounded-md border p-3 text-xs">
                    <div class="mb-2 font-medium text-foreground">Inference engines:</div>
                    <div class="grid min-w-0 gap-x-3 gap-y-1">
                      <div
                        v-for="detection in engineDetectionsForNode(node)"
                        :key="detection.engine_name"
                        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
                        :data-testid="`inference-engine-${detection.engine_name}-${node.inference_node_id}`"
                      >
                        <span class="text-muted-foreground">{{ engineDisplayName(detection.engine_name) }}</span>
                        <span class="flex min-w-0 items-center gap-1.5">
                          <span
                            class="truncate font-medium"
                            :class="engineDetectionClass(detection.status)"
                          >{{ engineDetectionMark(detection) }}</span>
                          <!-- The details behind the mark: an info icon that
                               opens the node's own complete text — what was
                               looked for and the next step — plus what the
                               node ran and what came back, in a dialog. Shown
                               exactly when there is something to read: a
                               reason (every verdict but detected) or the
                               record of what ran. -->
                          <button
                            v-if="detection.reason || detection.probe_evidence.length > 0"
                            class="shrink-0 text-muted-foreground/70 transition-colors hover:text-foreground"
                            :title="`Details for ${engineDisplayName(detection.engine_name)}`"
                            :aria-label="`Details for ${engineDisplayName(detection.engine_name)}`"
                            :data-testid="`engine-info-${detection.engine_name}-${node.inference_node_id}`"
                             @click="openEngineInfo(detection)"
                           >
                             <Info class="h-3.5 w-3.5" />
                           </button>
                         </span>
                       </div>

                      <!-- The container runtime as a row in the engines'
                           grid: it is the substrate the container engines
                           depend on, exactly what the node reported, never
                           a blank for an unreported value. -->
                      <div
                        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
                        :data-testid="`container-runtime-${node.inference_node_id}`"
                      >
                        <span class="text-muted-foreground">Container runtime</span>
                        <!-- The details behind the verdict: an info icon,
                             the same affordance the engine rows and the
                             hardware rows carry, opening the probe's own
                             record — the reason with its next step, the
                             docker API version and failed-check count, and
                             every check's what-ran and what-came-back. Until
                             the node has said hello, the row stays plain
                             text. -->
                        <span class="flex min-w-0 items-center gap-1.5">
                          <span class="truncate font-medium" :title="containerRuntimeLabel(node)">
                            {{ containerRuntimeLabel(node) }}
                          </span>
                          <button
                            v-if="node.container_runtime_probe"
                            class="shrink-0 text-muted-foreground/70 transition-colors hover:text-foreground"
                            :title="`Details for the container runtime on ${node.display_name}`"
                            :aria-label="`Details for the container runtime on ${node.display_name}`"
                            :data-testid="`container-runtime-info-${node.inference_node_id}`"
                            @click="runtimeProbeInfo = node.container_runtime_probe ?? null; runtimeProbeNodeName = node.display_name"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </button>
                        </span>
                      </div>
                    </div>
                  </div>
                  </div>

                </div>
                
              </div>
            </TabsContent>

            <!-- Config: the node's configuration cards in two columns — the
                 Directories card: the data directory, read-only, and the
                 cached file set directory, which an administrator changes in
                 its edit dialog. -->
            <TabsContent value="config" :data-testid="`tab-panel-config-${node.inference_node_id}`">
              <InferenceNodeConfigPanel :node="node" />
            </TabsContent>
        </CardContent>
        </Tabs>
      </NodeCardErrorBoundary>
    </div>

    <!-- Add node card: below the fleet, and below the empty-state line, so a
         deployment with no inference nodes yet still offers the way to add one. -->
    <Card class="w-full border-dashed !bg-transparent !backdrop-blur-none flex items-center justify-center min-h-[100px]">
      <button
        class="flex flex-col items-center gap-2 text-muted-foreground hover:text-foreground opacity-50 hover:opacity-100 transition-all p-8"
        aria-label="Add an inference node"
        @click="onAddNode"
      >
        <Plus class="h-8 w-8" />
        <span class="text-sm">Add inference node</span>
      </button>
    </Card>

    <!-- The removed inference nodes, one step away in the page menu: always drawn
         when opened, with its absence marker when empty. -->
    <Dialog
      :open="connectivityDialogNode !== null"
      @update:open="(open: boolean) => { if (!open) connectivityDialogNode = null }"
    >
      <DialogContent class="sm:max-w-2xl" data-testid="node-connectivity-dialog">
        <DialogHeader>
          <DialogTitle>Connections of {{ connectivityDialogNode?.display_name }}</DialogTitle>
          <DialogDescription>{{ connectivityDialogNode ? nodeStatusTitle(connectivityDialogNode) : '' }}</DialogDescription>
        </DialogHeader>
        <NodeConnectivity v-if="connectivityDialogNode" :node="connectivityDialogNode" />
      </DialogContent>
    </Dialog>

    <Dialog v-model:open="removedNodesDialogOpen">
      <DialogContent class="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Removed inference nodes</DialogTitle>
          <DialogDescription>
            Inference nodes removed from this control plane. Add back... shows the command
            that brings a machine back under its previous identity.
          </DialogDescription>
        </DialogHeader>
        <div class="max-h-[60vh] space-y-2 overflow-y-auto text-sm" data-testid="removed-inference-nodes">
          <ApiFailureMessage v-if="removedNodesError" :failure="removedNodesError" class="text-destructive" />
          <div
            v-if="removedNodes.length === 0"
            class="text-muted-foreground"
            data-testid="removed-inference-nodes-empty"
          >
            {{ removedNodesLoading ? 'Loading removed inference nodes...' : 'No inference node has been removed' }}
          </div>
          <div
            v-for="removed in removedNodes"
            :key="removed.inference_node_id"
            class="flex items-center justify-between gap-3 border-t pt-2 first:border-t-0 first:pt-0"
            data-testid="removed-inference-node"
          >
            <div class="min-w-0">
              <div class="font-medium truncate">{{ removed.display_name }}</div>
              <div class="text-xs text-muted-foreground">
                Removed {{ formatRemovedAt(removed.administrative_state_changed_at) }}
                · last contact {{ removed.last_contact_at ? formatRemovedAt(removed.last_contact_at) : 'N/A' }}
              </div>
            </div>
            <Button
              variant="outline"
              size="sm"
              class="h-7 shrink-0 text-xs"
              :aria-label="`Add back ${removed.display_name}`"
              @click="openAddBack(removed)"
            >
              Add back...
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>

    <AddInferenceNodeDialog
      v-model:open="addInferenceNodeOpen"
      :add-back-node-name="addBackNodeName"
    />
    <SoftwareUpdateDialog
      :open="softwareUpdateNode !== null"
      :node-name="softwareUpdateNode?.hostname ?? ''"
      :inference-node-id="softwareUpdateNode?.inference_node_id ?? ''"
      :current-version="softwareUpdateNode?.lifecycle_manager_version ?? null"
      :unavailable-reason="softwareUpdateNode?.software_update_unavailable_reason ?? null"
      @update:open="softwareUpdateNode = $event ? softwareUpdateNode : null"
    />

    <ComputeDeviceProcessesDialog
      v-model:open="gpuProcessesOpen"
      :node-name="gpuProcessesNodeName"
      :inference-node-id="selectedGpuProcessInferenceNodeId"
    />

    <HardwareInventoryDialog
      v-model:open="hardwareDetailsOpen"
      :node-name="hardwareDetailsNodeName"
      :inference-node-id="selectedHardwareInferenceNodeId"
      :inference-node-version="selectedHardwareInferenceNodeVersion"
      :inventory="selectedHardwareInventory"
    />

    <!-- One engine row's reason, opened from its info icon: the node's own
         complete text — what was looked for and the next step — never a
         headline cut of it. -->
    <!-- The nickname names the node everywhere; without one it is named by its hostname. -->
    <Dialog :open="maintenanceNode !== null" @update:open="(open) => { if (!open && !maintenanceSaving) maintenanceNode = null }">
      <DialogContent class="max-w-md">
        <DialogHeader data-testid="node-maintenance-dialog">
          <DialogTitle>Start maintenance</DialogTitle>
          <DialogDescription>
            {{ maintenanceNode?.display_name ?? '' }} stops taking work. Its downloads pause now;
            its models keep serving and its jobs (benchmarks) keep running until the grace
            period ends, then it stops them. Its models stay deployed and start again when
            maintenance ends. A stopped job is not run again.
          </DialogDescription>
        </DialogHeader>
        <form class="flex flex-col gap-3" @submit.prevent="startMaintenance">
          <label class="flex flex-col gap-1 text-sm">
            <span>Note (optional)</span>
            <Input
              v-model="maintenanceNote"
              placeholder="Replacing GPU 2"
              maxlength="500"
              :disabled="maintenanceSaving"
              data-testid="node-maintenance-note"
            />
          </label>
          <label class="flex flex-col gap-1 text-sm">
            <span>Grace period, in seconds</span>
            <Input
              v-model.number="maintenanceGracePeriodSeconds"
              type="number"
              min="0"
              max="86400"
              :disabled="maintenanceSaving"
              data-testid="node-maintenance-grace-period"
            />
          </label>
          <div class="flex flex-wrap justify-end gap-2 border-t pt-4">
            <Button
              type="button"
              variant="outline"
              :disabled="maintenanceSaving"
              @click="maintenanceNode = null"
            >Cancel</Button>
            <Button
              type="submit"
              :disabled="maintenanceSaving"
              data-testid="node-maintenance-start"
            >
              <Loader2 v-if="maintenanceSaving" class="h-4 w-4 animate-spin" aria-label="Waiting for the inference node" />
              Start maintenance
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
    <Dialog :open="nicknameNode !== null" @update:open="(open) => { if (!open && !nicknameSaving) nicknameNode = null }">
      <DialogContent class="max-w-md">
        <DialogHeader data-testid="node-nickname-dialog">
          <DialogTitle>Nickname</DialogTitle>
          <DialogDescription>
            The name every page shows for this server. Save it empty to remove the nickname
            and use the hostname, {{ nicknameNode?.hostname ?? '' }}.
          </DialogDescription>
        </DialogHeader>
        <form
          class="flex flex-col gap-3"
          @submit.prevent="saveNickname(nicknameDraft.trim() === '' ? null : nicknameDraft)"
        >
          <Input
            v-model="nicknameDraft"
            :placeholder="nicknameNode?.hostname ?? ''"
            maxlength="255"
            :disabled="nicknameSaving"
            aria-label="Nickname"
            data-testid="node-nickname-input"
          />
          <div class="flex flex-wrap justify-end gap-2 border-t pt-4">
            <Button
              type="button"
              variant="outline"
              :disabled="nicknameSaving"
              @click="nicknameNode = null"
            >Cancel</Button>
            <Button
              type="submit"
              :disabled="nicknameSaving"
              data-testid="node-nickname-save"
            >Save</Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
    <Dialog :open="runtimeProbeInfo !== null" @update:open="runtimeProbeInfo = $event ? runtimeProbeInfo : null">
      <DialogContent class="max-w-lg">
        <DialogHeader>
          <DialogTitle>Container runtime{{ runtimeProbeNodeName ? ` (${runtimeProbeNodeName})` : '' }}</DialogTitle>
          <DialogDescription>
            The inference node's own check of the container runtime, with the reason and the next step.
          </DialogDescription>
        </DialogHeader>
        <div class="space-y-3">
          <p v-if="runtimeProbeInfo?.error" class="text-sm leading-relaxed">
            {{ runtimeProbeInfo.error.message }}
          </p>
          <div
            v-if="runtimeProbeInfo?.error && Object.keys(runtimeProbeInfo.error.context ?? {}).length"
            class="rounded-md border p-2 text-xs text-muted-foreground"
          >
            <div v-for="(value, key) in runtimeProbeInfo.error.context" :key="key" class="flex gap-2">
              <span class="font-mono">{{ key }}</span>
              <span class="truncate">{{ value }}</span>
            </div>
          </div>
          <ProbeEvidenceList :evidence="runtimeProbeInfo?.evidence ?? []" />
        </div>
        <div class="flex justify-end gap-2 border-t pt-4">
          <Button variant="outline" @click="runtimeProbeInfo = null">Close</Button>
        </div>
      </DialogContent>
    </Dialog>
    <Dialog :open="engineInfoOpen" @update:open="engineInfoOpen = $event">
      <DialogContent class="max-w-lg">
        <DialogHeader>
          <DialogTitle>{{ engineInfo ? engineDisplayName(engineInfo.engine_name) : '' }}</DialogTitle>
          <DialogDescription>
            The inference node's own check, with the reason and the next step.
          </DialogDescription>
        </DialogHeader>
        <p class="text-sm leading-relaxed text-foreground">
          {{ engineInfo?.reason }}
        </p>
        <ProbeEvidenceList :evidence="engineInfo?.probe_evidence ?? []" />
        <div class="flex justify-end border-t pt-4">
          <Button variant="outline" @click="engineInfoOpen = false">Close</Button>
        </div>
      </DialogContent>
    </Dialog>

    <!-- One hardware check row's reason, opened from its info icon: the
         node's own complete text — the exact error, what was looked for,
         and the next step — never a headline cut of it. A partially
         capable vendor carries one paragraph per unavailable capability. -->
    <Dialog :open="hardwareCheckInfoOpen" @update:open="hardwareCheckInfoOpen = $event">
      <DialogContent class="max-w-lg">
        <DialogHeader>
          <DialogTitle>{{ hardwareCheckInfo ? hardwareProviderDisplayName(hardwareCheckInfo.provider_name) : '' }}</DialogTitle>
          <DialogDescription>
            The inference node's own hardware check, with the reason and the next step.
          </DialogDescription>
        </DialogHeader>
        <p
          v-for="(reason, reasonIndex) in hardwareCheckInfoReasons"
          :key="reasonIndex"
          class="text-sm leading-relaxed text-foreground"
          :class="reasonIndex > 0 ? 'mt-3' : ''"
        >
          {{ reason }}
        </p>
        <!-- What these are: every dependency's one-sentence gloss, the
             same text the rows carry on hover, so the explanation travels
             with the details instead of living only on a tooltip. No em
             dashes in any UI string. -->
        <div
          v-if="hardwareCheckInfo && hardwareCheckInfo.dependency_versions.length"
          class="space-y-1"
        >
          <div class="text-xs font-medium text-muted-foreground">What these are</div>
          <div
            v-for="dependency in hardwareCheckInfo.dependency_versions"
            :key="`gloss-${dependency.name}`"
            class="text-xs"
          >
            <span class="font-medium">{{ hardwareDependencyDisplayName(dependency.name) }}:</span>
            <span class="text-muted-foreground"> {{ hardwareDependencyGloss(dependency.name) }}</span>
          </div>
        </div>
        <ProbeEvidenceList :evidence="hardwareCheckInfo?.probe_evidence ?? []" />
        <div class="flex justify-end border-t pt-4">
          <Button variant="outline" @click="hardwareCheckInfoOpen = false">Close</Button>
        </div>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
import DeployProfileMention from '@/components/DeployProfileMention.vue'
import { computed, ref, onUnmounted, watch } from 'vue'
import { formatEta } from '@/utils/modelArtifactPhases'
import {
  endInferenceNodeMaintenance,
  restartInferenceNode,
  setInferenceNodeAdministrativeState,
  startInferenceNodeMaintenance,
  listRemovedInferenceNodes,
  type RemovedInferenceNode,
} from '@/utils/inferenceNodeApiCommands'
import SoftwareUpdateDialog from '@/components/SoftwareUpdateDialog.vue'
import { toast } from 'vue-sonner'
import { RouteNames } from '@/router/route-names'
import { useRoute, useRouter, type LocationQuery, type RouteParams } from 'vue-router'
import {
  useLiveStatsStore,
  type InferenceNodeOverview,
  type InferenceNodeStats,
  type InferenceNodeGpuStats,
  type GpuVramView,
  type HostRamView,
  type ReplicaHostRamBookingView,
  type InferenceNodeUsageHistory,
  type ReadyToDeployDeployProfile,
} from '@/stores/liveStats'
import type {
  NodeContainerRuntimeProbe,
  NodeProviderDependencyVersion,
} from '@/types'
import { useAuthStore } from '@/stores/auth'
import { Card, CardHeader, CardTitle, CardItem, CardContent } from '@/components/ui/card'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { AlertTriangle, Brain, Plus, Menu, MoreHorizontal, Info, Loader2, Pencil, RefreshCw, Rocket, Search, Server, Trash2, ChevronDown, ChevronUp, Wrench } from 'lucide-vue-next'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from '@/components/ui/dialog'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import ComputeDeviceProcessesDialog from '@/components/ComputeDeviceProcessesDialog.vue'
import ProbeEvidenceList from '@/components/ProbeEvidenceList.vue'
import HardwareInventoryDialog from '@/components/HardwareInventoryDialog.vue'
import NodeCardErrorBoundary from '@/components/NodeCardErrorBoundary.vue'
import NodeConnectivity from '@/components/NodeConnectivity.vue'
import AddInferenceNodeDialog from '@/components/AddInferenceNodeDialog.vue'
import ModelArtifactsPanel from '@/components/ModelArtifactsPanel.vue'
import InferenceNodeConfigPanel from '@/components/InferenceNodeConfigPanel.vue'
import InferenceServiceReplicaList from '@/components/InferenceServiceReplicaList.vue'
import LiveChartWindowPicker from '@/components/LiveChartWindowPicker.vue'
import GpuUsageChart from '@/components/GpuUsageChart.vue'
import { Sparkline } from '@/components/ui/sparkline'
import { deviceImageForNode, imageForComputeDevice, type DeviceImage } from '@/utils/deviceImages'
import { formatMemorySize, formatSize, freeMemoryLabel } from '@/utils/formatSize'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { shortUuid } from '@/utils/shortUuid'
import {
  apiFailureOf,
  apiFailureWithDiagnosticsOf,
  showFailureToast,
  type ApiFailure,
} from '@/utils/error'
import { errorReportDetailPath } from '@/utils/errorReports'
import {
  confirmIdentityAdoption,
  declineIdentityAdoption,
  removeDeployProfileArtifacts,
  setInferenceNodeNickname,
} from '@/utils/inferenceNodeApiCommands'
import type { HardwareFingerprintProposalView } from '@/types'
import { osLogoForNode } from '@/utils/osLogos'
import { fetchModelCatalogDeployProfiles, type DeployProfileDisplay } from '@/utils/modelCatalogDeployProfiles'
import {
  MAINTENANCE_BADGE_CLASS,
  inferenceNodeStatusClass,
  inferenceNodeStatusLabel,
  inferenceNodeStatusTitle,
  sortInferenceNodes,
} from '@/utils/inferenceNodeStatus'
import type {
  ComputeDeviceIdentity,
  GpuPairConnection,
  KeyedNodeHardwareInventory,
  NodeInferenceEngineDetection,
  NodeProviderDetection,
} from '@/types'
// Single source of truth for horizontal spacing on this page: between the
// image and the text columns, and between the column pairs themselves.
// Must stay a literal Tailwind class name so the JIT scanner picks it up.
const cardColumnGapClass = 'gap-x-10'

const hardwareDetailsOpen = ref(false)
const hardwareDetailsNodeName = ref('')
const selectedHardwareInferenceNodeId = ref('')
const selectedHardwareInferenceNodeVersion = ref('')
const selectedHardwareInventory = ref<KeyedNodeHardwareInventory | null>(null)
const openHardwareDetails = (node: InferenceNodeOverview): void => {
  if (!node.hardware_inventory) return
  hardwareDetailsNodeName.value = node.display_name
  selectedHardwareInferenceNodeId.value = node.inference_node_id
  selectedHardwareInferenceNodeVersion.value = node.lifecycle_manager_version
  selectedHardwareInventory.value = node.hardware_inventory
  hardwareDetailsOpen.value = true
}

const gpuProcessesOpen = ref(false)
const gpuProcessesNodeName = ref('')
const selectedGpuProcessInferenceNodeId = ref('')
const openGpuProcesses = (node: InferenceNodeOverview): void => {
  gpuProcessesNodeName.value = node.display_name
  selectedGpuProcessInferenceNodeId.value = node.inference_node_id
  gpuProcessesOpen.value = true
}

// A deploy profile as the catalog list reports it; only what a replica row renders.
interface NodeCatalogDeployProfile {
  /** The profile's directory from its repository's root. */
  deploy_profile_path: string
  display: Pick<DeployProfileDisplay, 'name' | 'subtitle' | 'logo_url'>
  routing_model_id: string | null
  gateway_path: string | null
}

// The complete keyed inference-node inventory is owned by the Pinia store.

const loading = ref(false)
const error = ref<ApiFailure | null>(null)
const storageError = ref<string | null>(null)

// Live data comes from the shared singleton store. The Socket.IO subscription
// ownership now lives in InfrastructurePage (the kept-alive route root) so it
// can pause/resume reliably on keep-alive activation; NodeCards only READS the
// store here and must not (un)subscribe itself (doing so would leak a stream
// when the page is cached). See App.vue KeepAlive + InfrastructurePage.
const props = defineProps<{
  active: boolean
  /** The usage charts' window and the ones offered; null before the first snapshot. */
  usageWindowMinutes: number | null
  usageWindowMinutesChoices: number[] | null
}>()
const emit = defineEmits<{
  (e: 'select-usage-window', windowMinutes: number): void
}>()
const auth = useAuthStore()
const router = useRouter()
const liveStats = useLiveStatsStore()

// Initial loading flag.
loading.value = liveStats.inferenceNodeInventory === null

watch(
  () => liveStats.inferenceNodeInventory,
  (inventory) => {
    if (inventory) loading.value = false
  },
  { immediate: true },
)

// Ordering and status wording are shared with the Downloads page and the
// download-target dialog (utils/inferenceNodeStatus.ts).
const nodes = computed<InferenceNodeOverview[]>(() =>
  sortInferenceNodes(
    Object.values(liveStats.inferenceNodeInventory?.inference_nodes_by_id ?? {})
      .map(entry => entry.overview),
  ),
)

// The badge reads the control plane's status as it is: Connection degraded, Updating and
// the rest are decided there (operator_connection_status), never here.
const nodeStatusLabel = (node: InferenceNodeOverview): string => inferenceNodeStatusLabel(node)
const nodeStatusClass = (node: InferenceNodeOverview): string => inferenceNodeStatusClass(node)
const nodeStatusTitle = (node: InferenceNodeOverview): string => inferenceNodeStatusTitle(node)

// The node whose connectivity the dialog behind the badge's info icon shows; null
// while it is closed.
const connectivityDialogNode = ref<InferenceNodeOverview | null>(null)

// Whether a software update the operator requested explains the node's connection: the
// control plane decided it (operator_connection_status), the card only shows it.
const nodeUpdateConnection = (node: InferenceNodeOverview): boolean =>
  node.operator_connection_status.status === 'updating'
  || node.operator_connection_status.status === 'update_failed'

/** One error the node itself reported, as a compact line: its label inline, its
 * message behind the line's alert icon. */
interface NodeReportedError {
  key: 'desired-state' | 'api-gateway' | 'metrics'
  label: string
  message: string
}

/** The node's own errors, each on its own line: the desired state it could not
 * apply, and its API gateway and metrics connections that fail. */
const nodeReportedErrors = (node: InferenceNodeOverview): NodeReportedError[] => {
  const errors: NodeReportedError[] = []
  if (node.desired_state_error) {
    errors.push({ key: 'desired-state', label: 'Desired state not applied', message: node.desired_state_error.message })
  }
  if (node.inference_gateway_connection?.error) {
    errors.push({ key: 'api-gateway', label: 'API gateway connection failed', message: node.inference_gateway_connection.error.message })
  }
  if (node.victoria_metrics_connection?.error) {
    errors.push({ key: 'metrics', label: 'Metrics connection failed', message: node.victoria_metrics_connection.error.message })
  }
  return errors
}

/** How many problem lines the node card draws under its name. */
const nodeProblemCount = (node: InferenceNodeOverview): number =>
  (nodeUpdateConnection(node) ? 1 : 0)
  + (node.last_connection_failure ? 1 : 0)
  + (node.gpu_health_monitoring_state === 'failed' ? 1 : 0)
  + nodeReportedErrors(node).length




// The GPU health monitoring state on the DCGM exporter's dependency row: the
// mark, its colour, the label, and the title that says what each state means,
// including the exporter's own error when the state is failed. Not reported is
// never read as either state.
const gpuHealthMonitoringMark = (state: string | null | undefined): string => {
  switch (state) {
    case 'running': return '✓'
    case 'failed': return '✗'
    default: return '--'
  }
}

const gpuHealthMonitoringMarkClass = (state: string | null | undefined): string => {
  switch (state) {
    case 'running': return 'text-emerald-600'
    case 'failed': return 'text-destructive'
    default: return 'text-muted-foreground'
  }
}

const gpuHealthMonitoringLabel = (state: string | null | undefined): string => {
  switch (state) {
    case 'running': return 'running'
    case 'not_applicable': return 'not applicable'
    case 'failed': return 'failed'
    default: return 'N/A'
  }
}

const gpuHealthMonitoringTitle = (node: InferenceNodeOverview): string => {
  switch (node.gpu_health_monitoring_state) {
    case 'running': return 'The GPU health monitoring exporter is running and its metrics are collected.'
    case 'not_applicable':
      return 'This node has no NVIDIA GPU or no container runtime, so it does not collect GPU health metrics by design.'
    case 'failed':
      return node.gpu_health_monitoring_failure_reason ?? 'The GPU health monitoring failed to start on this node.'
    default:
      return 'This node has not reported its GPU health monitoring state yet.'
  }
}




// Live telemetry for one inference node, read from the same inventory entry
// that carries its overview. A node that has sent no telemetry has none, and
// the caller says 'N/A' rather than showing a zero it never measured.
//
// Reading it inside a reactive scope (template / helper called from template)
// means Vue tracks the dependency on liveStats.inferenceNodeInventory, so each
// push re-renders the values.
const telemetryForNode = (node: InferenceNodeOverview): InferenceNodeStats | null => {
  const inferenceNodeId = node.inference_node_id
  return liveStats.inferenceNodeInventory?.inference_nodes_by_id[inferenceNodeId]?.stats ?? null
}

// The usage charts' window, from the `inference_node_usage_history` channel
// (InfrastructurePage owns the subscription). The backend states the window's
// extent and step, so every node's charts share one time axis.
const usageHistoryForNode = (node: InferenceNodeOverview): InferenceNodeUsageHistory | null =>
  liveStats.inferenceNodeUsageHistory?.inference_nodes_by_id[node.inference_node_id] ?? null
const usageHistoryXDomain = computed<[number, number] | undefined>(() => {
  const history = liveStats.inferenceNodeUsageHistory
  return history ? [history.window_start_timestamp, history.window_end_timestamp] : undefined
})
const usageHistoryStepSeconds = computed<number | undefined>(
  () => liveStats.inferenceNodeUsageHistory?.step_seconds,
)
const usageHistoryError = computed<string | null>(
  () => liveStats.inferenceNodeUsageHistory?.error?.message ?? null,
)

const hostUtilizationLabel = (
  node: InferenceNodeOverview,
  metric: 'cpu' | 'memory',
): string => {
  const telemetry = telemetryForNode(node)
  if (!telemetry) return 'N/A'
  const utilization = metric === 'cpu'
    ? telemetry.host.cpu_utilization_percent
    : telemetry.host.memory_utilization_percent
  return `${Math.round(utilization)}%`
}

/** A count the inventory carries, or N/A when the node did not report it. */
const countLabel = (count: number | null | undefined): string =>
  count === null || count === undefined ? 'N/A' : String(count)

/** An amount of memory in GB, or N/A when not reported; 0 is a real reading. */
const memoryAmountLabel = (bytes: number | null | undefined): string =>
  bytes === null || bytes === undefined ? 'N/A' : formatMemorySize(bytes)

/** The node's host RAM ledger: undefined until the control plane's inventory has
 * answered (the box shows a spinner), null when it answered without this node. */
const hostRamFor = (node: InferenceNodeOverview): HostRamView | null | undefined => {
  const inventory = liveStats.inferenceServiceInventory
  if (inventory === null) return undefined
  return inventory.inference_nodes_by_id[node.inference_node_id]?.host_ram ?? null
}

const hostRamAllocatedLabel = (hostRam: HostRamView | null): string =>
  hostRam === null ? 'N/A' : formatMemorySize(hostRam.host_ram_allocated_bytes)

const hostRamOverbooked = (hostRam: HostRamView | null): boolean =>
  (hostRam?.free_host_ram_bytes ?? 0) < 0

/** What a deploy may still book of the node's RAM, as the control plane computed it;
 * negative means the node is overbooked, and says so, as for GPU memory. */
const hostRamFreeLabel = (hostRam: HostRamView | null): string =>
  freeMemoryLabel(hostRam?.free_host_ram_bytes ?? null)

const hostRamLimitLabel = (hostRam: HostRamView | null): string => {
  const limit = hostRam?.largest_container_memory_limit_bytes ?? null
  if (limit === null) return 'N/A'
  return hostRam?.container_memory_limit_above_total_host_ram
    ? `${formatMemorySize(limit)}, above RAM`
    : formatMemorySize(limit)
}

const hostRamLimitTitle = (hostRam: HostRamView | null): string => {
  if (hostRam === null) return 'The control plane has not reported this node yet'
  if (hostRam.largest_container_memory_limit_bytes === null) {
    return 'No running container of this node\'s replicas reports a memory limit'
  }
  return hostRam.container_memory_limit_above_total_host_ram
    ? 'The largest container memory limit on this node is larger than its RAM: when the RAM runs out, the kernel stops a replica, not the limit'
    : 'The largest memory limit a container of this node\'s replicas runs with'
}

/** One sentence with the ledger's figures, for the info icon and its dialog. The RAM
 * total is the one the box above shows: the node's hardware inventory's
 * memory_total_bytes, which the ledger carries under the same name. */
const hostRamSummary = (node: InferenceNodeOverview, hostRam: HostRamView | null): string => {
  if (hostRam === null) return 'The control plane has not reported this node yet.'
  const total = memoryAmountLabel(node.hardware_inventory?.memory_total_bytes)
  const used = memoryAmountLabel(hostRam.container_memory_used_by_replicas_bytes)
  return `${formatMemorySize(hostRam.host_ram_allocated_bytes)} allocated of ${total} RAM; `
    + `the replicas' containers hold ${used}; free to allocate: ${hostRamFreeLabel(hostRam)}.`
}

const hostRamBookingLine = (booking: ReplicaHostRamBookingView): string =>
  `${shortUuid(booking.inference_service_replica_id)}: `
  + `${memoryAmountLabel(booking.host_ram_allocated_bytes)} allocated, `
  + `${memoryAmountLabel(booking.container_memory_used_bytes)} container memory, `
  + `limit ${memoryAmountLabel(booking.container_memory_limit_bytes)}`

/** One filesystem line of the Storage box: what the line shows, and what
 * its info icon holds. */
interface StorageLine {
  device: string
  mountPoint: string
  /** What the line reads: the mount point, or for a Kubernetes volume its
   * shortened name (the pod path is behind the info icon). */
  label: string
  usedPercent: number | null
  /** "67% · 556 GB of 824 GB"; empty when not measured. */
  usageLabel: string
  /** The node's reason it could not measure the filesystem; null when it could. */
  error: string | null
  details: string[]
}

/** The node's filesystems with their usage now, in the inventory's order
 * (by mount point). A filesystem the telemetry does not mention yet shows
 * no usage rather than a guessed one. */
const storageLinesForNode = (node: InferenceNodeOverview): StorageLine[] => {
  const inventory = node.hardware_inventory
  if (!inventory) return []
  const usageByDevice = new Map(
    (telemetryForNode(node)?.host.filesystem_usage ?? []).map((usage) => [usage.device, usage]),
  )
  const disksByName = new Map((inventory.disks ?? []).map((disk) => [disk.name, disk]))
  return (inventory.filesystems ?? []).map((filesystem) => {
    const usage = usageByDevice.get(filesystem.device)
    const measured = usage !== undefined && usage.error === null
    const disk = filesystem.disk_name ? disksByName.get(filesystem.disk_name) : undefined
    const details = [
      `Device: ${filesystem.device}`,
      `Filesystem: ${filesystem.type}${filesystem.read_only ? ' (read-only)' : ''}`,
      disk
        ? `Disk: ${disk.name}${disk.model ? ` (${disk.model})` : ''}${disk.size_bytes !== null ? `, ${formatSize(disk.size_bytes)}` : ''}${disk.media ? `, ${disk.media.toUpperCase()}` : ''}`
        : 'Disk: not traced to a local disk',
    ]
    if (measured) {
      details.push(`Used: ${formatSize(usage.used_bytes)} of ${formatSize(usage.total_bytes)}, ${formatSize(usage.available_bytes)} available`)
    } else if (usage?.error) {
      details.push(`Not measured: ${usage.error.message}`)
    } else {
      details.push('Usage: not reported yet')
    }
    if (filesystem.other_mount_points.length > 0) {
      details.push(`Also mounted at ${filesystem.other_mount_points.length} other place${filesystem.other_mount_points.length === 1 ? '' : 's'}:`)
      details.push(...filesystem.other_mount_points)
    }
    if (filesystem.kubernetes_volume_name !== null) {
      // Its long pod path goes behind the info icon; the line names the volume.
      details.unshift(`Mounted at: ${filesystem.mount_point}`)
    }
    return {
      device: filesystem.device,
      mountPoint: filesystem.mount_point,
      label: filesystem.kubernetes_volume_name !== null
        ? `Kubernetes volume ${filesystem.kubernetes_volume_name.slice(0, 12)}`
        : filesystem.mount_point,
      usedPercent: measured ? usage.used_percent : null,
      usageLabel: measured
        ? `${Math.round(usage.used_percent)}% · ${formatSize(usage.used_bytes)} of ${formatSize(usage.total_bytes)}`
        : usage === undefined ? 'N/A' : '',
      error: usage?.error ? usage.error.message : null,
      details,
    }
  })
}

const titleCaseIdentifier = (value: string): string =>
  value
    .split('-')
    .filter(Boolean)
    .map(part => part.toUpperCase() === part ? part : `${part[0]?.toUpperCase()}${part.slice(1)}`)
    .join(' ')

const architectureLabel = (value: string | null): string | null => {
  if (value === null) return null
  return {
    aarch64: 'AArch64',
    arm64: 'ARM64',
    amd64: 'AMD64',
  }[value.toLowerCase()] ?? value.toUpperCase()
}

const systemProductNames: Record<string, string> = {
  'apple-macbook-pro-14-2021': 'Apple MacBook Pro 14-inch (2021)',
  'apple-mac-studio-2025': 'Apple Mac Studio (2025)',
  'apple-macbook-air-11-2026': 'Apple MacBook Air (2026)',
  'dell-poweredge-r7715': 'Dell PowerEdge R7715',
  'dell-poweredge-xe7745': 'Dell PowerEdge XE7745',
  'onprem-ai-s2': 'onprem.ai S2',
}

// Both labels come from what the inference node reported, so an unreported
// value says so instead of showing a blank or a zero.
const containerRuntimeLabel = (node: InferenceNodeOverview): string => {
  const reported = [node.container_runtime, node.container_runtime_version]
    .filter(Boolean)
    .join(' ')
  return reported || 'Not supported'
}

const operatingSystemFor = (node: InferenceNodeOverview) =>
  node.hardware_inventory?.operating_system ?? null

const operatingSystemLabel = (node: InferenceNodeOverview): string => {
  const operatingSystem = operatingSystemFor(node)
  if (!operatingSystem) return ''
  return [operatingSystem.name, operatingSystem.version].filter(Boolean).join(' ')
    || operatingSystem.description
    || 'Unknown'
}

// The kernel line names what it is — "Darwin 25.4.0", "Linux 6.17.0" — so a
// bare version number never reads as a second mystery OS version.
const operatingSystemKernelLabel = (node: InferenceNodeOverview): string => {
  const operatingSystem = operatingSystemFor(node)
  if (!operatingSystem?.kernel_version) return ''
  return [operatingSystem.kernel_name, operatingSystem.kernel_version]
    .filter(Boolean)
    .join(' ')
}

const systemProductLabel = (node: InferenceNodeOverview): string => {
  const inventory = node.hardware_inventory
  if (!inventory) return node.display_name
  if (inventory.system.model) {
    const productName = systemProductNames[inventory.system.model]
    if (productName) return productName
  }
  return inventory.system.display_name
    || inventory.system.model
    || node.display_name
}

const systemSummaryLabel = (node: InferenceNodeOverview): string => {
  const inventory = node.hardware_inventory
  if (!inventory) return ''
  const operatingSystem = [
    inventory.operating_system.name,
    inventory.operating_system.version,
  ].filter(Boolean).join(' ')
  return [
    operatingSystem,
    architectureLabel(inventory.operating_system.architecture),
    inventory.system.environment_type
      ? titleCaseIdentifier(inventory.system.environment_type)
      : null,
  ].filter(Boolean).join(' · ')
}

const processorSummaryLabel = (
  processor: KeyedNodeHardwareInventory['processors_by_id'][string],
): string => [
  processor.kind?.toUpperCase(),
  architectureLabel(processor.instruction_set ?? processor.architecture),
].filter(Boolean).join(' · ')

const computeDeviceSummaryLabel = (device: ComputeDeviceIdentity): string => {
  const backend = device.access_backends
    .find(candidate => candidate.status === 'available')?.id
  return [
    device.kind?.toUpperCase(),
    device.memory?.capacity_bytes !== null && device.memory?.capacity_bytes !== undefined
      ? formatMemorySize(device.memory.capacity_bytes)
      : null,
    device.memory?.model ? titleCaseIdentifier(device.memory.model) : null,
    backend ? titleCaseIdentifier(backend) : null,
  ].filter(Boolean).join(' · ')
}

interface GpuCard {
  computeDeviceId: string
  deviceId: string
  displayName: string
  hardwareSummary: string
  /** Null when the node did not report it: the row is left out, never
   * filled with a placeholder. */
  computeCapability: string | null
  /** The inventory's entry for the GPU, for its fixed limits; null when the
   * inventory does not list it. */
  inventoryDevice: ComputeDeviceIdentity | null
  image: DeviceImage | null
  stats: InferenceNodeGpuStats | null
  /** The GPU UUID the control plane keys its VRAM ledger by. */
  gpuUuid: string
  /** The control plane's VRAM ledger for this GPU; null before it has reported one. */
  vram: GpuVramView | null
}

/** Used / allocated / total: the GPU's measured use, what the replicas on it booked at
 * deploy, and its capacity. Each part is its own fact, and `N/A` stands for the one not
 * known (no telemetry, no ledger entry), never for the whole line. */
const gpuMemoryParts = (gpu: GpuCard): { value: string, label: string }[] => {
  const totalBytes = gpu.vram?.total_vram_bytes ?? gpu.stats?.vram_total_bytes ?? null
  return [
    { value: gpu.stats ? formatMemorySize(gpu.stats.vram_used_bytes) : 'N/A', label: 'used' },
    { value: gpu.vram ? formatMemorySize(gpu.vram.vram_allocated_bytes) : 'N/A', label: 'allocated' },
    { value: totalBytes !== null ? formatMemorySize(totalBytes) : 'N/A', label: 'total' },
  ]
}

/** The same three facts as one line, for the hover title; the card draws the
 * values bright and the words muted. */
const gpuMemoryLabel = (gpu: GpuCard): string =>
  gpuMemoryParts(gpu).map((part) => `${part.value} ${part.label}`).join(' / ')

/** What a deploy may still place on this GPU, as the control plane computed it: the
 * total less, per replica, the larger of its booking and its use, and less what other
 * programs hold. Negative means the GPU is overbooked, and says so. */
const gpuFreeVramLabel = (gpu: GpuCard): string => freeMemoryLabel(gpu.vram?.free_vram_bytes ?? null)

/** The hardware catalog's product this GPU resolved to, by its driver's name, as
 * the control plane resolved it; "Unknown product" when no catalog entry lists it. */
const hardwareProductLabel = (gpu: GpuCard): string => {
  if (gpu.vram === null) return 'N/A'
  return gpu.vram.hardware_product_id ?? 'Unknown product'
}

/** Where the GPU's reported facts disagree with its catalog product, each in the
 * control plane's own words. */
const hardwareProductMismatches = (gpu: GpuCard): string[] => [
  gpu.vram?.hardware_product_memory_mismatch ?? null,
  gpu.vram?.hardware_product_nvidia_cuda_compute_capability_mismatch ?? null,
].filter((mismatch): mismatch is string => mismatch !== null)

const hardwareProductTitle = (gpu: GpuCard): string => {
  if (gpu.vram === null) return 'The control plane has not reported this GPU yet'
  return gpu.vram.hardware_product_id === null
    ? `The hardware catalog lists no product with this GPU's driver name (${gpu.displayName}); models deploy on it with a warning`
    : `Resolved from the driver name ${gpu.displayName}`
}

const gpuFreeVramTitle = (gpu: GpuCard): string => {
  if (gpu.vram === null) return 'The control plane has not reported this GPU yet'
  if (gpu.vram.free_vram_bytes === null) return 'The inference node has not reported this GPU\'s memory size'
  const other = gpu.vram.vram_used_by_other_programs_bytes
  return other !== null && other > 0
    ? `${formatMemorySize(other)} of this GPU is used by programs outside the platform`
    : 'Total less what the replicas here allocated or use, whichever is larger'
}

const gpuUtilizationLabel = (gpu: GpuCard): string => gpu.stats
  ? `${Math.round(gpu.stats.gpu_utilization_percent)}%`
  : 'N/A'

const gpuTemperatureLabel = (gpu: GpuCard): string =>
  gpu.stats && gpu.stats.temperature_celsius > 0
    ? `${gpu.stats.temperature_celsius}°C`
    : 'N/A'

const gpuPowerLabel = (gpu: GpuCard): string =>
  gpu.stats && gpu.stats.power_usage_watts > 0
    ? `${Math.round(gpu.stats.power_usage_watts)} W`
    : 'N/A'

/** A reported value in its format, or N/A when the node did not report it. */
const reportedValue = (value: number | null | undefined, format: (value: number) => string): string =>
  value === null || value === undefined ? 'N/A' : format(value)

const gpuPowerLimitLabel = (gpu: GpuCard): string =>
  reportedValue(gpu.stats?.power_limit_enforced_watts, watts => `${Math.round(watts)} W`)

const gpuPowerLimitTitle = (gpu: GpuCard): string => {
  const device = gpu.inventoryDevice
  const watts = (value: number | null | undefined) => reportedValue(value, v => `${Math.round(v)} W`)
  return 'The power limit the driver enforces now, a cap set by an administrator included. '
    + `Default ${watts(device?.power_limit_default_watts)}, `
    + `allowed range ${watts(device?.power_limit_settable_min_watts)} to ${watts(device?.power_limit_settable_max_watts)}.`
}

const gpuMemoryTemperatureLabel = (gpu: GpuCard): string =>
  reportedValue(gpu.stats?.memory_temperature_celsius, celsius => `${Math.round(celsius)}°C`)

const gpuTemperatureLimitsLabel = (gpu: GpuCard): string => {
  const celsius = (value: number | null | undefined) => reportedValue(value, v => `${Math.round(v)}°C`)
  return `Slowdown ${celsius(gpu.inventoryDevice?.temperature_slowdown_celsius)} / `
    + `shutdown ${celsius(gpu.inventoryDevice?.temperature_shutdown_celsius)}`
}

const gpuFanLabel = (gpu: GpuCard): string =>
  reportedValue(gpu.stats?.fan_speed_percent, percent => `${percent}%`)

const gpuPerformanceStateLabel = (gpu: GpuCard): string =>
  reportedValue(gpu.stats?.performance_state, state => `P${state}`)

const gpuPcieLinkLabel = (gpu: GpuCard): string => {
  const stats = gpu.stats
  const generation = (value: number | null | undefined) => reportedValue(value, v => `Gen${v}`)
  const width = (value: number | null | undefined) => reportedValue(value, v => `x${v}`)
  return `${generation(stats?.pcie_link_generation_current)} ${width(stats?.pcie_link_width_current)}`
    + ` (max ${generation(stats?.pcie_link_generation_max)} ${width(stats?.pcie_link_width_max)})`
}

const gpuMaximumClocksLabel = (gpu: GpuCard): string => {
  const megahertz = (value: number | null | undefined) => reportedValue(value, v => `${v} MHz`)
  return `SM ${megahertz(gpu.inventoryDevice?.sm_clock_max_megahertz)} / `
    + `memory ${megahertz(gpu.inventoryDevice?.memory_clock_max_megahertz)}`
}

/** The NUMA nodes and CPUs closest to the GPU: "NUMA 0, CPUs 0-23". */
const gpuNumaLabel = (gpu: GpuCard): string => {
  const device = gpu.inventoryDevice
  const nodes = device?.numa_node_ids ?? []
  const numa = nodes.length > 0 ? `NUMA ${nodes.join(', ')}` : 'NUMA N/A'
  return `${numa}, CPUs ${device?.cpu_affinity_list ?? 'N/A'}`
}

/** The GPU's NVLink as the node reported it: none, or the active links, their
 * version and what they lead to, and the fabric's state where there is one. */
const gpuNvlinkLabel = (gpu: GpuCard): string => {
  const device = gpu.inventoryDevice
  const links = device?.nvlink_link_count
  if (links === null || links === undefined) return 'N/A'
  if (links === 0) return 'None'
  const parts = [`${device?.nvlink_active_link_count ?? 'N/A'} of ${links} links active`]
  if (device?.nvlink_version) parts.push(`NVLink ${device.nvlink_version}`)
  const toSwitch = device?.nvlink_active_links_to_nvswitch ?? 0
  const toGpu = device?.nvlink_active_links_to_gpu ?? 0
  if (toSwitch > 0) parts.push('to NVSwitch')
  else if (toGpu > 0) parts.push('to a GPU (bridge)')
  if (device?.nvlink_fabric_state) {
    const health = device.nvlink_fabric_health ? `, ${device.nvlink_fabric_health}` : ''
    parts.push(`fabric ${device.nvlink_fabric_state}${health}`)
  }
  return parts.join(', ')
}

/** What the IOMMU mode means for direct copies between GPUs. */
const gpuIommuTitle = 'How the kernel\'s IOMMU handles this GPU: off, passthrough, or translated. '
  + 'On a machine without a hypervisor, direct copies between GPUs work at full speed with the IOMMU off or in passthrough; '
  + 'translated, they can hang or slow down even where the driver allows them.'

/** The GPU's short name in the connection list: its index on the card list. */
const gpuPairEndLabel = (node: InferenceNodeOverview, computeDeviceId: string): string => {
  const index = gpuCardsForNode(node).findIndex(gpu => gpu.computeDeviceId === computeDeviceId)
  return index >= 0 ? `GPU ${index}` : shortUuid(computeDeviceId)
}

/** nvidia-smi topo's legend for each PCIe path, so the word and the familiar
 * abbreviation read together. */
const pciePathLabels: Record<string, string> = {
  'same-board': 'same board',
  'single-pcie-switch': 'one PCIe switch (PIX)',
  'multiple-pcie-switches': 'several PCIe switches (PXB)',
  'host-bridge': 'through the CPU (PHB)',
  'numa-node-interconnect': 'between host bridges (NODE)',
  'cpu-interconnect': 'across NUMA nodes (SYS)',
}

/** How two GPUs are connected, in one line: NVLink first when it joins them. */
const gpuPairLabel = (pair: GpuPairConnection): string => {
  const parts: string[] = []
  if (pair.nvlink_through_nvswitch) parts.push('NVLink through NVSwitch')
  else if (pair.nvlink_direct_link_count) parts.push(`NVLink, ${pair.nvlink_direct_link_count} links`)
  parts.push(pair.pcie_path ? (pciePathLabels[pair.pcie_path] ?? pair.pcie_path) : 'PCIe path N/A')
  return parts.join(', ')
}

/** Whether the driver allows direct copies between the two, in one word. */
const gpuPairP2PLabel = (pair: GpuPairConnection): string => {
  if (pair.p2p_read === null && pair.p2p_write === null) return 'direct copies N/A'
  return pair.p2p_read === 'ok' && pair.p2p_write === 'ok'
    ? 'direct copies allowed'
    : `direct copies not allowed (${pair.p2p_read !== 'ok' ? pair.p2p_read : pair.p2p_write})`
}

const gpuPairConnectionsForNode = (node: InferenceNodeOverview): GpuPairConnection[] =>
  node.hardware_inventory?.gpu_pair_connections ?? []

const gpuCardsForNode = (node: InferenceNodeOverview): GpuCard[] => {
  const inventoryDevices = node.hardware_inventory?.compute_devices_by_id ?? {}
  const gpuStats = telemetryForNode(node)?.gpu_devices_by_id ?? {}
  const computeDeviceIds = new Set([
    ...Object.values(inventoryDevices)
      .filter(device => device.kind === 'gpu')
      .map(device => device.compute_device_id),
    ...Object.keys(gpuStats),
  ])

  const vramByGpuUuid = liveStats.inferenceServiceInventory
    ?.inference_nodes_by_id[node.inference_node_id]?.gpu_vram_by_uuid ?? {}
  return [...computeDeviceIds].map((computeDeviceId) => {
    const device = inventoryDevices[computeDeviceId]
    const stats = gpuStats[computeDeviceId] ?? null
    const gpuUuid = device?.provider_device_id ?? stats?.gpu_uuid ?? computeDeviceId
    return {
      computeDeviceId,
      deviceId: stats?.gpu_uuid || computeDeviceId,
      displayName: device?.display_name
        ?? device?.model
        ?? ([stats?.vendor, stats?.model_name].filter(Boolean).join(' ') || 'GPU'),
      hardwareSummary: device ? computeDeviceSummaryLabel(device) : 'GPU',
      computeCapability: device?.compute_capability ?? null,
      inventoryDevice: device ?? null,
      image: imageForComputeDevice(device),
      stats,
      gpuUuid,
      vram: vramByGpuUuid[gpuUuid] ?? null,
    }
  })
}

// The Hardware block (the panel in
// docs/architecture/hardware-detection.md): the GPU Hardware check box first — one row per vendor this node's
// platform checked, detected with its mark and GPU count or absent with a
// cross — then the detailed capability blocks for the providers that found
// hardware. Providers the platform cannot host are never sent by the node
// at all — `onprem-ai-node doctor` on the node is where the not-applicable providers
// are listed.
const hardwareDetectionsReportedForNode = (node: InferenceNodeOverview): boolean =>
  (node.provider_detections ?? []).length > 0

const hardwareProvidersForNode = (node: InferenceNodeOverview): NodeProviderDetection[] =>
  (node.provider_detections ?? []).filter(
    (detection) => detection.devices.length > 0 || detection.overall !== 'not_present',
  )

// The check box's row order: the vendors that found hardware first (the
// news an operator reads first), the absent ones after them, a check that
// never completed last — stable within each group in the node's reported
// order.
const hardwareCheckDetectionsForNode = (node: InferenceNodeOverview): NodeProviderDetection[] => {
  const rank = (detection: NodeProviderDetection): number => {
    if (detection.overall === 'not_present') return 1
    if (detection.overall === 'unspecified') return 2
    return 0
  }
  return [...(node.provider_detections ?? [])].sort((a, b) => rank(a) - rank(b))
}

// The check row's mark: a detected vendor carries the mark and its GPU
// count ("✓ 1x"), a detected-but-unusable one keeps the mark with the
// caveat named, an absent vendor the cross (a fact, not a fault — muted,
// never the red of a broken capability), and a check that never completed
// its warning words, never a silent cross.
const hardwareCheckMark = (detection: NodeProviderDetection): string => {
  if (detection.overall === 'not_applicable') return 'not applicable'
  if (detection.overall === 'not_present') return '✗'
  if (detection.overall === 'unspecified') return 'CHECK DID NOT COMPLETE'
  const countLabel = detection.devices.length > 0 ? ` ${detection.devices.length}x` : ''
  if (detection.overall === 'hardware_present_but_unusable') {
    return `✓${countLabel} (not usable)`
  }
  return `✓${countLabel}`
}

const hardwareCheckMarkClass = (detection: NodeProviderDetection): string => {
  if (detection.overall === 'not_present' || detection.overall === 'not_applicable') {
    return 'text-muted-foreground'
  }
  if (detection.overall === 'hardware_present_but_unusable') {
    return 'text-orange-600 dark:text-orange-400'
  }
  if (detection.overall === 'fully_capable' || detection.overall === 'partially_capable') {
    return 'text-emerald-600'
  }
  return 'text-amber-600'
}

// The check row's title: what the node itself concluded, one hover away —
// the absence reason for a cross, the driver error for a not-usable mark,
// the defect note for an incomplete check, the verdict words for a healthy
// one.
const hardwareCheckTitle = (detection: NodeProviderDetection): string => {
  const firstReason = detection.capabilities.find((capability) => capability.reason)?.reason ?? ''
  switch (detection.overall) {
    case 'not_applicable':
      return detection.not_applicable_reason ?? ''
    case 'not_present':
      return firstReason.replace(/^not checked: /, '')
    case 'hardware_present_but_unusable': {
      const detail = detection.devices.find((device) => device.usability_detail)?.usability_detail
      return detail ? `GPU detected but not usable: ${detail}` : 'GPU detected but not usable'
    }
    case 'unspecified':
      return firstReason
    case 'partially_capable':
      return 'usable, some capabilities unavailable'
    default:
      return 'fully capable'
  }
}

// The reasons behind a check row's verdict — the node's own complete
// operator-facing text (the exact error, what was looked for, and the next
// step) for every verdict that has one, empty for the healthy verdict,
// which has nothing to explain. The engine rows' dialog shows one reason;
// a hardware verdict can carry several (a partially capable vendor's
// unavailable capabilities each have their own), so the row's dialog
// renders one paragraph per reason.
const hardwareCheckReasons = (detection: NodeProviderDetection): string[] => {
  const unavailableReasons = detection.capabilities
    .filter((capability) => capability.status === 'unavailable' && capability.reason)
    .map((capability) => capability.reason)
  // The blocked capabilities' reason — what stopped the chain and the next
  // step — without the checklist prefix the node puts on its not-checked
  // lines.
  const blockedReason = (detection.capabilities
    .find((capability) => capability.status === 'not_checked' && capability.reason)?.reason ?? '')
    .replace(/^not checked: /, '')
  switch (detection.overall) {
    case 'not_present':
    case 'unspecified':
      return blockedReason ? [blockedReason] : []
    case 'hardware_present_but_unusable':
      // The capability the failure made unavailable carries the whole
      // story — the exact error and the next step; a chain that never got
      // that far (a framework gate that could not run, a detection chain
      // this release does not include) carries it on its blocked
      // capabilities instead.
      if (unavailableReasons.length > 0) return [unavailableReasons[0]]
      return blockedReason ? [blockedReason] : []
    case 'partially_capable':
      return unavailableReasons
    default:
      return []
  }
}

// The check row's info dialog: the full reason behind a row's info icon —
// the node's own complete text, never a headline cut of it.
const hardwareCheckInfoOpen = ref(false)
const hardwareCheckInfo = ref<NodeProviderDetection | null>(null)
const hardwareCheckInfoReasons = computed<string[]>(() =>
  hardwareCheckInfo.value ? hardwareCheckReasons(hardwareCheckInfo.value) : [],
)
const openHardwareCheckInfo = (detection: NodeProviderDetection): void => {
  hardwareCheckInfo.value = detection
  hardwareCheckInfoOpen.value = true
}

const hardwareProviderDisplayName = (providerName: string): string => {
  if (providerName === 'nvidia') return 'NVIDIA'
  if (providerName === 'amd') return 'AMD GPU'
  if (providerName === 'apple-metal') return 'Apple Metal'
  if (providerName === 'intel') return 'Intel GPU'
  return providerName
}

// The provider's headline: the brand name and its verdict. The GPU models
// live on the per-GPU cards above — this box speaks for the vendor's whole
// stack, which is one machine-level story, and a machine with two cards of
// one vendor has one such story, not two.
const hardwareProviderHeadline = (detection: NodeProviderDetection): string => {
  // The box's title is the vendor's name alone — the verdict lives in the
  // GPU Hardware check row above (its mark, its count, its tooltip), never
  // repeated as words here.
  return hardwareProviderDisplayName(detection.provider_name)
}

/** The provider box's state line: a few words, and the node's complete reason
 * for the info icon beside them. Null when the provider is usable. */
const hardwareProviderSubline = (
  detection: NodeProviderDetection,
): { label: string, reason: string, className: string } | null => {
  if (detection.overall === 'hardware_present_but_unusable') {
    // The words name the node's own verdict on the device: hardware this
    // release has no support for, or a driver that failed on hardware it has.
    const device = detection.devices.find((candidate) => candidate.usability_detail)
    if (device) {
      return {
        label: device.usability === 'not_supported' ? 'Not supported' : 'Driver failed',
        reason: device.usability_detail,
        className: 'text-orange-600 dark:text-orange-400',
      }
    }
  }
  if (detection.overall === 'not_applicable' && detection.not_applicable_reason) {
    return { label: 'macOS only', reason: detection.not_applicable_reason, className: 'text-muted-foreground' }
  }
  return null
}

// The dependency's operator-facing name — the one spelling the doctor's
// version line and the panel's dependency rows render.
// The verdict's own wording, never an em dash: the state in a few words;
// the reason, when there is one, is the info icon beside it.
const hardwareDependencyStateLabel = (dependency: NodeProviderDependencyVersion): string => {
  // The verdict's short words; the reason rides the info icon beside them.
  switch (dependency.state) {
    case 'not_checked':
      return 'not checked'
    case 'unavailable':
      return 'not detected'
    case 'not_applicable':
      return 'not applicable'
    default:
      return dependency.version
  }
}

const hardwareDependencyDisplayName = (dependencyName: string): string => {
  if (dependencyName === 'driver') return 'driver'
  if (dependencyName === 'metal') return 'Metal'
  if (dependencyName === 'nvml-library') return 'NVML library'
  if (dependencyName === 'cuda') return 'CUDA driver'
  if (dependencyName === 'cuda-toolkit') return 'CUDA toolkit'
  if (dependencyName === 'nvidia-container-toolkit') return 'NVIDIA Container Toolkit'
  if (dependencyName === 'dcgm-exporter') return 'DCGM exporter'
  return dependencyName
}

// The responsibility surface (docs/proposals/operator-responsibility-
// surface.md): the boundary is containerization, and the form is a fact
// the node's detection determined from what it found, carried on the
// wire. The panel groups by the field and never re-derives a form from a
// name; a row whose form is unspecified (a gate that could not run) renders
// after the groups, without a heading, rather than being guessed into one.
const hardwareDependencyGroup = (dependency: NodeProviderDependencyVersion):
  'host' | 'containerized' | 'unspecified' => {
  return dependency.form ?? 'unspecified'
}

// Every row's one-sentence gloss: what it is, in operator terms, answering
// what breaks if it is ignored. No em dashes in any UI string; the gloss
// rides the row's hover title and the details dialog alike.
const hardwareDependencyGloss = (dependencyName: string): string => {
  switch (dependencyName) {
    case 'driver':
      return 'The one NVIDIA piece that must live on the machine. Everything else can be packaged.'
    case 'metal':
      return 'The GPU interface Apple builds into the system. It arrives with macOS, never installed separately.'
    case 'nvml-library':
      return 'The driver\'s monitoring interface. It is installed with the driver, never separately.'
    case 'cuda':
      return 'The highest CUDA version this machine\'s driver supports. The ceiling for anything running here; not an installation.'
    case 'cuda-toolkit':
      return 'A developer installation on the machine (the nvcc compiler and its libraries). Only direct-process GPU engines that use the host\'s CUDA need it; container engines bring their own.'
    case 'nvidia-container-toolkit':
      return 'The glue that lets containers use the GPUs. Installed once beside Docker, not engine-related.'
    case 'dcgm-exporter':
      return 'The health monitoring container, packaged and versioned as an image the platform pins. Not an installation on the machine.'
    default:
      return ''
  }
}

// The engine presence checks (the engine counterpart of the hardware
// check): every engine the node can start as a host process, checked by the
// node through the same discovery a replica launch runs — detected with the
// version the engine itself reports, or absent with a cross whose reason
// and install step open from the info icon beside it. `null` (a node that has
// not said hello yet) renders no block, never an empty one that
// would read as "checked and found nothing".
const engineDetectionsForNode = (node: InferenceNodeOverview): NodeInferenceEngineDetection[] =>
  node.inference_engine_detections ?? []

// The engine's operator-facing name — the same words `onprem-ai-node doctor` renders.
const engineDisplayName = (engineName: string): string => {
  if (engineName === 'INFERENCE_ENGINE_LLAMA_SERVER') return 'llama.cpp'
  if (engineName === 'INFERENCE_ENGINE_MLX_LM') return 'MLX-LM'
  if (engineName === 'INFERENCE_ENGINE_OMLX') return 'oMLX'
  if (engineName === 'INFERENCE_ENGINE_OLLAMA') return 'Ollama'
  return engineName
}

const engineDetectionMark = (detection: NodeInferenceEngineDetection): string => {
  if (detection.status === 'detected') {
    return detection.version
      ? `✓ detected, version ${detection.version}`
      : '✓ detected (version not reported)'
  }
  if (detection.status === 'not_detected') {
    // An absent engine is a fact, not a fault: the cross is muted, and the
    // reason with its install step opens from the info icon beside it.
    return '✗'
  }
  return 'CHECK DID NOT COMPLETE'
}

// The engine info dialog: the full reason behind a row's info icon — the
// node's own operator-facing text, what was looked for and the next step,
// never a headline cut of it.
const engineInfoOpen = ref(false)
const engineInfo = ref<NodeInferenceEngineDetection | null>(null)
// The container-runtime probe's evidence dialog: the node's own reason and
// what each check returned, the same transparency the engine dialogs give.
/** The deploy profiles ready to deploy on this node, as the control plane decided;
 * null until the downloads snapshot has arrived. */
function readyToDeployOf(inferenceNodeId: string): ReadyToDeployDeployProfile[] | null {
  const snapshot = liveStats.modelArtifactInventory
  if (snapshot === null) return null
  return snapshot.inference_nodes_by_id[inferenceNodeId]?.ready_to_deploy_deploy_profiles ?? []
}

/** Deploy opens the profile on its own page, as the Models page's Deploy does. */
function openDeployPage(profile: ReadyToDeployDeployProfile): void {
  void router.push({
    name: RouteNames.Deploy,
    query: { catalog: profile.model_catalog_id, profile: profile.deploy_profile_path },
  })
}

/** The cached model whose Delete is in flight, so its menu shows it is busy. */
const removingCachedModelKey = ref<string | null>(null)

function cachedModelKey(inferenceNodeId: string, profile: ReadyToDeployDeployProfile): string {
  return `${inferenceNodeId}/${profile.model_catalog_id}/${profile.deploy_profile_path}`
}

/** Delete a cached model's downloads on this node. The control plane removes the
 * weights and images only it needs and keeps the ones another model there needs too. */
async function deleteCachedModel(
  node: InferenceNodeOverview,
  profile: ReadyToDeployDeployProfile,
): Promise<void> {
  const name = profile.deploy_profile_display_name ?? profile.deploy_profile_path
  if (!globalThis.confirm(
    `Delete the downloads of ${name} on ${node.display_name}? Its model weights and container `
    + 'images are removed from this inference node, except those another model there needs '
    + 'too. Downloading it again takes as long as the first time.',
  )) return
  const key = cachedModelKey(node.inference_node_id, profile)
  removingCachedModelKey.value = key
  try {
    const result = await removeDeployProfileArtifacts({
      inference_node_id: node.inference_node_id,
      model_catalog_id: profile.model_catalog_id,
      deploy_profile_path: profile.deploy_profile_path,
    })
    const kept = result.kept_model_weight_keys.length + result.kept_model_image_ids.length
    toast.success(
      `Deleting ${name} from ${node.display_name}`,
      kept === 0
        ? undefined
        : { description: `${kept} download${kept === 1 ? '' : 's'} another model on this inference node needs ${kept === 1 ? 'stays' : 'stay'}.` },
    )
  } catch (error: unknown) {
    showFailureToast(`Could not delete ${name} from ${node.display_name}`, error)
  } finally {
    if (removingCachedModelKey.value === key) removingCachedModelKey.value = null
  }
}

/** The node whose nickname the dialog edits; null while it is closed. */
// The grace period's countdown: a clock that ticks once a second while the page is
// open, and the time left to the deadline the node reported.
const maintenanceClock = ref(Date.now())
const maintenanceClockTimer = setInterval(() => { maintenanceClock.value = Date.now() }, 1000)
onUnmounted(() => clearInterval(maintenanceClockTimer))

const maintenanceCountdown = (node: InferenceNodeOverview): string | null => {
  const ends = node.maintenance?.phase === 'entering-maintenance' ? node.maintenance.grace_period_ends_at : null
  if (ends === null || ends === undefined) return null
  const deadline = Date.parse(ends)
  if (Number.isNaN(deadline)) return null
  const seconds = Math.max(0, Math.ceil((deadline - maintenanceClock.value) / 1000))
  return seconds > 0 ? formatEta(seconds) : 'a moment'
}

// The Start maintenance dialog: the node, the operator's note and grace period.
const maintenanceNode = ref<InferenceNodeOverview | null>(null)
const maintenanceNote = ref('')
const maintenanceGracePeriodSeconds = ref(180)
const maintenanceSaving = ref(false)
// The nodes whose maintenance command is on its way: their Start and End stay
// disabled until the answer, so a second click does not send a second command;
// other nodes take commands meanwhile.
const maintenanceCommandNodeIds = ref(new Set<string>())
const markMaintenanceCommand = (inferenceNodeId: string, pending: boolean): void => {
  const next = new Set(maintenanceCommandNodeIds.value)
  if (pending) next.add(inferenceNodeId)
  else next.delete(inferenceNodeId)
  maintenanceCommandNodeIds.value = next
}

const openMaintenanceDialog = (node: InferenceNodeOverview): void => {
  maintenanceNode.value = node
  maintenanceNote.value = ''
  maintenanceGracePeriodSeconds.value = 180
}

const startMaintenance = async (): Promise<void> => {
  const node = maintenanceNode.value
  if (node === null) return
  maintenanceSaving.value = true
  markMaintenanceCommand(node.inference_node_id, true)
  try {
    const note = maintenanceNote.value.trim()
    await startInferenceNodeMaintenance(node.inference_node_id, note === '' ? null : note, maintenanceGracePeriodSeconds.value)
    toast.success(`${node.display_name} enters maintenance`, {
      description: 'Its card shows when it stops its models and jobs.',
    })
    maintenanceNode.value = null
  } catch (err: unknown) {
    showFailureToast(`Could not start the maintenance of ${node.display_name}`, err)
  } finally {
    maintenanceSaving.value = false
    markMaintenanceCommand(node.inference_node_id, false)
  }
}

const endMaintenance = async (node: InferenceNodeOverview): Promise<void> => {
  if (maintenanceCommandNodeIds.value.has(node.inference_node_id)) return
  markMaintenanceCommand(node.inference_node_id, true)
  try {
    await endInferenceNodeMaintenance(node.inference_node_id)
    toast.success(`${node.display_name} takes work again`, {
      description: 'Its models are starting.',
    })
  } catch (err: unknown) {
    showFailureToast(`Could not end the maintenance of ${node.display_name}`, err)
  } finally {
    markMaintenanceCommand(node.inference_node_id, false)
  }
}

const nicknameNode = ref<InferenceNodeOverview | null>(null)
const nicknameDraft = ref('')
const nicknameSaving = ref(false)

function openNicknameDialog(node: InferenceNodeOverview): void {
  nicknameNode.value = node
  nicknameDraft.value = node.nickname ?? ''
}

/** Save the nickname, or remove it with null. The page shows the new name once the
 * control plane's next inventory snapshot carries it. */
async function saveNickname(nickname: string | null): Promise<void> {
  const node = nicknameNode.value
  if (node === null || nicknameSaving.value) return
  nicknameSaving.value = true
  try {
    await setInferenceNodeNickname(node.inference_node_id, nickname)
    toast.success(nickname === null
      ? `${node.hostname} is shown by its hostname again`
      : `${node.hostname} is now shown as ${nickname.trim()}`)
    nicknameNode.value = null
  } catch (error: unknown) {
    showFailureToast(`Could not change the nickname of ${node.display_name}`, error)
  } finally {
    nicknameSaving.value = false
  }
}

const runtimeProbeInfo = ref<NodeContainerRuntimeProbe | null>(null)
const runtimeProbeNodeName = ref('')
const openEngineInfo = (detection: NodeInferenceEngineDetection): void => {
  engineInfo.value = detection
  engineInfoOpen.value = true
}

const engineDetectionClass = (status: NodeInferenceEngineDetection['status']): string => {
  if (status === 'detected') return 'text-emerald-600'
  if (status === 'unspecified') return 'text-amber-600'
  // An absent engine is a fact, not a fault: muted, never the red of a
  // broken capability.
  return 'text-muted-foreground'
}

// Deploy profiles, for a replica row's display name and logo
const catalogDeployProfiles = ref<NodeCatalogDeployProfile[]>([])

let catalogPollInterval: ReturnType<typeof setInterval> | null = null

const fetchCatalogDeployProfiles = async (): Promise<void> => {
  try {
    const listed = await fetchModelCatalogDeployProfiles<NodeCatalogDeployProfile>()
    catalogDeployProfiles.value = listed.deployProfiles
    error.value = null
  } catch (err) {
    error.value = apiFailureOf(err, 'The deploy profiles could not be loaded')
    console.error('Failed to fetch the deploy profile list:', err)
  }
}

const setAdministrativeState = async (
  node: InferenceNodeOverview,
  administrativeState: 'active' | 'removed',
): Promise<void> => {
  try {
    await setInferenceNodeAdministrativeState(
      node.inference_node_id,
      administrativeState,
    )
    // The authoritative update arrives through inference_node_inventory.
  } catch (err: unknown) {
    error.value = apiFailureWithDiagnosticsOf(
      err,
      'Failed to update inference node',
    )
  }
}

// The software update flow: the dialog's target, and the live notices. The
// notices arrive on the channel InfrastructurePage subscribes to; the badge
// beside the version shows the phase while an update is in flight, and the
// toast carries the node's own operator wording for every phase change.
const softwareUpdateNode = ref<InferenceNodeOverview | null>(null)

const SOFTWARE_UPDATE_PHASE_LABELS: Record<string, string> = {
  downloading: 'Updating',
  verifying: 'Updating',
  installing: 'Updating',
  switching: 'Restarting',
  healthy: 'Updated',
  'rolled-back': 'Rolled back',
  failed: 'Update failed',
}

const softwareUpdateNoticeFor = (inferenceNodeId: string) => {
  const notices = liveStats.softwareUpdateNotices
  for (let index = notices.length - 1; index >= 0; index -= 1) {
    if (notices[index]!.inference_node_id === inferenceNodeId) {
      return notices[index]!
    }
  }
  return null
}

// The badge shows while the latest phase is in flight, and for the terminal
// phases until the inventory's version catches up (or ten minutes pass, so a
// stale terminal phase never lingers forever).
const softwareUpdatePhaseFor = (inferenceNodeId: string): string | null => {
  const notice = softwareUpdateNoticeFor(inferenceNodeId)
  if (!notice) return null
  const ageMilliseconds =
    Date.now() - new Date(notice.occurred_at).getTime()
  if (ageMilliseconds > 10 * 60 * 1000) return null
  return SOFTWARE_UPDATE_PHASE_LABELS[notice.phase] ?? null
}

// A toast for every notice: the operator wording is the node's, and the
// phases are the contract's stable vocabulary.
watch(
  () => liveStats.softwareUpdateNotices.length,
  (_newLength, previousLength) => {
    if (previousLength === undefined) return
    for (const notice of liveStats.softwareUpdateNotices.slice(previousLength)) {
      const node =
        liveStats.inferenceNodeInventory?.inference_nodes_by_id[notice.inference_node_id]?.overview
      const nodeName = node?.hostname ?? 'an inference node'
      if (notice.phase === 'failed') {
        toast.error(`Software update on ${nodeName} did not complete`, {
          description: notice.message,
        })
      } else if (notice.phase === 'rolled-back') {
        toast.warning(`Software update on ${nodeName} rolled back`, {
          description: notice.message,
        })
      } else {
        toast.info(`Software update on ${nodeName}: ${notice.phase}`, {
          description: notice.message,
        })
      }
    }
  },
)

// Restart the node's software: the node answers, then stops and is started again by its
// service, so the card shows it disconnected for a moment and then reconnected. The
// replicas it runs keep serving. The toast is the only confirmation needed here; the
// reconnect arrives through inference_node_inventory like every other change.
const restartNode = async (node: InferenceNodeOverview): Promise<void> => {
  const nodeName = node.display_name
  if (!globalThis.confirm(
    `Restart the software on inference node ${nodeName}? It disconnects for a few seconds `
    + 'and reconnects on its own; running inference services keep serving.',
  )) {
    return
  }
  try {
    await restartInferenceNode(node.inference_node_id)
    toast.success(`Inference node ${nodeName} is restarting`, {
      description: 'It reconnects on its own within a minute.',
    })
  } catch (err: unknown) {
    // The report link rides the toast whenever the control plane wrote one; an
    // unexpected failure the interceptor already toasted is not shown twice.
    showFailureToast(`Could not restart inference node ${nodeName}`, err)
  }
}

const removeNode = async (node: InferenceNodeOverview): Promise<void> => {
  const nodeName = node.display_name
  if (!globalThis.confirm(
    `Remove inference node ${nodeName}? It disconnects and can no longer connect; its `
    + 'certificate is revoked. To use it again, choose List removed nodes in the page menu, '
    + 'then Add back... on it.',
  )) {
    return
  }
  await setAdministrativeState(node, 'removed')
}

// Deploy profile display name, subtitle, and logo (the marker's display block) per deploy
// profile id, for the replica list.
// The catalog itself stays HTTP-polled (see fetchCatalogDeployProfiles); only the deployed
// state is live.
const deployProfilesById = computed<Record<string, Pick<DeployProfileDisplay, 'name' | 'subtitle' | 'logo_url'>>>(
  () => Object.fromEntries(
    catalogDeployProfiles.value.map((config) => [
      config.deploy_profile_path,
      {
        name: config.display.name,
        subtitle: config.display.subtitle,
        logo_url: config.display.logo_url,
      },
    ]),
  ),
)

// An inference node joins by dialing this control plane, so "add" means showing the
// operator the command to run over there -- there is no control-plane-side registration
// call to make and no node to await a response from.
const adoptionBusy = ref(false)
const adoptionErrors = ref<Record<string, ApiFailure | null>>({})

/** The node's unresolved hardware fingerprint proposal, the only state the
 * banner renders: a resolved proposal shows nothing further to answer. */
function adoptionProposalOf(node: InferenceNodeOverview): HardwareFingerprintProposalView | null {
  const proposal = node.hardware_fingerprint_proposal
  if (proposal === null || proposal.resolution !== null) return null
  if (proposal.match_status !== 'single_candidate' && proposal.match_status !== 'ambiguous') return null
  return proposal
}

/** The tier's operator words: what the machine was recognized by. */
function adoptionTierWords(tier: string | null): string {
  switch (tier) {
    case 'tpm-endorsement-key':
      return 'its TPM security chip'
    case 'product-uuid':
      return 'its built-in firmware id'
    case 'system-serial':
      return 'its serial number'
    case 'board-serial':
      return 'its mainboard serial number'
    case 'chassis-serial':
      return 'its chassis serial number'
    case 'machine-id':
      return 'its operating system id'
    case 'gpu-uuid-set':
      return 'its GPU ids'
    case 'disk-serial-set':
      return 'its disk serial numbers'
    case 'mac-address-set':
      return 'its network addresses'
    default:
      return 'its hardware fingerprint'
  }
}


function formatLastContact(lastContactAt: string | null | undefined): string {
  if (lastContactAt === null || lastContactAt === undefined) return 'never'
  return new Date(lastContactAt).toLocaleString()
}

async function confirmAdoption(node: InferenceNodeOverview): Promise<void> {
  adoptionBusy.value = true
  adoptionErrors.value[node.inference_node_id] = null
  try {
    await confirmIdentityAdoption(node.inference_node_id)
  } catch (error: unknown) {
    adoptionErrors.value[node.inference_node_id] = apiFailureWithDiagnosticsOf(error)
  } finally {
    adoptionBusy.value = false
  }
}

async function declineAdoption(node: InferenceNodeOverview): Promise<void> {
  adoptionBusy.value = true
  adoptionErrors.value[node.inference_node_id] = null
  try {
    await declineIdentityAdoption(node.inference_node_id)
  } catch (error: unknown) {
    adoptionErrors.value[node.inference_node_id] = apiFailureWithDiagnosticsOf(error)
  } finally {
    adoptionBusy.value = false
  }
}

function adoptionErrorOf(inferenceNodeId: string): ApiFailure | null {
  return adoptionErrors.value[inferenceNodeId] ?? null
}

const addInferenceNodeOpen = ref(false)
// The removed node the dialog adds back; null adds a new machine.
const addBackNodeName = ref<string | null>(null)
const onAddNode = (): void => {
  addBackNodeName.value = null
  addInferenceNodeOpen.value = true
}

// The removed inference nodes (page menu, List removed nodes). Read over HTTP: the live inventory carries the nodes in
// service only. Every inventory change (a removal, a node joining back) reads it again.
const removedNodes = ref<RemovedInferenceNode[]>([])
const removedNodesLoading = ref(true)
const removedNodesError = ref<ApiFailure | null>(null)

const fetchRemovedNodes = async (): Promise<void> => {
  try {
    removedNodes.value = await listRemovedInferenceNodes()
    removedNodesError.value = null
  } catch (err: unknown) {
    removedNodesError.value = apiFailureWithDiagnosticsOf(
      err,
      'Could not read the removed inference nodes',
    )
  } finally {
    removedNodesLoading.value = false
  }
}

watch(
  () => liveStats.inferenceNodeInventory,
  () => {
    void fetchRemovedNodes()
  },
  { immediate: true },
)

const formatRemovedAt = (iso: string): string =>
  new Date(iso).toLocaleString('en-GB', {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
  })

const removedNodesDialogOpen = ref(false)

const openAddBack = (removed: RemovedInferenceNode): void => {
  // One dialog at a time: the list closes, and the add-back command opens.
  removedNodesDialogOpen.value = false
  addBackNodeName.value = removed.display_name
  addInferenceNodeOpen.value = true
}

// Every card's detail body hangs on one page-wide state: which tab is
// selected, '' for none. The tab and the name search live in the address
// (/servers/<tab>, ?search=), so a link or a reload shows the same view:
// /servers/none is the collapsed state. Without a tab in the path the page opens
// on the tab chosen last, kept in this browser's localStorage, or on Work the
// first time.
const DETAIL_TABS = ['work', 'load', 'machine', 'config'] as const
const DEFAULT_DETAIL_TAB = 'work'
const NO_DETAIL_TAB = 'none'
const DETAIL_TAB_STORAGE_KEY = 'servers-detail-tab'

function firstQueryText(query: LocationQuery, name: string): string {
  const value = query[name]
  const first = Array.isArray(value) ? value[0] : value
  return typeof first === 'string' ? first : ''
}

/** A tab's name as the address and the storage spell it, to the state: '' for none,
 *  null for a name that is no tab. */
function detailTabFromName(name: string): string | null {
  if (name === NO_DETAIL_TAB) return ''
  return (DETAIL_TABS as readonly string[]).includes(name) ? name : null
}

function rememberedDetailTab(): string {
  return detailTabFromName(localStorage.getItem(DETAIL_TAB_STORAGE_KEY) ?? '') ?? DEFAULT_DETAIL_TAB
}

/** The tab named by the path (/servers/<tab>), '' when the path names none. */
function tabParamText(params: RouteParams): string {
  const value = params.tab
  const first = Array.isArray(value) ? value[0] : value
  return typeof first === 'string' ? first : ''
}

function detailTabFromParams(params: RouteParams): string {
  return detailTabFromName(tabParamText(params)) ?? rememberedDetailTab()
}

const route = useRoute()
const detailTab = ref(detailTabFromParams(route.params))
const nodeSearch = ref(firstQueryText(route.query, 'search'))

// A link followed while the page is open (another /servers/<tab> or ?search=).
// The page stays alive while another one is shown; that page's address is not ours.
const onServersPage = (): boolean => route.name === RouteNames.Servers
watch(() => route.params.tab, () => {
  if (onServersPage()) detailTab.value = detailTabFromParams(route.params)
})
watch(() => route.query, (query) => {
  if (onServersPage()) nodeSearch.value = firstQueryText(query, 'search')
})

// Once the operator changes the tab or the search, the address names both, so
// the view can be linked; parameters other pages put there stay. The tab is
// remembered for the next visit.
watch([detailTab, nodeSearch], ([tab, search]) => {
  const tabName = tab === '' ? NO_DETAIL_TAB : tab
  localStorage.setItem(DETAIL_TAB_STORAGE_KEY, tabName)
  const query: Record<string, string> = {}
  for (const name of Object.keys(route.query)) {
    if (name !== 'search') query[name] = firstQueryText(route.query, name)
  }
  if (search.trim() !== '') query.search = search
  const unchanged = tabParamText(route.params) === tabName
    && firstQueryText(route.query, 'search') === (query.search ?? '')
  if (!unchanged) void router.replace({ name: RouteNames.Servers, params: { tab: tabName }, query })
})

// The tab the down arrow opens again: the one open last, or Work.
const lastOpenDetailTab = ref(detailTab.value || DEFAULT_DETAIL_TAB)
watch(detailTab, (tab) => {
  if (tab !== '') lastOpenDetailTab.value = tab
})

const setDetailTab = (tab: string): void => {
  detailTab.value = tab
}

const toggleDetails = (): void => {
  detailTab.value = detailTab.value === '' ? lastOpenDetailTab.value : ''
}

// The servers whose name (nickname or hostname) contains the search text.
const visibleNodes = computed<InferenceNodeOverview[]>(() => {
  const search = nodeSearch.value.trim().toLowerCase()
  if (search === '') return nodes.value
  return nodes.value.filter(node =>
    node.display_name.toLowerCase().includes(search)
    || node.hostname.toLowerCase().includes(search))
})

// Catalog remains HTTP-polled until its transport is redesigned; inference nodes do not.
function startCatalogPolling(): void {
  stopCatalogPolling()
  catalogPollInterval = setInterval(() => void fetchCatalogDeployProfiles(), 30000)
}

function stopCatalogPolling(): void {
  if (catalogPollInterval !== null) {
    clearInterval(catalogPollInterval)
    catalogPollInterval = null
  }
}

watch(
  () => props.active,
  (isActive) => {
    if (isActive) {
      void fetchCatalogDeployProfiles()
      startCatalogPolling()
    } else {
      stopCatalogPolling()
    }
  },
  { immediate: true }, // handles the initial visit (active=true) on mount
)

onUnmounted(() => {
  stopCatalogPolling()
})
</script>

<style>
/* Donut chart colors - light mode (dark colors) */
:root {
  --donut-model: #18181b;      /* zinc-900 */
  --donut-kv-cache: #52525b;   /* zinc-600 */
  --donut-free: #a1a1aa;       /* zinc-400 */
  --donut-stroke: #ffffff;
}

/* Donut chart colors - dark mode (light colors) */
.dark {
  --donut-model: #ffffff;      /* white */
  --donut-kv-cache: #a1a1aa;   /* zinc-400 */
  --donut-free: #52525b;       /* zinc-600 */
  --donut-stroke: #000000;
}
</style>

<style scoped>
.donut-dark {
  --vis-donut-segment-stroke-width: 2px;
  --vis-donut-segment-stroke-color: var(--donut-stroke);
}
</style>
