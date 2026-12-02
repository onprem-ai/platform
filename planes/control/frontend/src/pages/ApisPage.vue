<template>
  <div class="space-y-6">
    <div class="grid grid-cols-1 gap-6">
      <!-- API endpoints: the page's title, with its icon. -->
      <div class="space-y-4 min-w-0">
        <div class="flex items-center gap-2">
          <Network class="h-[22px] w-[22px] text-muted-foreground" />
          <h1 class="text-2xl font-semibold">API Endpoints</h1>
        </div>

        <div class="surface overflow-x-auto">
          <table class="w-full text-sm">
            <thead>
              <tr class="border-b">
                <th class="w-72 text-left p-3 font-medium">Throughput</th>
                <th class="w-32 text-left p-3 font-medium">Type</th>
                <th class="text-left p-3 font-medium">URL</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <!-- One chart for both endpoints: the API gateway's traffic is one
                     total, not split by the address a client used, so the cell
                     spans the LAN and Public rows. -->
                <td rowspan="2" class="pb-3 pl-3 pr-6 pt-0 align-middle" data-testid="gateway-traffic-cell">
                  <div class="w-72">
                    <Sparkline
                      v-if="gatewayTrafficChartLabel"
                      :data="gatewayTrafficPoints"
                      :x-domain="windowXDomain ?? undefined"
                      :data-step="windowBucketSeconds ?? undefined"
                      :height="48"
                      :square-corners="true"
                      variant="bar"
                      color="var(--foreground)"
                      :label="gatewayTrafficChartLabel"
                      unit=" B/s"
                      :show-area="true"
                      :y-min-ceiling="1"
                    >
                      <template #actions>
                        <LiveChartWindowPicker
                          :window-minutes="trafficWindowMinutes"
                          :window-minutes-choices="trafficWindowMinutesChoices"
                          :unavailable-reason="TRAFFIC_WINDOW_UNAVAILABLE_REASON"
                          test-id="traffic-chart-window"
                          @select="selectTrafficWindowMinutes"
                        />
                      </template>
                    </Sparkline>
                  </div>
                </td>
                <td class="px-3 pt-3 pb-1 align-bottom font-mono text-sm">
                  <span class="inline-flex items-center gap-4">
                    <Network class="h-4 w-4 text-muted-foreground" />
                    LAN
                  </span>
                </td>
                <td class="px-3 pt-3 pb-1 align-bottom">
                  <span v-if="gatewayLanUrl" class="inline-flex items-center gap-1">
                    <code :class="valuePillClass">{{ gatewayLanUrl }}</code>
                    <span
                      v-if="gatewayLanBaseUrlMode === 'automatic'"
                      class="text-xs text-muted-foreground"
                      title="Detected by the control plane from this machine's network address, once the API gateway answered"
                    >
                      detected
                    </span>
                    <Button
                      variant="ghost"
                      size="icon"
                      :class="copyButtonClass"
                      title="Copy LAN URL"
                      @click="copyToClipboard(gatewayLanUrl, 'LAN URL copied')"
                    >
                      <Copy class="h-3.5 w-3.5" />
                    </Button>
                  </span>
                  <span v-else-if="gatewayLanUrlNotice" class="text-xs text-muted-foreground">
                    {{ gatewayLanUrlNotice }}
                    <router-link
                      :to="{ name: RouteNames.Config }"
                      class="underline-offset-2 hover:underline"
                    >
                      Set it manually on the Configuration page.
                    </router-link>
                  </span>
                  <span v-else class="text-muted-foreground">Not configured.</span>
                </td>
              </tr>
              <tr>
                <td class="p-3 font-mono text-sm">
                  <span class="inline-flex items-center gap-4">
                    <Globe class="h-4 w-4 text-muted-foreground" />
                    Public
                  </span>
                </td>
                <td class="p-3">
                  <span v-if="gatewayPublicUrl" class="inline-flex items-center gap-1">
                    <code :class="valuePillClass">{{ gatewayPublicUrl }}</code>
                    <Button
                      variant="ghost"
                      size="icon"
                      :class="copyButtonClass"
                      title="Copy public URL"
                      @click="copyToClipboard(gatewayPublicUrl, 'Public URL copied')"
                    >
                      <Copy class="h-3.5 w-3.5" />
                    </Button>
                  </span>
                  <router-link
                    v-else
                    :to="{ name: RouteNames.Config }"
                    class="text-muted-foreground underline-offset-2 hover:underline"
                  >
                    Set in configuration page
                  </router-link>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- API paths table -->
      <div class="space-y-4">
        <div class="flex items-center justify-between">
          <h2 class="text-xl font-semibold">API Paths</h2>
          <div class="flex items-center gap-2">
            <Button variant="outline" size="sm" class="gap-1.5 text-xs" @click="navigateToPage(RouteNames.Status)">
              <Activity class="h-4 w-4" />
              Status
            </Button>
            <Button variant="outline" size="sm" class="gap-1.5 text-xs" @click="navigateToPage(RouteNames.Models)">
              <Plus class="h-4 w-4" />
              Deploy Model
            </Button>
          </div>
        </div>

        <p v-if="gatewayUrlsError" class="text-sm text-destructive">
          Gateway endpoints unavailable: {{ gatewayUrlsError }}
        </p>

        <div class="surface overflow-x-auto">
          <table class="w-full text-sm">
            <thead>
              <tr class="border-b">
                <th class="w-72 text-left p-3 font-medium">Throughput</th>
                <th class="text-left p-3 font-medium">Model</th>
                <th class="text-left p-3 font-medium">Availability</th>
                <th class="text-left p-3 font-medium">API paths</th>
                <th class="text-left p-3 font-medium">Services</th>
                <th class="text-left p-3 font-medium">Replicas</th>
                <th class="text-left p-3 font-medium">Nodes</th>
                <th class="actions-column text-right p-3 font-medium">Actions</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="inventoryLoading">
                <td colspan="8" class="p-3 text-center text-muted-foreground">
                  Loading the inference service inventory…
                </td>
              </tr>
              <tr v-else-if="modelGroups.length === 0 && serviceAddressed.length === 0">
                <td colspan="8" class="p-3 text-center text-muted-foreground">
                  No inference services are deployed yet. Deploy a model to make it callable.
                </td>
              </tr>
              <tr
                v-for="group in modelGroups"
                :key="group.routingModelId"
                :id="deployedModelRowDomId(group.routingModelId)"
                class="border-b last:border-0"
              >
                <!-- The live chart leads the row, at one fixed width on every row and
                     in the endpoints table below, so the charts line up. -->
                <td class="pb-3 pl-3 pr-6 pt-0 align-middle">
                  <div class="w-72">
                    <!-- The chart's own menu picks its unit and the page's time
                         window (every chart on this page shares the window). -->
                    <DeployedModelChart
                      v-if="getModelChartDescriptor(group.routingModelId)"
                      :chart="getModelChartDescriptor(group.routingModelId)!"
                      :window-minutes-choices="trafficWindowMinutesChoices"
                      :window-unavailable-reason="TRAFFIC_WINDOW_UNAVAILABLE_REASON"
                      @select-metric="setModelChartMetric"
                      @select-window="selectTrafficWindowMinutes"
                    />
                    <div
                      v-else
                      class="text-xs text-muted-foreground"
                      title="No live window from the API gateway yet. It appears within seconds of a gateway publishing."
                    >
                      Waiting for the live window…
                    </div>
                  </div>
                </td>
                <td class="p-3">
                  <div class="flex items-start gap-2">
                    <ModelLogoTile
                      :logo-url="logoUrlForGroup(group)"
                      :alt="group.routingModelId"
                      size="lg"
                    />
                    <div class="min-w-0">
                      <span class="inline-flex items-center gap-1">
                        <code :class="[valuePillClass, 'whitespace-nowrap']" :title="modelTitle(group)">{{
                          group.routingModelId
                        }}</code>
                        <Button
                          variant="ghost"
                          size="icon"
                          :class="copyButtonClass"
                          title="Copy model name"
                          :data-testid="`copy-routing-model-id-${group.routingModelId}`"
                          @click="copyToClipboard(group.routingModelId, 'Model name copied')"
                        >
                          <Copy class="h-3.5 w-3.5" />
                        </Button>
                      </span>
                      <button
                        class="mt-1 block pl-2 text-xs text-muted-foreground hover:text-foreground hover:underline transition-colors text-left"
                        @click="openCurlDialog(group)"
                      >
                        Show code examples
                      </button>
                    </div>
                  </div>
                </td>
                <td class="p-3 align-middle">
                  <!-- The control plane's availability and its reason: Deploying is
                       expected work with a spinner, never a warning; amber is kept for
                       a model that answers with less than it should. -->
                  <div
                    class="flex items-center gap-1.5 text-xs whitespace-nowrap"
                    :data-testid="`model-availability-${group.routingModelId}`"
                  >
                    <Loader2
                      v-if="describeAvailability(group.availability).inProgress"
                      class="h-3 w-3 flex-shrink-0 animate-spin text-primary"
                    />
                    <span
                      v-else
                      class="h-2.5 w-2.5 rounded-full flex-shrink-0"
                      :class="describeAvailability(group.availability).dotClass"
                    />
                    <span>{{ describeAvailability(group.availability).label }}</span>
                    <!-- The reason and every replica's stage, one click away. -->
                    <InfoHint
                      :tone="availabilityTone(group.availability)"
                      :title="`Model ${group.routingModelId} is ${describeAvailability(group.availability).label.toLowerCase()}`"
                      :text="availabilityDetails(group)"
                      :data-testid="`model-availability-reason-${group.routingModelId}`"
                    >
                      <div class="space-y-4 whitespace-normal" :data-testid="`model-availability-details-${group.routingModelId}`">
                        <p v-if="availabilityModelReason(group) !== null" class="break-words">
                          {{ availabilityModelReason(group) }}
                        </p>
                        <p class="text-muted-foreground">
                          {{ group.servingReplicaCount }} of {{ group.replicas.length }}
                          {{ group.replicas.length === 1 ? 'replica is' : 'replicas are' }} serving.
                          A replica is one running copy of the model on one server.
                        </p>
                        <div
                          v-for="replica in group.replicas"
                          :key="replica.inferenceServiceReplicaId"
                          class="rounded-md border p-3"
                        >
                          <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1">
                            <dt class="text-muted-foreground">Replica</dt>
                            <dd><ShortUuid :uuid="replica.inferenceServiceReplicaId" /></dd>
                            <dt class="text-muted-foreground">Server</dt>
                            <dd>{{ replica.inferenceNodeDisplayName }}</dd>
                            <dt class="text-muted-foreground">Status</dt>
                            <dd class="flex items-center gap-1.5">
                              <span class="h-2 w-2 rounded-full" :class="describeDeployStage(replica.deployStage).dotClass" />
                              {{ describeDeployStage(replica.deployStage).label }}
                            </dd>
                          </dl>
                          <template v-if="replica.deployStageReason !== null">
                            <p class="mt-3 text-muted-foreground">Details</p>
                            <p class="mt-1 break-words leading-relaxed">{{ replica.deployStageReason }}</p>
                          </template>
                        </div>
                      </div>
                    </InfoHint>
                  </div>
                </td>
                <td class="p-3 align-middle">
                  <div class="space-y-0.5 font-mono text-[11px] text-muted-foreground">
                    <!-- Each line stays whole: method and path never break apart. -->
                    <div class="whitespace-nowrap">POST /v1/chat/completions</div>
                    <div class="whitespace-nowrap">POST /v1/messages</div>
                    <!-- Written like the two lines above: method, then path. -->
                    <div
                      class="whitespace-nowrap"
                      :data-testid="`model-path-prefix-${group.routingModelId}`"
                      title="The model name is also a path prefix: any method and any path the engine serves is forwarded unchanged, with the prefix removed, for multipart, binary, and custom APIs that cannot carry a model field in the body."
                    >ANY /{{ group.routingModelId }}/*</div>
                  </div>
                </td>
                <td class="p-3 align-middle text-xs tabular-nums">
                  <span :title="group.inferenceServiceIds.join('\n')">
                    {{ group.servingInferenceServiceCount }}/{{ group.inferenceServiceIds.length }} serving
                  </span>
                </td>
                <td class="p-3 align-middle text-xs tabular-nums">
                  <span
                    :title="
                      group.replicas
                        .map((replica) => `${replica.phaseLabel} (${replica.inferenceNodeDisplayName})`)
                        .join('\n')
                    "
                  >
                    {{ group.servingReplicaCount }}/{{ group.replicas.length }} serving
                  </span>
                </td>
                <td class="p-3 align-middle text-xs">
                  <div
                    v-for="node in group.inferenceNodes"
                    :key="node.inferenceNodeId"
                    :title="node.inferenceNodeId"
                  >
                    {{ node.displayName }}
                  </div>
                </td>
                <td class="p-3 text-right">
                  <ModelIntegrationMenu :context="modelIntegrationContext(group)" />
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- Services with no model name: reachable only through the inference API
             tunnel, by their inference service id. They are listed separately and
             never given an invented name. -->
        <div v-if="serviceAddressed.length > 0" class="space-y-3">
          <h3 class="text-sm font-semibold text-muted-foreground">
            Inference services without a model name
          </h3>
          <div class="surface overflow-x-auto">
            <table class="w-full text-sm">
              <thead>
                <tr class="border-b">
                  <th class="text-left p-3 font-medium">Inference service</th>
                  <th class="text-left p-3 font-medium">Replicas</th>
                  <th class="text-left p-3 font-medium">Inference nodes</th>
                  <th class="text-left p-3 font-medium">Ingress</th>
                </tr>
              </thead>
              <tbody>
                <tr
                  v-for="service in serviceAddressed"
                  :key="service.inferenceServiceId"
                  class="border-b last:border-0"
                >
                  <td class="p-3">
                    <code :class="valuePillClass" :title="service.inferenceServiceId">{{
                      service.inferenceServiceId
                    }}</code>
                    <div class="mt-1 pl-2 text-[11px] text-muted-foreground">
                      from deploy profile
                      <DeployProfileMention
                        :model-catalog-id="service.modelCatalogId"
                        :deploy-profile-path="service.deployProfilePath"
                      />
                    </div>
                  </td>
                  <td class="p-3 align-middle text-xs">
                    <div
                      v-for="replica in service.replicas"
                      :key="replica.inferenceServiceReplicaId"
                      :title="replica.inferenceServiceReplicaId"
                    >
                      {{ replica.phaseLabel }}
                    </div>
                  </td>
                  <td class="p-3 align-middle text-xs">
                    <div v-for="node in service.inferenceNodes" :key="node.inferenceNodeId">
                      {{ node.displayName }}
                    </div>
                  </td>
                  <td class="p-3 align-middle">
                    <span class="inline-flex items-center gap-1">
                      <code class="font-mono text-[11px] text-muted-foreground">{{
                        service.debugServicePath ?? 'N/A'
                      }}</code>
                      <Button
                        variant="ghost"
                        size="icon"
                        :class="copyButtonClass"
                        :disabled="service.debugServicePath === null"
                        :title="
                          service.debugServicePath === null
                            ? 'No path was recorded for this service; deploy it again'
                            : 'Copy path'
                        "
                        @click="copyToClipboard(service.debugServicePath ?? '', 'Path copied')"
                      >
                        <Copy class="h-3.5 w-3.5" />
                      </Button>
                    </span>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </div>

    <!-- API gateway keys -->
    <div class="space-y-4">
      <div class="flex items-center gap-2">
        <h2 class="mr-auto text-xl font-semibold">API Gateway Keys</h2>
        <Button
          v-if="auth.can('api-gateway-keys:write')"
          variant="outline"
          size="sm"
          class="gap-1.5 text-xs"
          @click="openCreateKeyDialog"
          :disabled="apiKeysLoading"
        >
          <Plus class="h-4 w-4" />
          Add key
        </Button>
        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <Button
              variant="outline"
              size="sm"
              class="px-2"
              title="More options"
              data-testid="api-gateway-keys-menu"
            >
              <Menu class="h-4 w-4" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="min-w-[160px]">
            <DropdownMenuSub v-model:open="apiKeysShowSubmenuOpen">
              <DropdownMenuSubTrigger class="text-xs cursor-pointer">
                Show
              </DropdownMenuSubTrigger>
              <DropdownMenuPortal>
                <DropdownMenuSubContent class="min-w-[160px]">
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    data-testid="api-gateway-keys-show-revoked"
                    @click="toggleApiKeysFilter('includeRevoked')"
                  >
                    <Check v-if="apiKeysFilter.includeRevoked" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    Revoked Keys
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    data-testid="api-gateway-keys-show-system"
                    @click="toggleApiKeysFilter('includeSystem')"
                  >
                    <Check v-if="apiKeysFilter.includeSystem" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    System Keys
                  </DropdownMenuItem>
                </DropdownMenuSubContent>
              </DropdownMenuPortal>
            </DropdownMenuSub>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      <div
        v-if="apiKeysError"
        class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
      >
        {{ apiKeysError }}
      </div>

      <div
        v-if="revealedKey"
        class="relative rounded-md border border-emerald-500/40 bg-emerald-500/10 p-3 pr-10 space-y-2"
      >
        <Button
          variant="ghost"
          size="icon"
          class="absolute right-1.5 top-1.5 h-6 w-6"
          title="Close"
          aria-label="Close"
          @click="revealedKey = null"
        >
          <X class="h-3.5 w-3.5" />
        </Button>
        <p class="text-sm font-medium">
          The new key for "{{ revealedKey.name }}" -- copy it now, it will not be shown
          again{{
            revealedKey.secret_stored
              ? ' here; an administrator can reveal it from the stored copy'
              : ''
          }}:
        </p>
        <SecretValueField
          :value="revealedKey.key"
          label="API gateway key"
          test-id="api-gateway-key-created-key"
        />
      </div>

      <div class="surface overflow-x-auto">
        <table class="w-full text-sm">
          <thead>
            <tr class="border-b">
              <th class="text-left p-3 font-medium">Name</th>
              <th class="text-left p-3 font-medium">Key</th>
              <th class="text-left p-3 font-medium">Created by</th>
              <th class="text-left p-3 font-medium">Created</th>
              <th class="text-left p-3 font-medium">Last used</th>
              <th class="text-left p-3 font-medium">Tokens</th>
              <th class="text-left p-3 font-medium">Status</th>
              <th class="actions-column text-right p-3 font-medium">Actions</th>
            </tr>
          </thead>
          <tbody>
            <tr v-if="apiKeysLoading && apiKeys.length === 0">
              <td colspan="8" class="p-3 text-center text-muted-foreground">
                Loading...
              </td>
            </tr>
            <tr v-else-if="apiKeys.length === 0">
              <td colspan="8" class="p-3 text-center text-muted-foreground">
                {{ apiKeysEmptyMessage }}
              </td>
            </tr>
            <tr
              v-for="apiKey in apiKeys"
              :key="apiKey.api_gateway_key_id"
              class="border-b last:border-0"
            >
              <td class="p-3">
                <code :class="valuePillClass">{{ apiKey.name }}</code>
              </td>
              <td
                class="p-3 font-mono text-xs text-muted-foreground"
                :title="
                  apiKey.secret_stored
                    ? 'A prefix for display. An encrypted copy of the secret exists; an administrator can reveal it, one key at a time.'
                    : 'Only a prefix is kept; the secret is shown once, when the key is made.'
                "
              >
                {{ apiKey.key_prefix }}…
                <span
                  v-if="apiKey.secret_stored"
                  class="ml-2 inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 font-sans text-[10px] font-medium text-muted-foreground"
                >
                  <Lock class="h-3 w-3" />
                  stored
                </span>
              </td>
              <td class="p-3 text-xs">{{ apiKey.created_by_username }}</td>
              <td
                class="p-3 text-xs text-muted-foreground tabular-nums"
                :title="apiKey.created_at"
              >
                {{ formatKeyDate(apiKey.created_at) }}
              </td>
              <td
                class="p-3 text-xs text-muted-foreground tabular-nums"
                :title="
                  apiKey.last_used_at
                    ? `The engine reported a request with this key at ${apiKey.last_used_at}.`
                    : 'No request has been counted for this key, or usage could not be read from the metrics store.'
                "
              >
                {{ formatLastUsed(apiKey.last_used_at) }}
              </td>
              <td
                class="p-3 text-left text-xs text-muted-foreground tabular-nums"
                title="The tokens the engines reported for requests made with this key."
              >
                {{ apiKey.total_tokens === null ? '--' : formatTokenCount(apiKey.total_tokens) }}
              </td>
              <td class="p-3 align-middle text-xs">
                <span v-if="apiKey.revoked_at === null" class="inline-flex items-center gap-1.5">
                  <span class="h-2.5 w-2.5 rounded-full bg-emerald-500" />
                  Active
                </span>
                <span v-else class="inline-flex items-center gap-1.5" :title="apiKey.revoked_at">
                  <span class="h-2.5 w-2.5 rounded-full bg-amber-500" />
                  Revoked
                </span>
              </td>
              <!-- Every action is always drawn (DEVELOPMENT.md, UI); each is disabled
                   with the control plane's reason when the signed-in user cannot run it
                   on this key. -->
              <td class="p-3 text-right">
                <DropdownMenu>
                  <DropdownMenuTrigger as-child>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      class="size-6"
                      :title="`Actions for ${apiKey.name}`"
                      :aria-label="`Actions for ${apiKey.name}`"
                      :data-testid="`api-gateway-key-actions-${apiKey.name}`"
                    >
                      <MoreHorizontal class="h-4 w-4" />
                    </Button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="end" class="min-w-[160px]">
                    <DropdownMenuItem
                      class="cursor-pointer text-xs"
                      :data-testid="`show-api-gateway-key-${apiKey.name}`"
                      :disabled="apiKey.secret_unavailable_reason !== null"
                      @click="showApiGatewayKey(apiKey)"
                    >
                      <Eye class="h-3.5 w-3.5" />
                      Show Key
                      <Tooltip v-if="apiKey.secret_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="apiKey.secret_unavailable_reason"
                            :data-testid="`show-api-gateway-key-unavailable-${apiKey.name}`"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ apiKey.secret_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      class="cursor-pointer text-xs"
                      :data-testid="`regenerate-api-gateway-key-${apiKey.name}`"
                      :disabled="apiKey.regenerate_unavailable_reason !== null"
                      @click="openRegenerateKeyDialog(apiKey)"
                    >
                      <RefreshCw class="h-3.5 w-3.5" />
                      Regenerate
                      <Tooltip v-if="apiKey.regenerate_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="apiKey.regenerate_unavailable_reason"
                            :data-testid="`regenerate-api-gateway-key-unavailable-${apiKey.name}`"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ apiKey.regenerate_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                    <DropdownMenuSeparator />
                    <DropdownMenuItem
                      class="cursor-pointer text-xs text-destructive focus:text-destructive"
                      :data-testid="`revoke-api-gateway-key-${apiKey.name}`"
                      :disabled="apiKey.revoke_unavailable_reason !== null"
                      @click="revokeKey(apiKey)"
                    >
                      <Ban class="h-3.5 w-3.5" />
                      Revoke
                      <Tooltip v-if="apiKey.revoke_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="apiKey.revoke_unavailable_reason"
                            :data-testid="`revoke-api-gateway-key-unavailable-${apiKey.name}`"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ apiKey.revoke_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>

    <!-- Create key dialog -->
    <Dialog :open="createKeyDialogOpen" @update:open="(value: boolean) => { if (!value) createKeyDialogOpen = false }">
      <DialogContent class="max-w-md">
        <DialogHeader>
          <DialogTitle>Add API gateway key</DialogTitle>
          <DialogDescription>
            Key names are lowercase letters, digits, and hyphens. The secret is generated
            here and shown once -- there is deliberately no field for supplying one,
            because an operator-chosen key is a password, not an API gateway key.
          </DialogDescription>
        </DialogHeader>
        <div class="space-y-4 py-2">
          <div class="space-y-2">
            <Label for="api-key-name">Name</Label>
            <Input
              id="api-key-name"
              v-model="newKeyName"
              placeholder="ci-pipeline"
              @keydown.enter="handleCreateKey"
            />
          </div>
          <!-- The opt-in. This is the only moment the choice exists: the secret is
               generated by this request, and cannot be recovered afterwards. -->
          <div class="flex items-start gap-3 rounded-md border p-3">
            <Switch id="store-secret-value" v-model="newKeyStoreSecret" class="mt-0.5" />
            <div class="space-y-1">
              <Label for="store-secret-value" class="cursor-pointer">Store API secret value</Label>
              <p class="text-xs text-muted-foreground">
                Keep an encrypted copy so the playground and code examples can offer this
                key. Off by default. An administrator can read the copy back one key at a
                time; revoking the key clears it.
              </p>
            </div>
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" @click="createKeyDialogOpen = false">Cancel</Button>
          <Button @click="handleCreateKey" :disabled="apiKeysLoading || !newKeyName.trim()">
            Create key
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- Regenerate key dialog: the one moment an existing key's storage choice can
         change, because the new secret exists only now. -->
    <Dialog
      :open="regenerateKeyDialogOpen"
      @update:open="(value: boolean) => { if (!value) regenerateKeyDialogOpen = false }"
    >
      <DialogContent class="max-w-md">
        <DialogHeader>
          <DialogTitle>Regenerate "{{ regenerateTarget?.name }}"</DialogTitle>
          <DialogDescription>
            A new secret is generated and the old one stops working the moment it is
            replaced -- there is no grace period, because the one reason to regenerate is
            that the old secret is somewhere it should not be.
          </DialogDescription>
        </DialogHeader>
        <div class="flex items-start gap-3 rounded-md border p-3">
          <Switch id="regenerate-store-secret" v-model="regenerateStoreSecret" class="mt-0.5" />
          <div class="space-y-1">
            <Label for="regenerate-store-secret" class="cursor-pointer">
              Store API secret value
            </Label>
            <p class="text-xs text-muted-foreground">
              Starts on this key's current choice. Turning it on is the way to start
              keeping a copy -- the old secret cannot be recovered to store, only this
              new one can.
            </p>
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" @click="regenerateKeyDialogOpen = false">Cancel</Button>
          <Button @click="handleRegenerateKey" :disabled="apiKeysLoading">Regenerate</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- A key read back from its stored copy, masked until the operator asks to see
         it; it lives only in this dialog's state and is dropped when it closes. -->
    <Dialog
      :open="shownApiGatewayKey !== null"
      @update:open="(open: boolean) => { if (!open) shownApiGatewayKey = null }"
    >
      <DialogContent v-if="shownApiGatewayKey !== null" class="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{{ shownApiGatewayKey.name }}</DialogTitle>
          <DialogDescription>
            Anyone holding this API gateway key can call the models through the API
            gateway. Keep it secret; showing it is recorded in the audit log.
          </DialogDescription>
        </DialogHeader>
        <SecretValueField
          :value="shownApiGatewayKey.key"
          label="API gateway key"
          test-id="api-gateway-key-shown-key"
        />
        <DialogFooter>
          <Button @click="shownApiGatewayKey = null">Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <CurlExamplesDialog ref="curlDialogRef" />
  </div>
</template>

<script setup lang="ts">
/**
 * What clients can call, and how.
 *
 * The API gateway keys here are the ones the API gateway actually checks, reading the same
 * PostgreSQL this control plane writes: revoking a key takes effect on the very next
 * request. A secret appears once, at creation or regeneration, and never again in a
 * list, a log, or an error report -- so this page can show who made which key without
 * being able to hand out any of them. The one exception is deliberate and opt-in:
 * "Store API secret value" keeps an AES-GCM-encrypted copy that only an
 * administrator's per-key reveal reads back, so the playground and the code examples
 * can offer a working key.
 *
 * The deployed-model table is derived from the `inference_service_inventory` live
 * channel -- the same authoritative inventory every other page reads -- rather than
 * from a gateway route list, because the inventory already carries the model names,
 * the replica phases, the API gateway's route acknowledgement per replica, and each
 * inference node's connection to the API gateway. A name serves when all three are
 * healthy, and `utils/routableModelGroups.ts` is the one place that judgement lives.
 *
 * Deliberately absent:
 *
 * - **Model capacities.** The old KV-pool and context-token columns came from a
 *   removed control plane's VictoriaMetrics query and Kubernetes annotations;
 *   neither source exists. Runtime capacity returns only from a real, structured
 *   source -- never inferred from GPU memory or parsed out of container arguments.
 * - **Per-route protocol schemas.** What an engine speaks is the inference node's
 *   claim until it is derived from what the engine actually serves; the API paths
 *   column shows what the gateway itself answers, which is the truth a client needs.
 */

