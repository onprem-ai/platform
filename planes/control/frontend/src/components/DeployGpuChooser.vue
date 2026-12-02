<!-- src/components/DeployGpuChooser.vue -->
<template>
  <div class="flex flex-col gap-1" :data-testid="testId">
    <!-- The node's host RAM, as the control plane computed it for the list as it
         stands (overbooked when negative, as for GPU memory), and the profile's
         container memory limit with its verdict against this node's RAM. Advice: the
         deploy goes ahead either way. -->
    <template v-if="node !== null">
      <div
        class="flex items-start gap-1 text-xs"
        :class="hostRamOverbooked ? 'text-amber-700 dark:text-amber-500' : 'text-muted-foreground'"
        :data-testid="`${testId}-host-ram`"
      >
        <AlertTriangle v-if="hostRamOverbooked" class="mt-0.5 h-3 w-3 flex-shrink-0" aria-hidden="true" />
        <span class="min-w-0 select-text">{{ hostRamLine }}</span>
      </div>
      <div
        class="flex items-start gap-1 text-xs"
        :class="limitAboveRam ? 'text-amber-700 dark:text-amber-500' : 'text-muted-foreground'"
        :data-testid="`${testId}-container-memory-limit`"
      >
        <AlertTriangle
          v-if="limitAboveRam"
          class="mt-0.5 h-3 w-3 flex-shrink-0"
          aria-hidden="true"
        />
        <span class="min-w-0 select-text">{{ containerMemoryLimitLine }}</span>
      </div>
    </template>
    <p v-if="node === null" class="text-xs text-muted-foreground">
      Choose an inference node to see its GPUs.
    </p>
    <p v-else-if="node.gpus.length === 0" class="rounded-md border border-dashed p-2 text-xs text-muted-foreground">
      {{ node.display_name }} has not reported any GPUs yet.
    </p>
    <p
      v-else-if="shownGpus.length === 0"
      class="rounded-md border border-dashed p-2 text-xs text-muted-foreground"
      :data-testid="`${testId}-none-suitable`"
    >
      No compatible GPU on {{ node.display_name }}; clear "Compatible GPUs only" in the list menu to see all {{ node.gpus.length }}.
    </p>
    <label
      v-for="gpu in shownGpus"
      :key="gpu.gpu_uuid"
      class="flex items-start gap-2 rounded-md border p-2 text-xs"
      :class="takenByAnother(gpu) ? 'cursor-not-allowed opacity-60' : 'cursor-pointer hover:bg-accent/50'"
      :data-testid="`${testId}-${gpu.gpu_uuid}`"
    >
      <input
        type="checkbox"
        class="mt-0.5 h-4 w-4 flex-shrink-0 accent-primary"
        :value="gpu.gpu_uuid"
        :checked="selectedGpuUuids.includes(gpu.gpu_uuid)"
        :disabled="disabled || takenByAnother(gpu) || (node?.unusable_reasons.length ?? 0) > 0"
        @change="toggle(gpu.gpu_uuid, ($event.target as HTMLInputElement).checked)"
      />
      <div class="min-w-0 flex-1 space-y-0.5">
        <div class="flex min-w-0 items-center gap-2">
          <span class="truncate font-medium text-foreground">{{ gpu.display_name ?? 'GPU' }}</span>
          <ShortUuid :uuid="gpu.gpu_uuid" />
        </div>
        <div class="text-muted-foreground" :data-testid="`${testId}-${gpu.gpu_uuid}-vram`">
          {{ vramLine(gpu) }}
        </div>
        <div
          v-for="mismatch in [gpu.vram.hardware_product_memory_mismatch, gpu.vram.hardware_product_nvidia_cuda_compute_capability_mismatch].filter((value) => value !== null)"
          :key="mismatch ?? ''"
          class="flex items-start gap-1 text-amber-700 dark:text-amber-500"
          :data-testid="`${testId}-${gpu.gpu_uuid}-hardware-mismatch`"
        >
          <AlertTriangle class="mt-0.5 h-3 w-3 flex-shrink-0" />
          <span class="min-w-0 select-text">{{ mismatch }}</span>
        </div>
        <!-- Why automatic placement passes this GPU by; it can still be ticked, with
             the matching warning, unless another entry already runs on it. -->
        <div
          v-for="reason in reasonsFor(gpu)"
          :key="reason"
          class="flex items-start gap-1 text-muted-foreground"
          data-testid="gpu-ineligibility-reason"
        >
          <Info class="mt-0.5 h-3 w-3 flex-shrink-0" />
          <span class="min-w-0 select-text">{{ reason }}</span>
        </div>
      </div>
    </label>
  </div>
</template>

