<template>
  <div class="space-y-6">
    <NodeCards
      :active="active"
      :usage-window-minutes="usageWindowMinutes"
      :usage-window-minutes-choices="usageWindowMinutesChoices"
      @select-usage-window="selectUsageWindowMinutes"
    />
  </div>
</template>

<script setup lang="ts">
import { ref, onActivated, onDeactivated } from 'vue'

// KeepAlive include (App.vue) matches by this component name so the Servers
// page stays cached across navigation. This page is the keep-alive ROOT, so
// its onActivated/onDeactivated fire reliably -- we own the Socket.IO
// subscriptions here (see below) so they pause/resume correctly, and tell
// NodeCards whether to run its separate catalog refresh via the `active` prop.
defineOptions({ name: 'InfrastructurePage' })
import NodeCards from '@/components/NodeCards.vue'
import { useLiveStream } from '@/stores/liveStats'
import { useLiveChartWindow } from '@/composables/useLiveChartWindow'

// Subscribe to the complete Servers-page inventory over the unified Socket.IO connection.
useLiveStream('inference_node_inventory')
// Container-verification progress and results share the same singleton
// Socket.IO connection. The channel remains idle until an operator starts a
// verification from the fleet view.
useLiveStream('docker_container_verification')
// Downloads per inference node (model weights and container images with
// their storage) rendered by ModelArtifactsPanel inside each server card.
useLiveStream('model_artifact_inventory')
// Inference service replicas per inference node, rendered by
// InferenceServiceReplicaList inside each server card.
useLiveStream('inference_service_inventory')
// Software update progress per inference node: transient notices the server
// cards render live beside the per-node version (the durable view). The
// channel stays idle until an operator requests an update.
useLiveStream('inference_node_software_updates')
// Every inference node's recent CPU, RAM, GPU power and temperature, drawn
// as the usage charts in each server card, over the window in this page's URL.
const usageHistoryStore = useLiveStream('inference_node_usage_history')
const {
  windowMinutes: usageWindowMinutes,
  windowMinutesChoices: usageWindowMinutesChoices,
  selectWindowMinutes: selectUsageWindowMinutes,
} = useLiveChartWindow('inference_node_usage_history', () => usageHistoryStore.inferenceNodeUsageHistory)

// Whether this page is currently shown. True on mount and on every return,
// false while away. Passed to NodeCards so it refreshes the separate catalog
// only while active (Vue's descendant activate hooks are unreliable under
// KeepAlive, so we signal via a stable prop + watch instead).
const active = ref(true)

onActivated(() => {
  active.value = true
})

onDeactivated(() => {
  active.value = false
})
</script>
