<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="flex max-h-[88vh] flex-col p-0 max-w-6xl">
      <DialogHeader class="px-6 pt-6 pb-4">
        <DialogTitle>Processes using GPUs · {{ nodeName }}</DialogTitle>
        <DialogDescription>
          What the inference node itself reports about each GPU, and who it says owns the process.
          Nothing here is inferred: if the node could not measure something, the cell says so.
        </DialogDescription>
      </DialogHeader>

      <div class="min-h-0 flex-1 space-y-4 overflow-y-auto px-6 pb-6">
        <div
          v-if="loadError !== null"
          class="rounded-md border border-destructive/40 bg-destructive/10 p-3 text-xs text-destructive"
        >
          <div class="font-medium">Could not read the GPU processes on this inference node</div>
          <div class="mt-1 break-words font-mono">{{ loadError }}</div>
          <Button size="sm" variant="outline" class="mt-2" @click="load">Try again</Button>
        </div>

        <div v-if="loading" class="py-10 text-center text-sm text-muted-foreground">
          Asking the inference node what holds its GPUs…
        </div>

        <template v-else-if="inspection !== null">
          <p
            v-if="inspection.processes.length === 0"
            class="py-8 text-center text-sm text-muted-foreground"
          >
            No process reports using a GPU on this inference node.
          </p>

          <template v-else>
            <!-- The flat list is the default and stays exactly as it was; the tree is an
                 additional way to read the same rows, one click away in either direction. -->
            <div class="flex justify-end gap-1">
              <Button
                size="sm"
                :variant="viewMode === 'list' ? 'default' : 'outline'"
                @click="viewMode = 'list'"
              >
                List
              </Button>
              <Button
                size="sm"
                :variant="viewMode === 'tree' ? 'default' : 'outline'"
                @click="viewMode = 'tree'"
              >
                Tree
              </Button>
            </div>

            <Table v-if="viewMode === 'list'">
            <TableHeader>
              <TableRow>
                <TableHead>GPU</TableHead>
                <TableHead>PID</TableHead>
                <TableHead>Process</TableHead>
                <TableHead class="text-right">GPU memory</TableHead>
                <TableHead>Owner</TableHead>
                <TableHead>Container</TableHead>
                <TableHead>Whose work</TableHead>
                <TableHead v-if="auth.can('inference-nodes:write')"></TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              <template v-for="process in inspection.processes" :key="`${process.compute_device_id}-${process.process_id}`">
                <TableRow>
                  <TableCell class="font-mono text-xs">{{ shortDeviceId(process.compute_device_id) }}</TableCell>
                  <TableCell class="font-mono text-xs">{{ process.process_id }}</TableCell>
                  <TableCell class="max-w-[220px]">
                    <div class="truncate text-xs" :title="process.command_line ?? process.reported_process_name ?? ''">
                      {{ process.command_line ?? process.reported_process_name ?? 'not reported' }}
                    </div>
                    <div class="text-[10px] text-muted-foreground">{{ attributionLabel(process.attribution) }}</div>
                  </TableCell>
                  <TableCell class="text-right font-mono text-xs">
                    {{ formatDeviceMemory(process.used_device_memory_bytes) }}
                  </TableCell>
                  <TableCell class="text-xs">
                    {{ ownerLabel(process) }}
                    <div v-if="process.started_at" class="text-[10px] text-muted-foreground">
                      since {{ formatStartedAt(process.started_at) }}
                    </div>
                  </TableCell>
                  <TableCell class="text-xs">
                    <template v-if="process.container_name">
                      {{ process.container_name }}
                      <div
                        v-if="process.inference_service_replica_id"
                        class="font-mono text-[10px] text-muted-foreground"
                        :title="process.inference_service_replica_id"
                      >
                        replica {{ process.inference_service_replica_id.slice(0, 8) }}
                      </div>
                    </template>
                    <span v-else class="text-muted-foreground">not containerised</span>
                  </TableCell>
                  <TableCell>
                    <span :class="ownershipClass(process.ownership)">{{ ownershipLabel(process.ownership) }}</span>
                    <button
                      class="ml-1 text-[10px] text-muted-foreground underline-offset-2 hover:underline"
                      @click="toggleEvidence(process.process_id)"
                    >
                      {{ expandedProcessId === process.process_id ? 'hide why' : 'why?' }}
                    </button>
                  </TableCell>
                  <TableCell v-if="auth.can('inference-nodes:write')" class="text-right">
                    <Button
                      size="sm"
                      variant="outline"
                      :disabled="stoppingProcessId !== null"
                      @click="beginStop(process)"
                    >
                      Stop
                    </Button>
                  </TableCell>
                </TableRow>
                <tr v-if="expandedProcessId === process.process_id">
                  <td :colspan="auth.can('inference-nodes:write') ? 8 : 7" class="bg-muted/30 px-4 py-3 text-xs">
                    <dl class="grid gap-1">
                      <div>
                        <dt class="inline text-muted-foreground">Why this classification: </dt>
                        <dd class="inline font-mono">{{ process.ownership_evidence }}</dd>
                      </div>
                      <div v-if="process.termination_blocker">
                        <dt class="inline text-muted-foreground">Why stopping is refused: </dt>
                        <dd class="inline font-mono">{{ process.termination_blocker }}</dd>
                      </div>
                      <div v-if="process.container_id">
                        <dt class="inline text-muted-foreground">Container id: </dt>
                        <dd class="inline font-mono">{{ process.container_id }}</dd>
                      </div>
                      <div v-if="process.parent_process_id !== null">
                        <dt class="inline text-muted-foreground">Parent PID: </dt>
                        <dd class="inline font-mono">{{ process.parent_process_id }}</dd>
                      </div>
                    </dl>
                  </td>
                </tr>
              </template>
            </TableBody>
          </Table>

          <div v-else data-testid="process-tree" class="space-y-5">
            <div v-for="forest in forests" :key="forest.computeDeviceId" class="space-y-3">
              <div class="font-mono text-xs text-muted-foreground">
                {{ shortDeviceId(forest.computeDeviceId) }}
              </div>
              <div
                v-for="tree in forest.roots"
                :key="tree.root.process_id"
                class="rounded-md border"
              >
                <div class="flex items-start justify-between gap-3 border-b px-3 py-2">
                  <div class="min-w-0">
                    <div class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                      <span :class="ownershipClass(tree.root.ownership)">
                        {{ ownershipLabel(tree.root.ownership) }}
                      </span>
                      <span class="text-xs">{{ tree.sharedContainerName ?? 'not containerised' }}</span>
                      <span
                        v-if="tree.replicaId"
                        class="font-mono text-[10px] text-muted-foreground"
                        :title="tree.replicaId"
                      >
                        replica {{ tree.replicaId.slice(0, 8) }}
                      </span>
                      <span class="text-[10px] text-muted-foreground">{{ ownerLabel(tree.root) }}</span>
                    </div>
                    <div
                      class="mt-0.5 truncate text-xs"
                      :title="tree.root.command_line ?? tree.root.reported_process_name ?? ''"
                    >
                      {{ tree.root.command_line ?? tree.root.reported_process_name ?? 'not reported' }}
                    </div>
                  </div>
                  <div class="shrink-0 text-right">
                    <div class="font-mono text-xs">{{ formatDeviceMemory(tree.knownMemoryBytes) }}</div>
                    <div v-if="tree.hasUnreportedMemory" class="text-[10px] text-muted-foreground">
                      some rows not reported
                    </div>
                  </div>
                </div>
                <ul>
                  <li
                    v-for="row in tree.rows"
                    :key="row.process.process_id"
                    class="flex items-start justify-between gap-3 border-b px-3 py-1.5 last:border-b-0"
                    :style="{ paddingLeft: `${0.75 + row.depth * 1.25}rem` }"
                  >
                    <div class="flex min-w-0 items-baseline gap-2">
                      <span class="shrink-0 font-mono text-[10px] text-muted-foreground">
                        {{ row.process.process_id }}
                      </span>
                      <span
                        class="min-w-0 truncate text-xs"
                        :title="row.process.command_line ?? row.process.reported_process_name ?? ''"
                      >
                        {{ row.process.command_line ?? row.process.reported_process_name ?? 'not reported' }}
                      </span>
                      <span class="shrink-0 text-[10px] text-muted-foreground">
                        {{ attributionLabel(row.process.attribution) }}
                      </span>
                    </div>
                    <span class="shrink-0 font-mono text-[10px]">
                      {{ formatDeviceMemory(row.process.used_device_memory_bytes) }}
                    </span>
                  </li>
                </ul>
              </div>
            </div>
          </div>
          </template>

          <div v-if="inspection.source_notes.length > 0" class="space-y-1 text-xs text-muted-foreground">
            <div class="font-medium text-foreground">What this list does not include</div>
            <ul class="list-disc space-y-0.5 pl-4">
              <li v-for="note in inspection.source_notes" :key="note">{{ note }}</li>
            </ul>
          </div>

          <details v-if="inspection.evidence_sources.length > 0" class="text-xs text-muted-foreground">
            <summary class="cursor-pointer">Where these answers came from</summary>
            <ul class="mt-1 list-disc space-y-0.5 pl-4 font-mono">
              <li v-for="source in inspection.evidence_sources" :key="source">{{ source }}</li>
            </ul>
          </details>
        </template>

        <div
          v-if="stopTarget !== null"
          class="rounded-md border border-destructive/40 bg-destructive/5 p-4 text-xs"
        >
          <div class="text-sm font-medium">
            Stop PID {{ stopTarget.process_id }} on {{ nodeName }}?
          </div>
          <p class="mt-1 text-muted-foreground">
            {{ stopTarget.command_line ?? stopTarget.reported_process_name ?? 'process' }}
            using {{ formatDeviceMemory(stopTarget.used_device_memory_bytes) }} of GPU memory.
            The inference node records your reason next to the outcome.
          </p>
          <p v-if="stopTarget.termination_blocker" class="mt-2 font-mono text-destructive">
            {{ stopTarget.termination_blocker }}
          </p>
          <div class="mt-3 flex flex-col gap-2">
            <Label for="stop-reason">Reason (required)</Label>
            <Input
              id="stop-reason"
              v-model="stopReason"
              placeholder="What this process is, and why it should stop"
            />
            <label
              v-if="stopTarget.force_overridable"
              class="flex items-center gap-2 text-xs"
            >
              <input v-model="stopForce" type="checkbox" class="h-3.5 w-3.5" />
              Override the policy refusal anyway
            </label>
            <p v-else class="text-[10px] text-muted-foreground">
              This refusal cannot be overridden: the inference node considers stopping this
              process structurally unsafe, whatever is asked.
            </p>
          </div>
          <div class="mt-3 flex justify-end gap-2">
            <Button size="sm" variant="outline" @click="cancelStop">Cancel</Button>
            <Button
              size="sm"
              variant="destructive"
              :disabled="stopReason.trim().length < 3 || stoppingProcessId !== null"
              @click="confirmStop"
            >
              {{ stoppingProcessId === null ? 'Stop it' : 'Stopping…' }}
            </Button>
          </div>
        </div>

        <div
          v-if="stopMessage !== null"
          class="rounded-md border p-3 text-xs"
          :class="stopMessageTone"
        >
          <div class="font-medium">{{ stopOutcomeLabel }}</div>
          <div class="mt-1 break-words font-mono">{{ stopMessage }}</div>
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { toast } from 'vue-sonner'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { useAuthStore } from '@/stores/auth'
import {
  ATTRIBUTION_LABELS,
  MECHANISM_LABELS,
  OUTCOME_LABELS,
  OWNERSHIP_LABELS,
  OWNERSHIP_TONES,
  buildDeviceProcessForests,
  describeComputeDeviceProcessError,
  fetchComputeDeviceProcesses,
  formatDeviceMemory,
  terminateComputeDeviceProcess,
  type ComputeDeviceProcess,
  type ComputeDeviceProcessInspection,
  type ComputeDeviceProcessOwnership,
  type TerminationOutcome,
} from '@/utils/computeDeviceProcesses'

