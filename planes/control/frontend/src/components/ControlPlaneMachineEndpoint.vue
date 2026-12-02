<!-- src/components/ControlPlaneMachineEndpoint.vue -->
<template>
  <section
    class="space-y-4 rounded-lg border p-3"
    :data-testid="`control-plane-machine-${machine.control_plane_node_id}`"
  >
    <h3 class="text-sm font-medium" data-testid="control-plane-machine-hostname">
      {{ machine.hostname }}
    </h3>
    <div class="space-y-2">
      <div class="flex items-center justify-between">
        <Label :for="addressInputId">Control-plane address for inference nodes</Label>
        <label
          :for="detectInputId"
          class="flex cursor-pointer items-center gap-2 text-xs font-medium text-muted-foreground"
        >
          <input
            :id="detectInputId"
            v-model="detectsAutomatically"
            data-testid="control-plane-address-detect-automatically"
            type="checkbox"
            class="h-3.5 w-3.5"
          />
          Detect automatically
        </label>
      </div>
      <template v-if="detectsAutomatically">
        <template v-if="machine.control_plane_address_detected">
          <div
            data-testid="control-plane-address-detected"
            class="flex h-9 items-center gap-2 rounded-md border bg-muted pl-3 pr-1"
          >
            <code class="flex-1 text-xs">{{ machine.control_plane_address_detected }}</code>
            <Button
              variant="ghost"
              size="icon"
              class="h-7 w-7 shrink-0"
              title="Copy detected address"
              data-testid="copy-control-plane-address-detected"
              @click="copyDetectedAddress"
            >
              <Copy class="h-3.5 w-3.5" />
            </Button>
          </div>
        </template>
        <div
          v-else-if="machine.control_plane_address_detection_unavailable_reason"
          data-testid="control-plane-address-detection-unavailable"
          class="rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-400"
        >
          {{ machine.control_plane_address_detection_unavailable_reason }}
        </div>
        <p
          v-else
          data-testid="control-plane-address-detection-pending"
          class="text-xs text-muted-foreground"
        >
          Save to let the control plane detect the address.
        </p>
        <p class="text-xs text-muted-foreground">
          The network address this machine detected on its own. If inference nodes
          reach this machine by another address (through a router, or on another
          network), set the address manually.
        </p>
      </template>
      <template v-else>
        <Input
          :id="addressInputId"
          v-model="controlPlaneAddressInput"
          data-testid="control-plane-address"
          placeholder="192.168.1.20"
        />
        <p class="text-xs text-muted-foreground">
          A hostname or IP address of this machine, without a port. Inference nodes on
          your network must be able to reach it.
        </p>
      </template>
    </div>
    <div class="space-y-2">
      <Label>Where inference nodes connect</Label>
      <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
        <dt class="text-muted-foreground">Address and port</dt>
        <dd
          data-testid="control-plane-endpoint"
          class="font-mono break-all"
          :title="machine.control_plane_endpoint === null ? endpointAbsentReason : undefined"
        >{{ machine.control_plane_endpoint ?? 'N/A' }}</dd>
      </dl>
    </div>

    <!-- An address change in progress: the box is drawn only while there is one
         (the failure-box pattern: its subject is absent otherwise). -->
    <div
      v-if="machine.address_change"
      data-testid="control-plane-address-change"
      class="space-y-2 rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-400"
    >
      <p data-testid="control-plane-address-change-summary">
        Changing the address to
        <span class="font-mono">{{ machine.address_change.new_endpoint }}</span>.
        The previous address
        <span class="font-mono">{{ machine.address_change.previous_endpoints.join(', ') }}</span>
        stays in use until every inference node can reach the new one. Keep it reachable
        until this list is empty; the control plane stops using it then.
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
            it learns the new address when it connects through the previous one.
            Removing the node on the
            <router-link
              :to="serverPageLinkFor(node.display_name)"
              class="underline underline-offset-2"
            >Servers page</router-link>
            ends the wait; it must then join again.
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
        Every inference node can reach the new address. The control plane stops using
        the previous address at its next check.
      </p>
    </div>

    <p
      v-if="loopbackEntered"
      data-testid="loopback-note"
      class="rounded border border-amber-500/30 bg-amber-500/10 p-2 text-xs text-amber-700 dark:text-amber-400"
    >
      A loopback address works only when the inference nodes run on this same machine.
      It is stored exactly as entered, so make sure that is what you mean.
    </p>

    <!-- The control plane's refusal, complete and selectable. -->
    <ApiFailureMessage
      v-if="errorMessage !== null"
      :failure="errorMessage"
      data-testid="inference-node-endpoints-error"
      class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
    />

    <div class="flex flex-wrap items-center justify-end gap-2">
      <Button
        data-testid="save-inference-node-endpoints"
        :disabled="saving"
        @click="save"
      >
        <Loader2 v-if="saving" class="h-4 w-4 mr-2 animate-spin" />
        Save address
      </Button>
    </div>
  </section>
