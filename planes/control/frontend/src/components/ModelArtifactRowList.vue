<template>
  <!-- One kind's artifacts in one group: the kind's label, then one row per
       artifact, or the absence marker when the group holds none of this kind. -->
  <div class="flex flex-col" :data-testid="`model-artifact-list-${kindTestId}`">
    <div v-if="showLabel" class="text-xs font-medium text-muted-foreground">{{ label }}</div>
    <div v-if="rows.length > 0" class="-mx-2 flex flex-col">
      <ModelArtifactRowItem
        v-for="row in rows"
        :key="row.key"
        :row="row"
        :group-deploy-profile-key="groupDeployProfileKey"
        :pending-action="pendingActionByRowKey[row.key] ?? null"
        :visible-error-message="visibleErrorMessage(row)"
        @retry="emit('action', row, 'retry')"
        @pause="emit('action', row, 'pause')"
        @resume="emit('action', row, 'resume')"
        @dismiss="emit('action', row, 'dismiss')"
        @cancel="emit('action', row, 'cancel')"
        @remove="emit('action', row, 'remove')"
        @details="emit('action', row, 'details')"
        @dismiss-error="emit('action', row, 'dismiss-error')"
      />
    </div>
    <div v-else class="text-xs text-muted-foreground" data-testid="model-artifact-list-empty">None</div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import ModelArtifactRowItem from '@/components/ModelArtifactRowItem.vue'
import type { ModelArtifactAction, ModelArtifactRow } from '@/utils/modelArtifactRows'

/** What a row asks the panel to do: a control-plane action, or a page-local one. */
export type ModelArtifactRowEvent = ModelArtifactAction | 'details' | 'dismiss-error'

const props = withDefaults(defineProps<{
  label: string
  /** Whether the list draws its own label line; off where a heading above
   * already names the kind. */
  showLabel?: boolean
  rows: ModelArtifactRow[]
  groupDeployProfileKey: string | null
  pendingActionByRowKey: Record<string, ModelArtifactAction>
  visibleErrorMessage: (row: ModelArtifactRow) => string | null
}>(), { showLabel: true })

const emit = defineEmits<{
  (event: 'action', row: ModelArtifactRow, action: ModelArtifactRowEvent): void
}>()

const kindTestId = computed(() => props.label.toLowerCase().replace(/\s+/g, '-'))
</script>
