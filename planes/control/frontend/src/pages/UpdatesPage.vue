<template>
  <div class="space-y-6">
    <div class="flex items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <RefreshCw class="h-[22px] w-[22px] text-muted-foreground" />
        <h1 class="text-2xl font-semibold">Updates</h1>
      </div>
      <!-- The page menu: the update channel and the update history, one step away. -->
      <DropdownMenu>
        <DropdownMenuTrigger as-child>
          <button
            type="button"
            class="control inline-flex h-8 items-center justify-center px-2"
            title="More options"
            aria-label="More options"
            data-testid="updates-page-menu"
          >
            <Menu class="h-4 w-4" />
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" class="min-w-[160px]">
          <DropdownMenuItem
            class="cursor-pointer text-xs"
            data-testid="updates-channel"
            @click="channelOpen = true"
          >
            Channel
          </DropdownMenuItem>
          <DropdownMenuItem
            class="cursor-pointer text-xs"
            data-testid="updates-history"
            @click="controlPlaneSoftware?.openHistory()"
          >
            Update history
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>

    <!-- The control plane: the version it runs and the release it is offered; its
         update history opens from the page menu. -->
    <ControlPlaneSoftwareUpdateCard ref="controlPlaneSoftware" />

    <!-- Every inference node with the software it runs, each updatable from here
         through the same dialog the Servers page opens. -->
    <Card data-testid="inference-node-software-card">
      <CardHeader>
        <CardTitle class="flex items-center gap-2">
          <Server class="h-5 w-5" />
          Inference node software
          <!-- What the table shows, one click away. -->
          <InfoHint :text="INFERENCE_NODE_SOFTWARE_INFO" data-testid="inference-node-software-info" />
        </CardTitle>
      </CardHeader>
      <CardContent>
        <!-- The columns the control plane table has, plus Connection. -->
        <ApiFailureMessage
          v-if="nodesError !== null"
          :failure="nodesError"
          data-testid="inference-node-software-error"
          class="mb-2 select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />
        <SoftwareComponentTable
          :rows="nodes"
          :row-key="(node) => node.inference_node_id"
          :extra-columns="1"
          empty-text="No inference node is registered."
          test-id="inference-node-software"
          @update="updateNode = $event"
        >
          <!-- The update_required state: the same sentence the node's Servers card
               shows, beside the update's status. -->
          <template #status="{ row }">
            <!-- The state inline; the control plane's sentence with the next step
                 behind the alert icon (DEVELOPMENT.md, UI: compact inline, depth in
                 a dialog). -->
            <span
              v-if="row.update_required"
              class="inline-flex items-center gap-1 font-medium text-amber-700 dark:text-amber-400"
            >
              <span :data-testid="`inference-node-software-update-required-${row.inference_node_id}`">Update required</span>
              <InfoHint
                tone="alert"
                :title="`${row.name}: update required`"
                :text="row.update_required_reason ?? 'N/A'"
                :data-testid="`inference-node-software-update-required-reason-${row.inference_node_id}`"
              />
            </span>
            <span v-else>{{ row.status ?? 'N/A' }}</span>
          </template>
          <template #extra-heads>
            <TableHead>Connection</TableHead>
          </template>
          <template #extra-cells="{ row }">
            <TableCell
              class="text-xs"
              :title="row.operator_connection_status.message"
              :data-testid="`inference-node-software-connection-${row.inference_node_id}`"
            >
              {{ row.operator_connection_status.label }}
              <!-- A failed update names its report: always drawn for update failed, the
                   id to open or N/A when the update wrote none. -->
              <div
                v-if="row.operator_connection_status.status === 'update_failed'"
                class="text-muted-foreground"
                :data-testid="`inference-node-software-connection-report-${row.inference_node_id}`"
              >
                Error report ID:
                <router-link
                  v-if="row.operator_connection_status.error_report_id"
                  :to="errorReportDetailPath(row.operator_connection_status.error_report_id)"
                  class="font-mono underline"
                >{{ row.operator_connection_status.error_report_id }}</router-link>
                <span v-else>N/A</span>
              </div>
            </TableCell>
          </template>
        </SoftwareComponentTable>
      </CardContent>
    </Card>

    <SoftwareUpdateChannelDialog
      v-model:open="channelOpen"
      @saved="onChannelSaved"
    />

    <SoftwareUpdateDialog
      :open="updateNode !== null"
      :node-name="updateNode?.name ?? ''"
      :inference-node-id="updateNode?.inference_node_id ?? ''"
      :current-version="updateNode?.current_version ?? null"
      :unavailable-reason="updateNode?.update_unavailable_reason ?? null"
      @update:open="onNodeDialog"
    />
  </div>