const props = defineProps<{ open: boolean; nodeName: string; inferenceNodeId: string }>()
const emit = defineEmits<{ 'update:open': [value: boolean] }>()

const auth = useAuthStore()
const inspection = ref<ComputeDeviceProcessInspection | null>(null)
const loading = ref(false)
const loadError = ref<string | null>(null)
const expandedProcessId = ref<number | null>(null)
// The flat list is the default; the tree is the same rows, read as the forest the node's
// parent links describe. Reset on close so every opening starts from the default view.
const viewMode = ref<'list' | 'tree'>('list')
const stopTarget = ref<ComputeDeviceProcess | null>(null)
const stopReason = ref('')
const stopForce = ref(false)
const stoppingProcessId = ref<number | null>(null)
const stopMessage = ref<string | null>(null)
const stopOutcome = ref<TerminationOutcome | null>(null)

const stopOutcomeLabel = computed(() =>
  stopOutcome.value === null ? '' : OUTCOME_LABELS[stopOutcome.value],
)

const forests = computed(() =>
  inspection.value === null ? [] : buildDeviceProcessForests(inspection.value.processes),
)
const stopMessageTone = computed(() => {
  if (stopOutcome.value === 'terminated' || stopOutcome.value === 'already_gone') {
    return 'border-emerald-500/40 bg-emerald-500/10'
  }
  if (stopOutcome.value === 'refused') return 'border-amber-500/40 bg-amber-500/10'
  return 'border-destructive/40 bg-destructive/10'
})