</template>

<script setup lang="ts">
/**
 * One control-plane machine on the Configuration page's "Inference node endpoints"
 * card: how its address for inference nodes is determined, the endpoint the control
 * plane derives from it, and an address change in progress with the inference nodes
 * that cannot reach the new address yet, shown as the control plane sends them.
 *
 * In 'automatic' mode the address is the machine's own network address, detected on
 * the machine; in 'manual' mode it is the address the operator typed. The component
 * decides nothing: it submits the machine's id, the mode and, in manual mode, the typed
 * address, and hands the control plane's answer (every machine) to its parent.
 */
import { computed, ref, watch } from 'vue'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { Copy, Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { serverPageLinkFor } from '@/utils/inferenceNodeStatus'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { copyToClipboard } from '@/utils/clipboard'
import {
  INFERENCE_NODE_ENDPOINTS_PATH,
  type ControlPlaneMachineEndpoint,
  type InferenceNodeEndpoints,
  type InferenceNodeEndpointsUpdate,
} from '@/utils/inferenceNodeEndpoints'

const props = defineProps<{ machine: ControlPlaneMachineEndpoint }>()
const emit = defineEmits<{ saved: [view: InferenceNodeEndpoints] }>()

const LOOPBACK_PATTERN = /(^|\/\/|\.)(localhost|127\.0\.0\.1)(:|\/|$)/

const saving = ref(false)
const errorMessage = ref<ApiFailure | null>(null)
const controlPlaneAddressInput = ref('')
const detectsAutomatically = ref(true)

const addressInputId = computed(() => `control-plane-address-${props.machine.control_plane_node_id}`)
const detectInputId = computed(
  () => `control-plane-address-detect-automatically-${props.machine.control_plane_node_id}`,
)

const endpointAbsentReason = computed(() =>
  props.machine.control_plane_address_in_effect === null
    ? 'This machine has no address for inference nodes; they use the other machines.'
    : 'This machine announces its new address to inference nodes within a few seconds.',
)

const loopbackEntered = computed(
  () =>
    !detectsAutomatically.value
    && LOOPBACK_PATTERN.test(controlPlaneAddressInput.value.trim()),
)

function textOrNull(value: string): string | null {
  const trimmed = value.trim()
  return trimmed === '' ? null : trimmed
}

function formatTimestamp(value: string): string {
  const parsed = new Date(value)
  return Number.isNaN(parsed.getTime()) ? value : parsed.toLocaleString()
}

watch(
  () => props.machine,
  (machine) => {
    controlPlaneAddressInput.value = machine.control_plane_address ?? ''
    detectsAutomatically.value = machine.control_plane_address_mode === 'automatic'
  },
  { immediate: true },
)

function copyDetectedAddress(): void {
  const detected = props.machine.control_plane_address_detected
  if (detected !== null) void copyToClipboard(detected, 'Address copied')
}

function updateBody(): InferenceNodeEndpointsUpdate {
  const control_plane_node_id = props.machine.control_plane_node_id
  if (detectsAutomatically.value) {
    return { control_plane_node_id, control_plane_address_mode: 'automatic' }
  }
  return {
    control_plane_node_id,
    control_plane_address_mode: 'manual',
    control_plane_address: textOrNull(controlPlaneAddressInput.value),
  }
}

async function save(): Promise<void> {
  errorMessage.value = null
  saving.value = true
  try {
    const response = await axios.put<InferenceNodeEndpoints>(
      INFERENCE_NODE_ENDPOINTS_PATH,
      updateBody(),
    )
    emit('saved', response.data)
    toast.success(`The address of ${props.machine.hostname} is saved.`)
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(
      error,
      `The control plane did not accept the address of ${props.machine.hostname}`,
    )
  } finally {
    saving.value = false
  }
}
</script>