import { computed, nextTick, onActivated, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'

// KeepAlive include (App.vue) matches by this component name so the APIs page
// stays cached across navigation; onActivated below refreshes on return.
defineOptions({ name: 'ApisPage' })
import { RouteNames } from '@/router/route-names'
import {
  Activity, Ban, Check, Copy, Eye, Globe, Info, Loader2, Lock, Menu, MoreHorizontal, Network, Plus,
  RefreshCw, X,
} from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import DropdownMenuSub from '@/components/ui/dropdown-menu/DropdownMenuSub.vue'
import DropdownMenuSubContent from '@/components/ui/dropdown-menu/DropdownMenuSubContent.vue'
import DropdownMenuSubTrigger from '@/components/ui/dropdown-menu/DropdownMenuSubTrigger.vue'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import ModelLogoTile from '@/components/ModelLogoTile.vue'
import DeployedModelChart from '@/components/DeployedModelChart.vue'
import { Sparkline } from '@/components/ui/sparkline'
import CurlExamplesDialog from '@/components/CurlExamplesDialog.vue'
import SecretValueField from '@/components/SecretValueField.vue'
import ModelIntegrationMenu from '@/components/ModelIntegrationMenu.vue'
import InfoHint, { type InfoHintTone } from '@/components/InfoHint.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import DeployProfileMention from '@/components/DeployProfileMention.vue'
import { copyToClipboard } from '@/utils/clipboard'
import { showFailureToast } from '@/utils/error'
import { fetchModelCatalogDeployProfiles, type DeployProfileDisplay } from '@/utils/modelCatalogDeployProfiles'
import { useApiKeys } from '@/composables/useApiKeys'
import type {
  ApiGatewayKeyListFilter,
  ApiGatewayKeyView,
  RevealedApiGatewayKeySecret,
} from '@/composables/useApiKeys'
import { useApiGatewayEndpoints } from '@/composables/useApiGatewayEndpoints'
import { useAuthStore } from '@/stores/auth'
import { useLiveStream, type RoutingModelAvailability } from '@/stores/liveStats'
import { routableModelsView } from '@/utils/routableModelGroups'
import { describeAvailability, describeDeployStage } from '@/utils/deployStages'
import { useApiGatewayCharts } from '@/utils/apiGatewayCharts'
import { useLiveChartWindow } from '@/composables/useLiveChartWindow'
import LiveChartWindowPicker from '@/components/LiveChartWindowPicker.vue'
import { formatTokenCount } from '@/utils/formatTokenCount'
import type { RoutableModelGroup } from '@/utils/routableModelGroups'
import type { PlaygroundPassthroughSmokeTest } from '@/composables/usePlaygroundModels'
import type { ModelIntegrationContext } from '@/types'

const router = useRouter()
const currentRoute = useRoute()

/** A value to read or copy: the shared look (style.css `.value-pill`). */
const valuePillClass = 'value-pill'
const copyButtonClass =
  'h-6 w-6 flex-shrink-0 text-muted-foreground hover:text-foreground transition-colors'

const liveStats = useLiveStream('inference_service_inventory')
// The API gateway's own live traffic, appended to Redis and merged by the control plane:
// the present for the charts, while VictoriaMetrics holds the durable record. The window
// is the one in this page's URL.
const sparklinesStore = useLiveStream('api_gateway_sparklines')
const {
  windowMinutes: trafficWindowMinutes,
  windowMinutesChoices: trafficWindowMinutesChoices,
  selectWindowMinutes: selectTrafficWindowMinutes,
} = useLiveChartWindow('api_gateway_sparklines', () => sparklinesStore.apiGatewaySparklines)
const {
  getModelChartDescriptor,
  setModelChartMetric,
  gatewayDataRate,
  windowXDomain,
  windowBucketSeconds,
} = useApiGatewayCharts()

/** Why the time window cannot be picked yet, in operator words. */
const TRAFFIC_WINDOW_UNAVAILABLE_REASON =
  'The live traffic charts are waiting for the API gateway to publish its traffic. '
  + 'They start once it runs with Redis configured.'

const gatewayTrafficPoints = computed(
  () => gatewayDataRate.value?.series[0]?.points ?? [],
)
const gatewayTrafficChartLabel = computed<string | null>(() => {
  const windowMinutes = trafficWindowMinutes.value
  return windowMinutes === null ? null : `Gateway traffic (${windowMinutes} min)`
})
// null snapshot = no data received yet (loading); an empty view = confirmed nothing
// deployed. The store keeps that distinction, and this page does not collapse it.
const inventoryLoading = computed(() => liveStats.inferenceServiceInventory === null)
const view = computed(() => routableModelsView(liveStats.inferenceServiceInventory))
const modelGroups = computed(() => view.value.modelGroups)
const serviceAddressed = computed(() => view.value.serviceAddressed)

interface DeployProfileLogoLookup {
  /** The profile's directory from its repository's root. */
  deploy_profile_path: string
  display: Pick<DeployProfileDisplay, 'logo_url'>
  passthrough_smoke_test: PlaygroundPassthroughSmokeTest | null
}

const deployProfiles = ref<DeployProfileLogoLookup[]>([])

function logoUrlForGroup(group: RoutableModelGroup): string | null {
  for (const deployProfilePath of group.deployProfilePaths) {
    const logoUrl = deployProfiles.value.find((profile) => profile.deploy_profile_path === deployProfilePath)?.display.logo_url
    if (logoUrl) return logoUrl
  }
  return null
}

/** The availability icon's look: an alert triangle for a model that does not serve
 * as it should, the plain info icon for one that serves or is on its way to serving. */
function availabilityTone(availability: RoutingModelAvailability): InfoHintTone {
  if (availability === 'NOT_SERVING' || availability === 'DEGRADED' || availability === 'SATURATED') return 'alert'
  return 'info'
}

/** The model's own reason, when it adds to the replicas below it. The control plane
 * picks it from one replica ("on <server>: ..."), so it is left out when a replica
 * carries a reason of its own; it stays when none does (no replica runs, or clients
 * are turned away for load while every replica serves). */
function availabilityModelReason(group: RoutableModelGroup): string | null {
  if (group.replicas.some((replica) => replica.deployStageReason !== null)) return null
  return group.availabilityReason ?? 'Every replica that should serve is serving.'
}

/** The dialog's summary in one line: what screen readers announce on the icon. */
function availabilityDetails(group: RoutableModelGroup): string {
  const reasons = group.replicas
    .map((replica) => replica.deployStageReason)
    .filter((reason): reason is string => reason !== null)
  return [availabilityModelReason(group), ...reasons].filter((part) => part !== null).join(' ')
}

function modelTitle(group: RoutableModelGroup): string {
  return (
    'The name clients send as `model`. One name may be served by several inference services.\n'
    + `Services: ${group.inferenceServiceIds.join(', ')}\n`
    + `Deploy profiles: ${group.deployProfilePaths.join(', ')}`
  )
}

// --- API gateway keys ---
const auth = useAuthStore()
/** Revoked keys and the control plane's own service keys stay out of the table until
 * the operator asks for them from the menu; the control plane does the filtering. */
const apiKeysFilter = ref<ApiGatewayKeyListFilter>({ includeRevoked: false, includeSystem: false })
const apiKeysShowSubmenuOpen = ref(false)
const {
  apiKeys,
  loading: apiKeysLoading,
  error: apiKeysError,
  fetchApiKeys,
  createApiKey,
  revokeApiKey,
  regenerateApiKey,
  revealApiSecret,
} = useApiKeys(apiKeysFilter)

function toggleApiKeysFilter(which: keyof ApiGatewayKeyListFilter): void {
  apiKeysFilter.value = { ...apiKeysFilter.value, [which]: !apiKeysFilter.value[which] }
  void fetchApiKeys()
}

const apiKeysEmptyMessage = computed(() => {
  const hidden = [
    apiKeysFilter.value.includeRevoked ? null : 'Revoked Keys',
    apiKeysFilter.value.includeSystem ? null : 'System Keys',
  ].filter((name): name is string => name !== null)
  const addHint = auth.can('api-gateway-keys:write')
    ? 'Add one to let clients through the gateway.'
    : 'An administrator can add one.'
  if (hidden.length === 0) return `No API gateway keys yet. ${addHint}`
  return (
    `No active API gateway key. ${addHint} `
    + `${hidden.join(' and ')}, if any, appear with Show in the menu.`
  )
})
const createKeyDialogOpen = ref(false)
const newKeyName = ref('')
// The opt-in, off by default: the empty cell unless an administrator asks for more.
const newKeyStoreSecret = ref(false)
const revealedKey = ref<{ name: string; key: string; secret_stored: boolean } | null>(null)
const regenerateKeyDialogOpen = ref(false)
const regenerateTarget = ref<ApiGatewayKeyView | null>(null)
// Starts on the target key's current choice; the one moment it can be changed.
const regenerateStoreSecret = ref(false)
/** A key read back from its stored copy, held until its dialog closes. */
const shownApiGatewayKey = ref<RevealedApiGatewayKeySecret | null>(null)

function formatLastUsed(isoTimestamp: string | null): string {
  if (isoTimestamp === null) return '--'
  const date = new Date(isoTimestamp)
  if (Number.isNaN(date.getTime())) return isoTimestamp
  return date.toLocaleString(undefined, {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  })
}

function formatKeyDate(isoTimestamp: string): string {
  const date = new Date(isoTimestamp)
  if (Number.isNaN(date.getTime())) return isoTimestamp
  return date.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' })
}

function openCreateKeyDialog(): void {
  newKeyName.value = ''
  newKeyStoreSecret.value = false
  revealedKey.value = null
  createKeyDialogOpen.value = true
}

async function handleCreateKey(): Promise<void> {
  try {
    const created = await createApiKey(newKeyName.value.trim(), newKeyStoreSecret.value)
    revealedKey.value = {
      name: created.name,
      key: created.key,
      secret_stored: created.secret_stored,
    }
    createKeyDialogOpen.value = false
    toast.success(`API gateway key "${created.name}" created`)
  } catch (error: unknown) {
    showFailureToast('Could not create the API gateway key', error)
  }
}

async function revokeKey(apiKey: ApiGatewayKeyView): Promise<void> {
  if (apiKey.revoke_unavailable_reason !== null) return
  try {
    await revokeApiKey(apiKey.api_gateway_key_id)
    toast.success(`API gateway key "${apiKey.name}" revoked`, {
      description: 'It is refused from the next request on.',
    })
  } catch (error: unknown) {
    showFailureToast(`Could not revoke "${apiKey.name}"`, error)
  }
}

async function showApiGatewayKey(apiKey: ApiGatewayKeyView): Promise<void> {
  if (apiKey.secret_unavailable_reason !== null) return
  try {
    shownApiGatewayKey.value = await revealApiSecret(apiKey.api_gateway_key_id)
  } catch (error: unknown) {
    showFailureToast(`Could not show "${apiKey.name}"`, error)
  }
}

function openRegenerateKeyDialog(apiKey: ApiGatewayKeyView): void {
  if (apiKey.regenerate_unavailable_reason !== null) return
  regenerateTarget.value = apiKey
  regenerateStoreSecret.value = apiKey.secret_stored
  regenerateKeyDialogOpen.value = true
}

async function handleRegenerateKey(): Promise<void> {
  const target = regenerateTarget.value
  if (target === null) return
  try {
    const regenerated = await regenerateApiKey(
      target.api_gateway_key_id,
      regenerateStoreSecret.value,
    )
    revealedKey.value = {
      name: regenerated.name,
      key: regenerated.key,
      secret_stored: regenerated.secret_stored,
    }
    regenerateKeyDialogOpen.value = false
    toast.success(`API gateway key "${target.name}" regenerated`, {
      description: 'The old secret stopped working the moment it was replaced.',
    })
  } catch (error: unknown) {
    showFailureToast(`Could not regenerate "${target.name}"`, error)
  }
}

const curlDialogRef = ref<InstanceType<typeof CurlExamplesDialog> | null>(null)

// The endpoints view every page shares: the stored public URL, and the LAN URL
// resolved the way its mode says -- the operator's statement, or the control
// plane's detection from this machine's network address.
const {
  lanBaseUrl: gatewayLanUrl,
  publicBaseUrl: gatewayPublicUrl,
  lanBaseUrlMode: gatewayLanBaseUrlMode,
  lanUrlDetection: gatewayLanUrlDetection,
  error: gatewayUrlsError,
  refresh: refreshGatewayUrls,
} = useApiGatewayEndpoints()

/** The LAN row's state when no URL can be shown: nothing configured manually,
 * or a detection that found none (the control plane's reason is the title). */
const gatewayLanUrlNotice = computed<string | null>(() => {
  if (gatewayLanUrl.value) return null
  if (gatewayLanBaseUrlMode.value === 'automatic') {
    return gatewayLanUrlDetection.value?.status === 'unavailable'
      ? gatewayLanUrlDetection.value.reason
      : null
  }
  return null
})

/** What the curl examples use: the configured public URL, then LAN, then a visible
 * placeholder rather than a guessed address. The LAN URL here is never a guess:
 * in automatic mode it is detected only once the API gateway answered the
 * control plane, and otherwise reported as undetected with the reason. */
const effectiveGatewayBaseUrl = computed(
  () => gatewayPublicUrl.value || gatewayLanUrl.value || 'https://<GATEWAY_IP>',
)

const fetchDeployProfiles = async () => {
  try {
    const listed = await fetchModelCatalogDeployProfiles<DeployProfileLogoLookup>()
    deployProfiles.value = listed.deployProfiles
  } catch (err: unknown) {
    // Non-critical -- rows still render without logos. Logged (not swallowed) so a
    // persistent failure is still debuggable.
    console.error('Failed to load model logos for API rows:', err)
  }
}

function navigateToPage(
  routeName: typeof RouteNames.Status | typeof RouteNames.Models | typeof RouteNames.Config,
): void {
  void router.push({ name: routeName })
}

function openCurlDialog(group: RoutableModelGroup): void {
  curlDialogRef.value?.openDialog(
    group.routingModelId,
    effectiveGatewayBaseUrl.value,
    passthroughSmokeTestForGroup(group),
  )
}

/** The request the platform's smoke test sends to this group's passthrough API, when a
 * deployed profile declares one; the first one found wins, because two profiles under
 * one routing label serve the same engine paths. */
function passthroughSmokeTestForGroup(
  group: RoutableModelGroup,
): PlaygroundPassthroughSmokeTest | null {
  for (const deployProfilePath of group.deployProfilePaths) {
    const smokeTest = deployProfiles.value.find(
      (profile) => profile.deploy_profile_path === deployProfilePath,
    )?.passthrough_smoke_test
    if (smokeTest !== null && smokeTest !== undefined) return smokeTest
  }
  return null
}

function modelIntegrationContext(group: RoutableModelGroup): ModelIntegrationContext {
  return {
    aiModelId: group.routingModelId,
    deployProfilePath: group.deployProfilePaths[0] ?? null,
    schemas: ['openai'],
    inferenceServiceIds: group.inferenceServiceIds,
    // The control plane's lost-node flag: when the machine is gone, undeploy's
    // confirm says what actually happens (the deployment record is removed)
    // instead of implying the node will stop containers.
    undeployNodeIsLost: group.inferenceNodeLost,
  }
}

onMounted(() => {
  void refreshGatewayUrls()
  void fetchDeployProfiles()
  void fetchApiKeys()
  consumeModelScrollQuery()
})

// The page is kept alive (App.vue KeepAlive) so it is NOT remounted when the user
// navigates back. onActivated re-syncs the one-shot fetches that were paused while
// the page was away; the inventory channel self-resumes inside the composable.
// The endpoints view is shared per browser page load, so this is the same cached
// verdict unless a reload happened in between.
onActivated(() => {
  void refreshGatewayUrls()
  void fetchDeployProfiles()
  void fetchApiKeys()
  consumeModelScrollQuery()
})

// --- ?model=<routing_model_id> deep link: scroll to that model's row. Same
// handoff style as investigatePrompt on the agent page.
function deployedModelRowDomId(routingModelId: string): string {
  return `deployed-model-row-${routingModelId}`
}

const pendingScrollModelId = ref<string | null>(null)

function consumeModelScrollQuery(): void {
  const modelParam = currentRoute.query.model
  if (typeof modelParam !== 'string' || !modelParam) return
  const preservedQuery = { ...currentRoute.query }
  delete preservedQuery.model
  void router.replace({ path: currentRoute.path, query: preservedQuery })
  pendingScrollModelId.value = modelParam
  applyPendingModelScroll()
}

function applyPendingModelScroll(): void {
  const targetModelId = pendingScrollModelId.value
  if (!targetModelId || inventoryLoading.value) return
  if (modelGroups.value.length === 0) return // still waiting for the inventory
  pendingScrollModelId.value = null
  if (!modelGroups.value.some((group) => group.routingModelId === targetModelId)) {
    toast.error('Model not found', {
      description: `"${targetModelId}" is not among the deployed model names.`,
    })
    return
  }
  void nextTick(() => {
    document
      .getElementById(deployedModelRowDomId(targetModelId))
      ?.scrollIntoView({ behavior: 'smooth', block: 'center' })
  })
}

watch([modelGroups, inventoryLoading], () => applyPendingModelScroll())
</script>