watch(
  () => props.open,
  (isOpen) => {
    if (!isOpen) {
      inspection.value = null
      loadError.value = null
      stopTarget.value = null
      stopMessage.value = null
      stopOutcome.value = null
      expandedProcessId.value = null
      viewMode.value = 'list'
      return
    }
    void load()
  },
  // Immediate so a parent that renders this already open still gets an observation; without
  // it the panel would be an empty frame with no request ever sent.
  { immediate: true },
)

async function load(): Promise<void> {
  loading.value = true
  loadError.value = null
  try {
    inspection.value = await fetchComputeDeviceProcesses(props.inferenceNodeId)
  } catch (error) {
    // The list stays on screen when a refresh fails: an operator comparing what changed
    // needs the previous observation, and the banner says it may be out of date.
    loadError.value = describeComputeDeviceProcessError(error)
  } finally {
    loading.value = false
  }
}

function toggleEvidence(processId: number): void {
  expandedProcessId.value = expandedProcessId.value === processId ? null : processId
}

function beginStop(process: ComputeDeviceProcess): void {
  stopTarget.value = process
  stopReason.value = ''
  stopForce.value = false
  stopMessage.value = null
  stopOutcome.value = null
}

function cancelStop(): void {
  stopTarget.value = null
}

async function confirmStop(): Promise<void> {
  const target = stopTarget.value
  if (target === null) return
  stoppingProcessId.value = target.process_id
  try {
    const result = await terminateComputeDeviceProcess({
      inferenceNodeId: props.inferenceNodeId,
      processId: target.process_id,
      reason: stopReason.value.trim(),
      force: stopForce.value,
    })
    stopOutcome.value = result.outcome
    // The node's own sentence about what it did, including both halves when it tried a
    // container stop and a signal and neither worked.
    stopMessage.value = `${result.message} [${MECHANISM_LABELS[result.mechanism]}${
      result.signals_sent.length > 0 ? `: ${result.signals_sent.join(', ')}` : ''
    }]`
    stopTarget.value = null
    if (result.outcome === 'refused' || result.outcome === 'failed') {
      toast.error(`The inference node did not stop PID ${result.process_id}`)
    } else {
      toast.success(`${OUTCOME_LABELS[result.outcome]} PID ${result.process_id}`)
    }
    // Re-read the whole device list rather than showing `device_after`, which covers only
    // the GPU the stop was performed on. On a multi-GPU node that would silently narrow the
    // view and leave an operator believing the other GPUs were empty too.
    await load()
  } catch (error) {
    stopOutcome.value = 'failed'
    stopMessage.value = describeComputeDeviceProcessError(error)
  } finally {
    stoppingProcessId.value = null
  }
}

function ownershipLabel(ownership: ComputeDeviceProcessOwnership): string {
  return OWNERSHIP_LABELS[ownership]
}

function ownershipClass(ownership: ComputeDeviceProcessOwnership): string {
  const tone = OWNERSHIP_TONES[ownership]
  if (tone === 'danger') return 'text-xs text-destructive'
  if (tone === 'warn') return 'text-xs text-amber-600'
  return 'text-xs text-muted-foreground'
}

function ownerLabel(process: ComputeDeviceProcess): string {
  if (process.effective_uid === null) return 'not reported'
  return process.effective_user_name !== null
    ? `${process.effective_user_name} (uid ${process.effective_uid})`
    : `uid ${process.effective_uid}`
}

function attributionLabel(attribution: keyof typeof ATTRIBUTION_LABELS): string {
  return ATTRIBUTION_LABELS[attribution]
}

function shortDeviceId(computeDeviceId: string): string {
  return computeDeviceId.startsWith('GPU-') ? computeDeviceId.slice(4, 12) : computeDeviceId
}

function formatStartedAt(startedAt: string): string {
  const date = new Date(startedAt)
  return Number.isNaN(date.getTime()) ? startedAt : date.toLocaleString()
}
</script>
