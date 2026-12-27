<!-- src/components/InferenceNodeEndpointsCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Network class="h-5 w-5" />
        Inference node endpoints
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        The address inference nodes use to reach each control-plane machine. Inference
        nodes receive every machine's address and connect to any of them, and a new
        inference node gets them all in its install command. Without any address,
        nodes connect to the addresses they were installed with, and the serving and
        metrics connections stay off.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <div v-if="loading" data-testid="inference-node-endpoints-loading" class="flex items-center text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" />
      </div>
      <!-- The control plane's refusal, complete and selectable. -->
      <ApiFailureMessage
        v-else-if="loadFailure !== null"
        :failure="loadFailure"
        data-testid="inference-node-endpoints-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <template v-else-if="endpoints !== null">
        <p
          v-if="endpoints.control_plane_machines.length === 0"
          data-testid="inference-node-endpoints-no-machines"
          class="text-xs text-muted-foreground"
        >
          No control-plane machine has registered yet.
        </p>
        <ControlPlaneMachineEndpoint
          v-for="machine in endpoints.control_plane_machines"
          :key="machine.control_plane_node_id"
          :machine="machine"
          @finish-change="machineToFinish = machine"
        />
        <p class="text-xs text-muted-foreground">
          Every inference node connection goes to a machine's address and port: joining,
          the connection to the control plane, file transfers, serving requests and
          metrics.
        </p>
      </template>
      <ConfigFileChangeHint
        settings="NODE_CONNECT_ADDRESS or NODE_CONNECT_HTTPS_PORT (without it, inference nodes use API_HTTPS_PORT)"
        test-id="inference-node-endpoints-change-command"
      />
    </CardContent>
  </Card>
  <FinishEndpointChangeDialog
    :machine="machineToFinish"
    @close="machineToFinish = null"
    @finished="load"
  />
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Inference node endpoints" section: every control-plane
 * machine with its own address for inference nodes, as the control plane sends them.
 * The address is a setting of the machine, in its config file, so the card shows it and
 * names the file. A change that waits for inference nodes can be finished here without
 * them.
 */
import { onMounted, ref } from 'vue'
import axios from 'axios'
import { Loader2, Network } from 'lucide-vue-next'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import ConfigFileChangeHint from '@/components/ConfigFileChangeHint.vue'
import ControlPlaneMachineEndpoint from '@/components/ControlPlaneMachineEndpoint.vue'
import FinishEndpointChangeDialog from '@/components/FinishEndpointChangeDialog.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  INFERENCE_NODE_ENDPOINTS_PATH,
  type ControlPlaneMachineEndpoint as MachineEndpoint,
  type InferenceNodeEndpoints,
} from '@/utils/inferenceNodeEndpoints'

const loading = ref(true)
const loadFailure = ref<ApiFailure | null>(null)
const endpoints = ref<InferenceNodeEndpoints | null>(null)
const machineToFinish = ref<MachineEndpoint | null>(null)

async function load(): Promise<void> {
  try {
    const response = await axios.get<InferenceNodeEndpoints>(INFERENCE_NODE_ENDPOINTS_PATH)
    endpoints.value = response.data
  } catch (error: unknown) {
    loadFailure.value = apiFailureOf(
      error,
      'The control plane did not return the inference node endpoints',
    )
  } finally {
    loading.value = false
  }
}

onMounted(load)
</script>