<script setup lang="ts">
/**
 * The GPUs of one inference node on the deploy page, each with a checkbox.
 *
 * Every figure and reason is the control plane's answer to `propose-replica-placement`
 * for the list as it stands. A GPU cannot be ticked when an entry of the Replicas list
 * already runs on it (a GPU runs at most one replica of a service), or when its node
 * cannot take replicas. With
 * `suitableOnly` (the list menu's "Compatible GPUs only"), a GPU the control plane does
 * not call suitable is hidden, unless it is ticked: a ticked GPU never disappears from under the operator.
 */
import { computed } from 'vue'
import { AlertTriangle, Info } from 'lucide-vue-next'
import ShortUuid from '@/components/ShortUuid.vue'
import { formatMemorySize, memoryLedgerLine } from '@/utils/formatSize'
import type {
  PlacementGpuView,
  PlacementInferenceNodeView,
} from '@/utils/inferenceServiceCommands'

const props = withDefaults(
  defineProps<{
    node: PlacementInferenceNodeView | null
    selectedGpuUuids: string[]
    /** The list number of the entry this chooser edits; null for a replica not yet in
     * the list. A GPU the control plane reports under this number is this entry's own. */
    ownReplicaNumber: number | null
    disabled?: boolean
    /** Hide the GPUs the control plane does not call suitable (the ticked ones stay). */
    suitableOnly?: boolean
    /** The profile's largest container memory limit, from the same answer; null when
     * the profile sets none. */
    containerMemoryLimitBytes: number | null
    testId: string
  }>(),
  { disabled: false, suitableOnly: false },
)

const shownGpus = computed<PlacementGpuView[]>(() =>
  (props.node?.gpus ?? []).filter(
    (gpu) => !props.suitableOnly || gpu.suitable || props.selectedGpuUuids.includes(gpu.gpu_uuid),
  ),
)

const emit = defineEmits<{
  (event: 'update:selectedGpuUuids', gpuUuids: string[]): void
}>()

function takenByAnother(gpu: PlacementGpuView): boolean {
  return gpu.drafted_replica_number !== null && gpu.drafted_replica_number !== props.ownReplicaNumber
}

/** The reasons to show beside a GPU. On a GPU this entry already holds, the control
 * plane's "already runs a replica of this service in your list" is this entry itself,
 * not a reason against it. */
function reasonsFor(gpu: PlacementGpuView): string[] {
  if (takenByAnother(gpu)) {
    return [`Used by replica ${gpu.drafted_replica_number} of the Replicas list`]
  }
  if (gpu.drafted_replica_number !== null) return []
  return gpu.ineligibility_reasons
}

/** `12 GiB free · 84 GiB allocated / 96 GiB total`: what planning sees, as the control
 * plane computed it, with `N/A` for a part the node did not report. */
function vramLine(gpu: PlacementGpuView): string {
  return memoryLedgerLine(
    gpu.free_vram_after_draft_bytes,
    gpu.vram.vram_allocated_bytes,
    gpu.vram.total_vram_bytes,
  )
}

/** The control plane's verdict: the profile's container memory limit is above this
 * node's RAM. */
const limitAboveRam = computed(() => props.node?.profile_container_memory_limit_above_total_host_ram ?? false)

const hostRamOverbooked = computed(() => (props.node?.free_host_ram_after_draft_bytes ?? 0) < 0)

/** `Host RAM: 7 GiB free · 24 GiB allocated / 31 GiB total`: what planning sees of the
 * node's RAM once the list is counted, with `N/A` for a part the node did not report. */
const hostRamLine = computed(() => {
  const node = props.node
  if (node === null) return ''
  return `Host RAM: ${memoryLedgerLine(
    node.free_host_ram_after_draft_bytes,
    node.host_ram.host_ram_allocated_bytes,
    node.host_ram.memory_total_bytes,
  )}`
})

/** The profile's container memory limit, and whether it is above this node's RAM. */
const containerMemoryLimitLine = computed(() => {
  const node = props.node
  if (node === null) return ''
  if (props.containerMemoryLimitBytes === null) return 'Container memory limit: none set'
  const limit = formatMemorySize(props.containerMemoryLimitBytes)
  if (!limitAboveRam.value) return `Container memory limit: ${limit}`
  const total = node.host_ram.memory_total_bytes === null
    ? 'N/A'
    : formatMemorySize(node.host_ram.memory_total_bytes)
  return `Container memory limit: ${limit}, above this node's ${total} of RAM`
})

function toggle(gpuUuid: string, checked: boolean): void {
  const next = props.selectedGpuUuids.filter((selected) => selected !== gpuUuid)
  if (checked) next.push(gpuUuid)
  emit('update:selectedGpuUuids', next)
}
</script>
