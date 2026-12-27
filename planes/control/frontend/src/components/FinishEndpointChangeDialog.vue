<!-- src/components/FinishEndpointChangeDialog.vue -->
<template>
  <Dialog :open="machine !== null" @update:open="(open) => { if (!open) emit('close') }">
    <DialogContent v-if="shown !== null">
      <DialogHeader>
        <DialogTitle>{{ finished === null ? 'Finish the change without these inference nodes?' : 'The change is finished' }}</DialogTitle>
        <DialogDescription>
          <template v-if="finished === null">
            {{ shown.hostname }} stops using
            <span class="font-mono">{{ change?.previous_endpoints.join(', ') }}</span>
            now. These inference nodes have not reached
            <span class="font-mono">{{ change?.new_endpoint }}</span>:
          </template>
          <template v-else>
            Inference nodes connect only to
            <span class="font-mono">{{ finished.control_plane_endpoint }}</span>. These had not reached it:
          </template>
        </DialogDescription>
      </DialogHeader>
      <ul class="max-h-48 list-disc space-y-1 overflow-y-auto pl-5 text-sm">
        <li v-for="node in leftBehind" :key="node.inference_node_id" class="break-words">
          {{ node.display_name }}
        </li>
      </ul>
      <div v-if="finished === null" class="space-y-2 rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-sm">
        <p>
          Each one that does not know the new address loses the control plane, and its models
          stop serving, until someone connects it again on its machine.
        </p>
        <p>API clients that still use a previous port stop working when it closes.</p>
      </div>
      <div v-else class="space-y-1 text-sm">
        <p>On the machine of each one that stays offline, run:</p>
        <CopyValueField
          :value="finished.reconnect_command"
          label="command"
          test-id="finish-endpoint-change-command"
          hint="The inference node keeps its registration and its models."
        />
      </div>
      <ApiFailureMessage
        v-if="failure !== null"
        :failure="failure"
        data-testid="finish-endpoint-change-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <DialogFooter>
        <Button v-if="finished !== null" @click="emit('close')">Close</Button>
        <template v-else>
          <Button variant="outline" :disabled="busy" @click="emit('close')">Cancel</Button>
          <Button
            variant="destructive"
            data-testid="finish-endpoint-change-confirm"
            :disabled="busy"
            @click="confirm"
          >
            <Loader2 v-if="busy" class="mr-2 h-4 w-4 animate-spin" />
            Finish without them
          </Button>
        </template>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * Confirms that a machine's address or port change ends without the inference nodes it
 * waits for, names each of them, and shows the command that connects one again. The
 * control plane refuses it when the change waits for a node that is not in the list.
 */
import { computed, ref, watch } from 'vue'
import axios from 'axios'
import { Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import CopyValueField from '@/components/CopyValueField.vue'
import { Button } from '@/components/ui/button'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  FINISH_ENDPOINT_CHANGE_PATH,
  type ControlPlaneMachineEndpoint,
  type FinishedInferenceNodeEndpointChange,
} from '@/utils/inferenceNodeEndpoints'

const props = defineProps<{ machine: ControlPlaneMachineEndpoint | null }>()
const emit = defineEmits<{ close: []; finished: [] }>()

const shown = ref<ControlPlaneMachineEndpoint | null>(null)
const finished = ref<FinishedInferenceNodeEndpointChange | null>(null)
const failure = ref<ApiFailure | null>(null)
const busy = ref(false)

const change = computed(() => shown.value?.address_change ?? null)
const leftBehind = computed(
  () => finished.value?.inference_nodes_left_behind ?? change.value?.waiting_for_inference_nodes ?? [],
)

watch(() => props.machine, (machine) => {
  if (machine === null) return
  shown.value = machine
  finished.value = null
  failure.value = null
}, { immediate: true })

async function confirm(): Promise<void> {
  if (shown.value === null) return
  busy.value = true
  failure.value = null
  try {
    const response = await axios.post<FinishedInferenceNodeEndpointChange>(FINISH_ENDPOINT_CHANGE_PATH, {
      control_plane_node_id: shown.value.control_plane_node_id,
      leave_behind_inference_node_ids: leftBehind.value.map((node) => node.inference_node_id),
    })
    finished.value = response.data
    emit('finished')
  } catch (error: unknown) {
    failure.value = apiFailureOf(error, 'The control plane did not finish the change')
  } finally {
    busy.value = false
  }
}
</script>
