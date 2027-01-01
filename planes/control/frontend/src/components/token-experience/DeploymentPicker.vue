<script setup lang="ts">
import { computed, onBeforeUnmount } from 'vue'
import { Check, ChevronDown, Layers, Loader2, Server } from 'lucide-vue-next'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { useAuthStore } from '@/stores/auth'
import { useLiveStream } from '@/stores/liveStats'
import type { DeploymentFocus, RequestTiming } from './measurements'

const props = defineProps<{ requests: RequestTiming[] }>()
const focus = defineModel<DeploymentFocus | null>({ required: true })
const emit = defineEmits<{ preview: [target: DeploymentFocus | null | undefined] }>()
const store = useAuthStore().can('inference-services:read') ? useLiveStream('inference_service_inventory') : null
const refusal = computed(() => store?.subscriptionRefusals.inference_service_inventory)

// Reka briefly focuses the menu itself between rows. Let the next item
// cancel the reset before the charts redraw with the saved selection.
let restoreFrame: number | undefined
function cancelRestore() {
  if (restoreFrame !== undefined) cancelAnimationFrame(restoreFrame)
  restoreFrame = undefined
}
onBeforeUnmount(cancelRestore)

function preview(target: DeploymentFocus | null | undefined) {
  cancelRestore()
  emit('preview', target)
}

// Reka focuses items on both mouse movement and keyboard navigation.
function itemEvents(target: DeploymentFocus | null) {
  return {
    focus: () => preview(target),
    blur: () => { restoreFrame = requestAnimationFrame(() => preview(undefined)) },
    select: () => { focus.value = target },
  }
}

interface Service {
  id: string
  name: string
  replicas: Map<string, string>
}

// Inventory supplies idle deployments and human-readable node names. The window
// also retains requests from replicas that have since been removed.
const services = computed(() => {
  const groups = new Map<string, Service>()
  function add(id: string, name: string, replica: string | null, node?: string) {
    let service = groups.get(id)
    if (!service) {
      service = { id, name, replicas: new Map() }
      groups.set(id, service)
    }
    if (replica && !service.replicas.has(replica)) service.replicas.set(replica, node || 'Replica')
  }
  for (const node of Object.values(store?.inferenceServiceInventory?.inference_nodes_by_id ?? {})) {
    for (const replica of Object.values(node.inference_service_replicas_by_id)) {
      add(replica.inference_service_id, replica.routing_model_id ?? replica.deploy_profile_path,
        replica.inference_service_replica_id, node.display_name)
    }
  }
  for (const row of props.requests) {
    if (row.inference_service_id) {
      add(row.inference_service_id, row.routing_model_id ?? 'Service', row.inference_service_replica_id)
    }
  }
  return [...groups.values()]
    .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id))
    .map(({ id, name, replicas }) => ({
      id, name,
      replicas: [...replicas].sort(([a, x], [b, y]) => x.localeCompare(y) || a.localeCompare(b)),
    }))
})
</script>

<template>
  <DropdownMenu @update:open="open => { if (!open) preview(undefined) }">
    <DropdownMenuTrigger as-child>
      <button type="button" class="control inline-flex h-8 max-w-60 items-center gap-2 px-2.5 text-xs"
        :aria-label="'Deployment: ' + (focus?.label ?? 'All deployments')" :title="focus?.label">
        <Layers class="size-3.5 shrink-0 text-muted-foreground" />
        <span class="truncate">{{ focus?.label ?? 'All deployments' }}</span>
        <ChevronDown class="size-3.5 shrink-0 text-muted-foreground" />
      </button>
    </DropdownMenuTrigger>
    <DropdownMenuContent align="end" class="max-h-[min(65vh,28rem)] w-80 max-w-[90vw] overflow-y-auto">
      <DropdownMenuItem v-on="itemEvents(null)">
        <Layers /> All deployments <Check v-if="!focus" class="ml-auto text-primary" />
      </DropdownMenuItem>
      <DropdownMenuSeparator />
      <p v-if="refusal" class="p-2 text-xs text-muted-foreground">{{ refusal }}</p>
      <Loader2 v-else-if="store && !store.inferenceServiceInventory" class="m-2 size-4 animate-spin" aria-label="Loading deployments" />
      <p v-else-if="!services.length" class="p-2 text-xs text-muted-foreground">No deployments in this window.</p>
      <div v-for="service in services" :key="service.id" role="group" :aria-label="service.name">
        <DropdownMenuItem :title="service.name + ' · ' + service.id"
          v-on="itemEvents({ service: service.id, replica: null, label: service.name + ' · ' + service.id.slice(0, 8) })">
          <Layers class="shrink-0" />
          <span class="truncate font-medium">{{ service.name }}</span>
          <code class="text-xs text-muted-foreground">{{ service.id.slice(0, 8) }}</code>
          <Check v-if="focus?.service === service.id && !focus.replica" class="ml-auto shrink-0 text-primary" />
        </DropdownMenuItem>
        <div class="ml-4 border-l pl-2">
          <DropdownMenuItem v-for="[id, node] in service.replicas" :key="id" :title="node + ' · ' + id"
            v-on="itemEvents({ service: service.id, replica: id, label: node + ' · ' + id.slice(0, 8) })">
            <Server class="shrink-0 text-muted-foreground" />
            <span class="truncate">{{ node }}</span>
            <code class="text-xs text-muted-foreground">{{ id.slice(0, 8) }}</code>
            <Check v-if="focus?.replica === id" class="ml-auto shrink-0 text-primary" />
          </DropdownMenuItem>
        </div>
      </div>
    </DropdownMenuContent>
  </DropdownMenu>
</template>
