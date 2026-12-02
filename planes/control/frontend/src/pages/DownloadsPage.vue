<template>
  <div class="space-y-6">
    <!-- Page Title with Breadcrumb -->
    <div class="flex items-center gap-3 text-2xl">
      <Box class="h-5 w-5 text-muted-foreground" />
      <template v-if="inferenceNodeId === undefined">
        <span
          class="font-semibold text-muted-foreground hover:text-foreground cursor-pointer transition-colors"
          @click="$router.push({ name: RouteNames.Models })"
        >AI Models</span>
      </template>
      <template v-else>
        <span
          class="font-semibold text-muted-foreground hover:text-foreground cursor-pointer transition-colors"
          @click="$router.push({ name: RouteNames.Servers })"
        >Servers</span>
        <span class="font-normal text-muted-foreground">/</span>
        <span class="truncate font-semibold text-muted-foreground">{{ selectedNodeDisplayName }}</span>
      </template>
      <span class="font-normal text-muted-foreground">/</span>
      <span class="font-semibold">Downloads</span>
    </div>

    <!-- Model weights per inference node. Model images (container image
         pulls) return here in slice 2 of the reconciliation-loops plan. -->
    <div v-if="liveStats.inferenceNodeInventory === null" class="flex items-center gap-2 py-8 text-sm text-muted-foreground">
      <Loader2 class="h-4 w-4 animate-spin" />
      <span>Loading inference nodes...</span>
    </div>

    <div v-else-if="inferenceNodeId !== undefined && nodes.length === 0" class="py-12 text-center text-muted-foreground">
      <Server class="mx-auto mb-3 h-12 w-12 opacity-50" />
      <p>Inference node {{ inferenceNodeId }} is not registered with the control plane</p>
      <p class="mt-1 text-xs">
        <router-link :to="{ name: RouteNames.Downloads }" class="underline underline-offset-2 hover:text-foreground">Show downloads on all inference nodes</router-link>
      </p>
    </div>

    <div v-else-if="nodes.length === 0" class="py-12 text-center text-muted-foreground">
      <Server class="mx-auto mb-3 h-12 w-12 opacity-50" />
      <p>No inference nodes</p>
      <p class="mt-1 text-xs">
        Downloads run on inference nodes. Connect one on the
        <router-link :to="{ name: RouteNames.Servers }" class="underline underline-offset-2 hover:text-foreground">Servers page</router-link>
        first.
      </p>
    </div>

    <div v-else class="space-y-4">
      <Card v-for="node in nodes" :key="node.inference_node_id">
        <CardHeader class="pb-3">
          <div class="flex flex-wrap items-center gap-3">
            <div class="min-w-0">
              <div class="mb-1 text-xs text-muted-foreground">Inference Node</div>
              <CardTitle class="truncate text-xl font-semibold tracking-tight">{{ inferenceNodeDisplayName(node) }}</CardTitle>
            </div>
            <span
              class="rounded-full border px-2.5 py-1 text-xs font-medium"
              :class="inferenceNodeStatusClass(node)"
            >
              {{ inferenceNodeStatusLabel(node) }}
            </span>
            <router-link
              :to="serverPageLinkFor(inferenceNodeDisplayName(node))"
              class="ml-auto text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
            >
              Server card
            </router-link>
          </div>
        </CardHeader>
        <CardContent>
          <ModelArtifactsPanel :inference-node-id="node.inference_node_id" />
        </CardContent>
      </Card>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * Downloads: one ModelArtifactsPanel per inference node.
 *
 * This page owns the live subscriptions (inference nodes for the list and
 * ordering, model artifact inventory for the panels). It is not a keep-alive
 * page, so mount/unmount drive subscribe/unsubscribe.
 *
 * With the optional `inferenceNodeId` route prop (`/nodes/:inferenceNodeId/downloads`)
 * the page shows only that inference node and its breadcrumb starts at Servers.
 */
import { computed } from 'vue'
import { Box, Loader2, Server } from 'lucide-vue-next'
import { RouteNames } from '@/router/route-names'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import ModelArtifactsPanel from '@/components/ModelArtifactsPanel.vue'
import { useLiveStream, type InferenceNodeOverview } from '@/stores/liveStats'
import {
  inferenceNodeDisplayName,
  inferenceNodeStatusClass,
  inferenceNodeStatusLabel,
  serverPageLinkFor,
  sortInferenceNodes,
} from '@/utils/inferenceNodeStatus'

const props = defineProps<{
  /** Restrict the page to one inference node; absent on the all-nodes route. */
  inferenceNodeId?: string
}>()

const liveStats = useLiveStream('inference_node_inventory')
useLiveStream('model_artifact_inventory')

const nodes = computed<InferenceNodeOverview[]>(() => {
  const all = Object.values(liveStats.inferenceNodeInventory?.inference_nodes_by_id ?? {})
    .map((entry) => entry.overview)
  const selected = props.inferenceNodeId === undefined
    ? all
    : all.filter((node) => (node.inference_node_id) === props.inferenceNodeId)
  return sortInferenceNodes(selected)
})

/** Breadcrumb label for the selected inference node; falls back to the id
 * while the inventory loads or when the node is unknown.
 */
const selectedNodeDisplayName = computed<string>(() => {
  const node = nodes.value[0]
  return node !== undefined ? inferenceNodeDisplayName(node) : (props.inferenceNodeId ?? '')
})
</script>
