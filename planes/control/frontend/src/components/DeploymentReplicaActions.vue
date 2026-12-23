<!-- src/components/DeploymentReplicaActions.vue -->
<template>
  <DropdownMenu>
    <DropdownMenuTrigger as-child>
      <slot />
    </DropdownMenuTrigger>
    <DropdownMenuContent align="end" class="min-w-[160px]">
      <!-- Always drawn; an action that is not available is disabled, with an info icon
           that takes the pointer back from the disabled item and says why. -->
      <DropdownMenuItem
        v-for="item in items"
        :key="item.kind"
        class="cursor-pointer text-xs"
        :class="item.kind === 'undeploy' ? 'text-destructive focus:text-destructive' : ''"
        :disabled="busy || item.unavailableReason !== null"
        :data-testid="`deployment-replica-${item.kind}-${name}`"
        @click="emit('act', item.kind)"
      >
        <component :is="item.icon" class="h-3.5 w-3.5" />
        {{ item.label }}
        <Tooltip v-if="item.unavailableReason !== null">
          <TooltipTrigger as-child>
            <span
              class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
              :aria-label="item.unavailableReason"
              :data-testid="`deployment-replica-${item.kind}-unavailable-${name}`"
            >
              <Info class="h-3.5 w-3.5" />
            </span>
          </TooltipTrigger>
          <TooltipContent class="max-w-xs">{{ item.unavailableReason }}</TooltipContent>
        </Tooltip>
      </DropdownMenuItem>
    </DropdownMenuContent>
  </DropdownMenu>
</template>

<script setup lang="ts">
/**
 * The actions on one replica or on several, for the Deployments page: the menu of a
 * replica's row and the menu of the selected replicas are this one component, so both
 * offer the same actions under the same conditions. The default slot is the button that
 * opens it; the page runs the action.
 */
import { computed } from 'vue'
import { Info, RotateCw, StepForward, Trash2 } from 'lucide-vue-next'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import type { DeploymentReplica } from '@/utils/deployments'

export type ReplicaActionKind = 'restart' | 'retry' | 'undeploy'

const props = defineProps<{
  replicas: DeploymentReplica[]
  /** What the menu acts on, in its items' test ids: a replica's id, or `selected`. */
  name: string
  busy: boolean
}>()
const emit = defineEmits<{ act: [kind: ReplicaActionKind] }>()

const BEING_REMOVED_REASON =
  'This replica was undeployed and its server is stopping it. It leaves this list when the stop is done.'

const removalReason = computed(() =>
  props.replicas.some((replica) => replica.removalRequestedAt !== null) ? BEING_REMOVED_REASON : null)

const retryReason = computed(() => {
  if (removalReason.value !== null) return removalReason.value
  if (props.replicas.every((replica) => replica.deployStage === 'FAILED')) return null
  return props.replicas.length === 1
    ? 'Retry is for a failed replica, and this one has not failed. Restart stops it and starts it again.'
    : 'Retry is for failed replicas, and not every selected one has failed. Select only failed ones, or use Restart.'
})

const items = computed(() => [
  { kind: 'restart' as const, label: 'Restart', icon: RotateCw, unavailableReason: removalReason.value },
  { kind: 'retry' as const, label: 'Retry', icon: StepForward, unavailableReason: retryReason.value },
  { kind: 'undeploy' as const, label: 'Undeploy', icon: Trash2, unavailableReason: removalReason.value },
])
</script>