</template>

<script setup lang="ts">
/**
 * Software updates, in two tables with the same shared columns: the control-plane
 * machines and the inference nodes, each its own read
 * (GET /api/v1/software-updates/control-plane-machines and .../inference-nodes) with
 * its own spinner, so each fills the moment it answers. Name, IP
 * address, current version, update available, status and Update are the same columns
 * in the same order in both; the inference node table adds Connection. Every value,
 * including whether an update is available and why Update cannot run, is the control
 * plane's answer. The update channel and the control plane's update history open from
 * the page menu.
 */
import { onMounted, ref, watch } from 'vue'
import { Menu, RefreshCw, Server } from 'lucide-vue-next'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { TableCell, TableHead } from '@/components/ui/table'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import ControlPlaneSoftwareUpdateCard from '@/components/ControlPlaneSoftwareUpdateCard.vue'
import SoftwareComponentTable from '@/components/SoftwareComponentTable.vue'
import SoftwareUpdateChannelDialog from '@/components/SoftwareUpdateChannelDialog.vue'
import SoftwareUpdateDialog from '@/components/SoftwareUpdateDialog.vue'
import { useLiveStatsStore, useLiveStream } from '@/stores/liveStats'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { errorReportDetailPath } from '@/utils/errorReports'
import {
  fetchInferenceNodeSoftware,
  type InferenceNodeSoftwareView,
} from '@/utils/softwareComponents'

/** What the inference node table shows, behind the info icon beside its title. */
const INFERENCE_NODE_SOFTWARE_INFO =
  'The version each inference node runs. Update pins a release for one node: it downloads '
  + 'it, switches to it, and goes back to its current version if the new one does not '
  + 'become healthy.'

// Live node changes (a connection, a version, an update phase) re-read the node list.
useLiveStream('inference_node_inventory')
useLiveStream('inference_node_software_updates')
const liveStats = useLiveStatsStore()

/** The inference nodes' table, its own read (the control plane card reads its
 * machines itself): null until it answered. A refresh keeps the last answer. */
const nodes = ref<InferenceNodeSoftwareView[] | null>(null)
const nodesError = ref<ApiFailure | null>(null)

async function loadNodes(): Promise<void> {
  try {
    nodes.value = await fetchInferenceNodeSoftware()
    nodesError.value = null
  } catch (error) {
    nodesError.value = apiFailureOf(error, 'The inference nodes could not be read.')
  }
}

onMounted(() => {
  void loadNodes()
})
// The list itself, not its length: the store keeps the newest 100, so its length stops
// changing. The store replaces the list with every notice.
watch(() => liveStats.softwareUpdateNotices, () => void loadNodes())
watch(() => liveStats.inferenceNodeInventory?.generated_at, () => void loadNodes())

/** The update channel dialog, opened from the page menu. */
const channelOpen = ref(false)
/** The control plane's software card: owns the update, its progress and history. */
const controlPlaneSoftware = ref<InstanceType<typeof ControlPlaneSoftwareUpdateCard> | null>(null)

/** The offer depends on the channel: read both tables and the control plane status again. */
function onChannelSaved(): void {
  void loadNodes()
  controlPlaneSoftware.value?.refreshAll()
}

/** The node the update dialog is open for; null when it is closed. */
const updateNode = ref<InferenceNodeSoftwareView | null>(null)

function onNodeDialog(open: boolean): void {
  if (open) return
  updateNode.value = null
  // A pin may have been requested: its status shows in the list.
  void loadNodes()
}
</script>
