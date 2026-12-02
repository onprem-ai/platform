<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="max-w-5xl h-[85vh] flex flex-col p-0">
      <DialogHeader class="px-6 pt-6 pb-4">
        <DialogTitle>Hardware details · {{ nodeName }}</DialogTitle>
        <DialogDescription>
          Inference node identity and canonical hardware inventory. Missing values are shown as not reported.
        </DialogDescription>
      </DialogHeader>
      <div class="min-h-0 flex-1 space-y-4 px-6 pb-6">
        <div class="grid gap-3 rounded-md border bg-muted/20 p-4 text-sm sm:grid-cols-2">
          <div>
            <div class="text-xs text-muted-foreground">Inference Node ID</div>
            <div class="break-all font-mono">{{ inferenceNodeId }}</div>
          </div>
          <div>
            <div class="text-xs text-muted-foreground">Inference node version</div>
            <div class="font-mono">{{ inferenceNodeVersion || 'N/A' }}</div>
          </div>
        </div>
        <!-- The machine identity section: the hardware fingerprint's signals,
             rendered deliberately -- an operator meets them here first, never
             in the raw inventory dump below. A node whose software reports no
             identity facts gets one explanatory line, not a wall of
             "not reported"; an unreadable signal on a reporting node is
            honest about it instead of pretending the machine lacks it. -->
        <div
          v-if="inventory"
          class="grid gap-3 rounded-md border bg-muted/20 p-4 text-sm sm:grid-cols-2"
          data-testid="machine-identity-section"
        >
          <div class="sm:col-span-2 text-xs font-medium text-foreground">
            Machine identity
            <span class="font-normal text-muted-foreground">
              (what recognizes this machine after a reinstall)
            </span>
          </div>
          <div
            v-if="!identitySignalsPresent"
            class="sm:col-span-2 text-xs text-muted-foreground"
            data-testid="machine-identity-not-reported"
          >
            This inference node's software does not report machine identity
            facts. A release that collects them fills this in: the machine's
            firmware id, its serial numbers, and its network addresses will
            appear here, and the control plane can then recognize the machine
            after a reinstall.
          </div>
          <template v-else>
            <div v-for="field in identityFields" :key="field.label">
              <div class="text-xs text-muted-foreground">{{ field.label }}</div>
              <div v-if="field.value" class="break-all font-mono text-xs">{{ field.value }}</div>
              <div v-else class="text-xs text-muted-foreground">not reported</div>
            </div>
          </template>
        </div>
        <div class="min-h-0 h-[calc(100%-5rem)]">
          <JsonViewer :value="formattedInventory" />
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import JsonViewer from '@/components/JsonViewer.vue'
import type { KeyedNodeHardwareInventory } from '@/types'

const props = defineProps<{
  open: boolean
  nodeName: string
  inferenceNodeId: string
  inferenceNodeVersion: string
  inventory: KeyedNodeHardwareInventory | null
}>()

const emit = defineEmits<{
  'update:open': [value: boolean]
}>()

const formattedInventory = computed(() => JSON.stringify(props.inventory, null, 2))

/** Whether the node answered any identity fact at all. A node that could read
 * none answers none, and one honest sentence about that says more than eight
 * rows of "not reported". The two fingerprint lists are read as absent when a
 * control plane on another release than this page sent none: rendered as
 * absence, never a value to invent and never a reason this dialog cannot draw. */
const identitySignalsPresent = computed(() => {
  const inventory = props.inventory
  if (inventory === null) return false
  return (
    inventory.tpm_ek_public_key !== null
    || inventory.system.product_uuid !== null
    || inventory.system.serial !== null
    || inventory.system.chassis_serial !== null
    || (inventory.baseboard !== null && inventory.baseboard.serial !== null)
    || inventory.operating_system.machine_id !== null
    || (inventory.network_interface_mac_addresses ?? []).length > 0
    || (inventory.disk_serial_numbers ?? []).length > 0
  )
})

const identityFields = computed(() => {
  const inventory = props.inventory
  if (inventory === null) return []
  const joined = (values: string[]) => (values.length > 0 ? values.join(', ') : null)
  return [
    {
      label: 'TPM security chip',
      value: inventory.tpm_ek_public_key
        ? 'present (its key is recorded)'
        : 'not readable on this machine',
    },
    { label: 'Firmware id', value: inventory.system.product_uuid },
    { label: 'Serial number', value: inventory.system.serial },
    { label: 'Mainboard serial number', value: inventory.baseboard?.serial ?? null },
    { label: 'Chassis serial number', value: inventory.system.chassis_serial },
    { label: 'Operating system id', value: inventory.operating_system.machine_id },
    { label: 'Network addresses', value: joined(inventory.network_interface_mac_addresses ?? []) },
    { label: 'Disk serial numbers', value: joined(inventory.disk_serial_numbers ?? []) },
  ]
})
</script>
