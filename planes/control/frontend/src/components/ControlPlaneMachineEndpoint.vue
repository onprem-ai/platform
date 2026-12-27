<!-- src/components/ControlPlaneMachineEndpoint.vue -->
<template>
  <section
    class="space-y-4 rounded-lg border p-3"
    :data-testid="`control-plane-machine-${machine.control_plane_node_id}`"
  >
    <h3 class="text-sm font-medium" data-testid="control-plane-machine-hostname">
      {{ machine.hostname }}
    </h3>
    <dl class="grid grid-cols-[auto_1fr] items-center gap-x-4 gap-y-2 text-xs">
      <dt class="text-muted-foreground">Address and port</dt>
      <dd class="flex items-center gap-1">
        <code
          v-if="machine.control_plane_endpoint !== null"
          data-testid="control-plane-endpoint"
          class="value-pill select-text break-all"
        >{{ machine.control_plane_endpoint }}</code>
        <span v-else data-testid="control-plane-endpoint" class="text-muted-foreground">N/A</span>
        <InfoHint
          v-if="machine.control_plane_endpoint === null"
          data-testid="control-plane-endpoint-why"
          :text="endpointAbsentReason"
        />
      </dd>
      <dt class="text-muted-foreground">Comes from</dt>
      <dd class="flex items-center gap-1" data-testid="control-plane-address-source">
        {{ setByAdministrator ? 'NODE_CONNECT_ADDRESS in the config file' : 'Detected on this machine' }}
        <InfoHint :text="setByAdministrator ? SET_ADDRESS_HINT : DETECTED_ADDRESS_HINT" />
      </dd>
    </dl>
    <p
      v-if="machine.control_plane_address_warning !== null"
      data-testid="control-plane-address-warning"
      class="rounded border border-amber-500/30 bg-amber-500/10 p-2 text-xs text-amber-700 dark:text-amber-400"
    >
      {{ machine.control_plane_address_warning }}
    </p>

    <!-- An address change in progress: the box is drawn only while there is one
         (the failure-box pattern: its subject is absent otherwise). -->
    <div
      v-if="machine.address_change"
      data-testid="control-plane-address-change"
      class="space-y-2 rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-400"
    >
      <p data-testid="control-plane-address-change-summary">
        Inference nodes are moving to
        <span class="font-mono">{{ machine.address_change.new_endpoint }}</span>.
        The previous address and port
        <span class="font-mono">{{ machine.address_change.previous_endpoints.join(', ') }}</span>
        stay in use until every inference node can reach the new ones. Keep them reachable
        until this list is empty; the control plane stops using them then.
      </p>
      <ul
        v-if="machine.address_change.waiting_for_inference_nodes.length > 0"
        data-testid="control-plane-address-change-waiting"
        class="space-y-1"
      >
        <li
          v-for="node in machine.address_change.waiting_for_inference_nodes"
          :key="node.inference_node_id"
          :data-testid="`control-plane-address-change-node-${node.inference_node_id}`"
          class="break-words"
        >
          <span class="font-medium">{{ node.display_name }}</span>{{ ' ' }}
          <template v-if="node.connection_status !== 'connected'">
            offline since
            <span
              :title="node.last_contact_at === null ? 'The control plane never had a connection from this inference node.' : undefined"
            >{{ node.last_contact_at === null ? 'N/A' : formatTimestamp(node.last_contact_at) }}</span>;
            it moves when it connects through the previous one. If it does not come
            back, finish the change without it, or remove it on the
            <router-link
              :to="serverPageLinkFor(node.display_name)"
              class="underline underline-offset-2"
            >Servers page</router-link>.
          </template>
          <template v-else-if="node.new_endpoint_check !== null">
            cannot reach it:
            <span class="select-text">{{ node.new_endpoint_check.failure_reason }}</span>
            (checked
            <span
              :title="node.new_endpoint_check.checked_at === null ? 'The inference node sent no time for this check.' : undefined"
            >{{ node.new_endpoint_check.checked_at === null ? 'N/A' : formatTimestamp(node.new_endpoint_check.checked_at) }}</span>)
          </template>
          <template v-else>has not checked it yet</template>
        </li>
      </ul>
      <p v-else data-testid="control-plane-address-change-waiting-none">
        Every inference node can reach the new address and port. The control plane stops
        using the previous ones at its next check.
      </p>
      <div class="flex items-center gap-1">
        <Button
          variant="outline"
          size="sm"
          data-testid="control-plane-address-change-finish"
          :disabled="machine.address_change.waiting_for_inference_nodes.length === 0"
          @click="emit('finish-change')"
        >
          Finish without them
        </Button>
        <InfoHint :text="FINISH_HINT" />
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
/**
 * One control-plane machine on the Configuration page's "Inference node endpoints"
 * card: the endpoint its inference nodes connect to, where the address comes from (the
 * machine's config file, or detected on the machine), and a change of the address or the
 * port in progress with the inference nodes that cannot reach the new endpoint yet, shown
 * as the control plane sends them. The component decides nothing.
 */
import { computed } from 'vue'
import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import { serverPageLinkFor } from '@/utils/inferenceNodeStatus'
import type { ControlPlaneMachineEndpoint } from '@/utils/inferenceNodeEndpoints'

const DETECTED_ADDRESS_HINT =
  'The network address this machine detected on its own. When inference nodes reach this machine by another address (through a router, or on another network), set NODE_CONNECT_ADDRESS.'
const SET_ADDRESS_HINT =
  'The host name or IP address in this machine\'s config file. Without the setting, inference nodes use the network address the machine detects.'

const FINISH_HINT =
  'Stops using the previous address and port now, without the inference nodes in this list. With none in the list, the change finishes by itself.'

const props = defineProps<{ machine: ControlPlaneMachineEndpoint }>()
const emit = defineEmits<{ 'finish-change': [] }>()

const setByAdministrator = computed(() => props.machine.control_plane_address_mode === 'manual')

const endpointAbsentReason = computed(
  () =>
    props.machine.control_plane_address_detection_unavailable_reason
    ?? 'This machine announces its new address to inference nodes within a few seconds.',
)

function formatTimestamp(value: string): string {
  const parsed = new Date(value)
  return Number.isNaN(parsed.getTime()) ? value : parsed.toLocaleString()
}
</script>
