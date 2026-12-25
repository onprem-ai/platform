<template>
  <!-- One table of software components. Both the control plane and the inference node
       tables use it, so the shared columns are the same columns in the same order:
       Name, IP address, Current version, Update available, Status, then the table's
       own columns (the `extra` slots), then Update. -->
  <Table :data-testid="testId">
    <TableHeader>
      <TableRow>
        <TableHead>Name</TableHead>
        <TableHead>IP address</TableHead>
        <TableHead>Current version</TableHead>
        <TableHead>Update available</TableHead>
        <TableHead>Status</TableHead>
        <slot name="extra-heads" />
        <TableHead class="w-0 text-right"><span class="sr-only">Update</span></TableHead>
      </TableRow>
    </TableHeader>
    <TableBody>
      <!-- Until the control plane answered: one row with a spinner, never rows of N/A. -->
      <TableRow v-if="rows === null">
        <TableCell :colspan="columnCount" class="text-center" :data-testid="`${testId}-loading`">
          <Loader2 class="mx-auto h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" />
        </TableCell>
      </TableRow>
      <TableRow v-else-if="rows.length === 0">
        <TableCell :colspan="columnCount" class="text-center text-muted-foreground" :data-testid="`${testId}-empty`">
          {{ emptyText }}
        </TableCell>
      </TableRow>
      <TableRow
        v-for="row in rows ?? []"
        :key="rowKey(row)"
        :data-testid="`${testId}-row-${rowKey(row)}`"
      >
        <TableCell class="font-medium">{{ row.name }}</TableCell>
        <TableCell class="font-mono text-xs">{{ row.ip_address ?? 'N/A' }}</TableCell>
        <TableCell class="font-mono text-xs">{{ row.current_version ?? 'Not reported' }}</TableCell>
        <TableCell class="text-xs">
          <template v-if="row.update_available !== null">
            <span class="font-mono">{{ row.update_available }}</span>
            <!-- The release server's sentences: why the control plane takes this step
                 first, or why an inference node's update needs maintenance. -->
            <InfoHint
              v-if="'update_step_reason' in row && row.update_step_reason"
              :text="String(row.update_step_reason)"
              :data-testid="`${testId}-update-step-${rowKey(row)}`"
            />
            <InfoHint
              v-if="'maintenance_for_update_reason' in row && row.maintenance_for_update_reason"
              :text="String(row.maintenance_for_update_reason)"
              :data-testid="`${testId}-update-maintenance-${rowKey(row)}`"
            />
          </template>
          <!-- No release to install: "Up to date", or N/A with the control plane's
               reason (the offer could not be read) in its tooltip. -->
          <span
            v-else
            class="text-muted-foreground"
            :class="row.update_available_reason === 'Up to date' ? '' : 'cursor-help'"
            :title="row.update_available_reason ?? undefined"
            :data-testid="`${testId}-update-available-${rowKey(row)}`"
          >{{ row.update_available_reason === 'Up to date' ? 'Up to date' : 'N/A' }}</span>
        </TableCell>
        <TableCell class="text-xs text-muted-foreground">
          <div class="flex items-center gap-1">
            <slot name="status" :row="row">{{ row.status ?? 'N/A' }}</slot>
            <InfoHint
              v-if="row.status_message !== null"
              :text="row.status_message"
              :data-testid="`${testId}-status-message-${rowKey(row)}`"
            />
          </div>
        </TableCell>
        <slot name="extra-cells" :row="row" />
        <TableCell class="text-right">
          <div class="flex items-center justify-end gap-1">
            <Button
              variant="outline"
              size="sm"
              class="h-7 text-xs"
              :data-testid="`${testId}-update-${rowKey(row)}`"
              :disabled="row.update_unavailable_reason !== null"
              @click="emit('update', row)"
            >
              Update…
            </Button>
            <InfoHint
              v-if="row.update_unavailable_reason !== null"
              :text="row.update_unavailable_reason"
              :data-testid="`${testId}-update-unavailable-${rowKey(row)}`"
            />
          </div>
        </TableCell>
      </TableRow>
    </TableBody>
  </Table>
</template>

<script setup lang="ts" generic="Row extends SoftwareComponentView">
import { computed } from 'vue'
import { Loader2 } from 'lucide-vue-next'

import InfoHint from '@/components/InfoHint.vue'
import { Button } from '@/components/ui/button'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import type { SoftwareComponentView } from '@/utils/softwareComponents'

const props = defineProps<{
  /** The rows; null until the control plane answered. */
  rows: Row[] | null
  rowKey: (row: Row) => string
  /** How many columns the table's own `extra` slots add. */
  extraColumns?: number
  emptyText: string
  testId: string
}>()

const emit = defineEmits<{ (event: 'update', row: Row): void }>()

/** The five shared columns, the extra ones, and Update. */
const columnCount = computed(() => 6 + (props.extraColumns ?? 0))
</script>
