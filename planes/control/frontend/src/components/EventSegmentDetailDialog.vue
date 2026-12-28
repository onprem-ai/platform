<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="max-w-2xl">
      <DialogHeader>
        <DialogTitle>{{ title }}</DialogTitle>
        <DialogDescription>{{ description }}</DialogDescription>
      </DialogHeader>

      <div class="flex flex-col gap-2">
        <div v-if="events.length === 0" class="text-sm text-muted-foreground">No events</div>
        <div
          v-for="event in events"
          :key="event.event_id"
          class="flex flex-col gap-1 rounded-md border p-3 text-xs"
          :data-testid="`timeline-event-${event.event_id}`"
        >
          <div class="flex items-center gap-2">
            <span class="inline-block h-2 w-2 flex-shrink-0 rounded-full" :class="SEVERITY_DOT_CLASSES[event.severity]" />
            <span class="font-medium">{{ event.title }}</span>
            <span class="ml-auto font-mono text-muted-foreground">{{ formatOccurredAt(event.occurred_at) }}</span>
          </div>
          <div class="select-text whitespace-pre-wrap break-words text-muted-foreground">{{ event.message }}</div>
          <div class="flex flex-wrap items-center gap-1.5">
            <Badge
              v-if="event.inference_node_display_name !== null"
              variant="outline"
              title="Inference node"
            >
              {{ event.inference_node_display_name }}
            </Badge>
            <Badge v-if="event.gpu_uuid !== null" variant="outline" class="font-mono" title="GPU">
              {{ event.gpu_uuid }}
            </Badge>
          </div>
          <p
            v-if="event.error_report_id !== null || event.severity === 'critical'"
            :data-testid="`timeline-event-error-report-${event.event_id}`"
          >
            Error report:
            <RouterLink
              v-if="event.error_report_id !== null"
              :to="errorReportDetailPath(event.error_report_id)"
              class="font-mono underline underline-offset-2"
              :title="`Error report ${event.error_report_id}: open it, or send the id to support`"
            >{{ event.error_report_id }}</RouterLink>
            <span v-else class="font-mono" title="No error report was written for this event">N/A</span>
          </p>
          <div
            v-if="event.failed_replica !== null"
            class="grid grid-cols-[max-content_1fr] gap-x-3 gap-y-0.5 rounded border bg-muted/20 p-2"
            :data-testid="`timeline-event-failed-replica-${event.event_id}`"
          >
            <span class="text-muted-foreground">Deploy profile</span>
            <span class="select-text">
              <DeployProfileMention
                v-if="event.failed_replica.deploy_profile_path !== null"
                :model-catalog-id="event.failed_replica.model_catalog_id"
                :deploy-profile-path="event.failed_replica.deploy_profile_path"
                :model-catalog-revision-id="event.failed_replica.model_catalog_revision_id"
              />
              <span v-else title="No audit record names the deploy of this replica">N/A</span>
            </span>
            <span class="text-muted-foreground">Files as deployed</span>
            <span>
              <RouterLink
                v-if="event.failed_replica.deploy_profile_path !== null"
                :to="deployedProfileRoute(event.failed_replica.inference_service_replica_id)"
                class="underline underline-offset-2"
                title="Open the files this deploy ran, with what was edited"
              >Open</RouterLink>
              <span v-else title="No audit record names the deploy of this replica">N/A</span>
            </span>
          </div>
          <div
            v-if="event.audit !== null"
            class="grid grid-cols-[max-content_1fr] gap-x-3 gap-y-0.5 rounded border bg-muted/20 p-2"
            :data-testid="`timeline-event-audit-${event.event_id}`"
          >
            <span class="text-muted-foreground">User</span>
            <span class="select-text">{{ actorLabel(event.audit) }}</span>
            <span class="text-muted-foreground">Client IP</span>
            <span class="select-text font-mono">{{ event.audit.client_ip ?? 'N/A' }}</span>
            <span class="text-muted-foreground">Outcome</span>
            <span class="select-text">
              <span :class="OUTCOME_CLASSES[event.audit.outcome] ?? ''">{{ event.audit.outcome }}</span>
              <span v-if="event.audit.outcome_reason !== null" class="text-muted-foreground"> ({{ event.audit.outcome_reason }})</span>
            </span>
            <span class="text-muted-foreground">Deploy profile</span>
            <span class="select-text">
              <DeployProfileMention
                v-if="event.audit.deploy_profile_path !== null"
                :model-catalog-id="event.audit.model_catalog_id"
                :deploy-profile-path="event.audit.deploy_profile_path"
                :model-catalog-revision-id="event.audit.model_catalog_revision_id"
              />
              <span v-else class="font-mono">N/A</span>
            </span>
            <span class="text-muted-foreground">Files as deployed</span>
            <span :data-testid="`timeline-event-audit-files-${event.event_id}`">
              <RouterLink
                v-if="event.audit.deployed_profile_snapshot_digest !== null"
                :to="deployedProfileRoute(event.audit.deployed_profile_snapshot_digest)"
                class="underline underline-offset-2"
                title="Open the files this deploy ran, with what was edited"
              >Open</RouterLink>
              <span v-else title="This action deployed no files, or its record does not name them">N/A</span>
            </span>
            <span class="text-muted-foreground">Inference nodes and GPUs</span>
            <span class="select-text" :data-testid="`timeline-event-audit-replicas-${event.event_id}`">
              <span v-if="event.audit.replicas.length === 0">N/A</span>
              <span v-for="replica in event.audit.replicas" :key="replica.inference_service_replica_id" class="block">
                {{ replica.inference_node_display_name ?? replica.inference_node_id ?? 'N/A' }}<span class="font-mono text-muted-foreground">{{ replica.gpu_uuids.length > 0 ? `: ${replica.gpu_uuids.join(', ')}` : '' }}</span>
              </span>
            </span>
            <span class="text-muted-foreground">Audit record</span>
            <RouterLink
              :to="{ path: '/audit', query: { audit_log_id: event.audit.audit_log_id } }"
              class="font-mono underline underline-offset-2"
              title="Open this action's record in the audit log"
            >{{ event.audit.audit_log_id }}</RouterLink>
          </div>
          <p
            v-else
            class="text-muted-foreground"
            :data-testid="`timeline-event-audit-${event.event_id}`"
          >
            Audit record: <span class="font-mono" title="Only deploys, restarts, and undeploys are operator actions with an audit record">N/A</span>
          </p>
          <div v-if="event.gpu_uuid !== null" class="flex flex-col gap-1.5">
            <div>
              <Button
                size="sm"
                variant="outline"
                :disabled="gpuReadings[event.event_id]?.loading === true"
                @click="loadGpuReadings(event)"
              >
                Show GPU readings
              </Button>
            </div>
            <div
              v-if="gpuReadings[event.event_id]?.error"
              class="select-text break-words rounded border border-destructive/40 bg-destructive/10 p-2 text-destructive"
              :data-testid="`timeline-event-gpu-error-${event.event_id}`"
            >
              <div class="font-medium">Could not read the GPU's readings for this moment</div>
              <ApiFailureMessage
                v-if="gpuReadings[event.event_id]?.error"
                :failure="gpuReadings[event.event_id]!.error!"
                class="mt-0.5"
              />
            </div>
            <div
              v-if="gpuReadings[event.event_id]?.readings"
              class="grid grid-cols-2 gap-x-4 gap-y-0.5 font-mono"
              :data-testid="`timeline-event-gpu-readings-${event.event_id}`"
            >
              <template v-for="reading in gpuReadings[event.event_id]?.readings" :key="reading.label">
                <span class="text-muted-foreground">{{ reading.label }}</span>
                <span :class="verdictClass(reading.verdict)">{{ readingText(reading) }}</span>
              </template>
            </div>
          </div>
        </div>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import DeployProfileMention from '@/components/DeployProfileMention.vue'
import { reactive, watch } from 'vue'
import { RouterLink } from 'vue-router'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  fetchGpuSensors,
  type GpuSensorReading,
  type GpuSensorVerdict,
  type TimelineAuditDetails,
  type TimelineEvent,
  type TimelineSeverity,
} from '@/composables/useStatus'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'
import { deployedProfileRoute } from '@/router/deploy-profile-routes'
import { errorReportDetailPath } from '@/utils/errorReports'

interface GpuReadingsState {
  loading: boolean
  error: ApiFailure | null
  readings: GpuSensorReading[] | null
}

const props = defineProps<{
  open: boolean
  title: string
  description: string
  /** The segment's events, already chosen by the page with an equality filter. */
  events: TimelineEvent[]
}>()

const emit = defineEmits<{
  'update:open': [boolean]
}>()

const SEVERITY_DOT_CLASSES: Record<TimelineSeverity, string> = {
  critical: 'bg-red-500',
  warning: 'bg-amber-500',
  recovered: 'bg-emerald-500',
  action: 'bg-sky-500',
  info: 'bg-muted-foreground',
}

const OUTCOME_CLASSES: Record<string, string> = {
  succeeded: 'text-emerald-600',
  refused: 'text-amber-600',
  failed: 'text-red-600',
}

/** The audit trail's own words: the user's name, or the control plane acting alone. */
function actorLabel(audit: TimelineAuditDetails): string {
  if (audit.actor_username !== null) return audit.actor_username
  return audit.actor_kind === 'system' ? 'The control plane' : 'N/A'
}

const gpuReadings = reactive<Record<string, GpuReadingsState>>({})

// A new segment starts with no readings shown: each belongs to the event it was asked for.
watch(() => props.events, () => {
  for (const key of Object.keys(gpuReadings)) delete gpuReadings[key]
})

function readingText({ value, unit }: GpuSensorReading): string {
  if (value === null) return 'N/A'
  if (typeof value === 'boolean') return value ? 'yes' : 'no'
  const number = Number.isInteger(value) ? String(value) : value.toFixed(1)
  return unit === null ? number : `${number} ${unit}`
}

async function loadGpuReadings(event: TimelineEvent): Promise<void> {
  if (event.gpu_uuid === null || event.inference_node_id === null) {
    gpuReadings[event.event_id] = {
      loading: false,
      error: localFailure('This event names no inference node, so its GPU readings cannot be looked up.'),
      readings: null,
    }
    return
  }
  gpuReadings[event.event_id] = { loading: true, error: null, readings: null }
  try {
    const response = await fetchGpuSensors(event.inference_node_id, event.gpu_uuid, event.occurred_at)
    gpuReadings[event.event_id] = { loading: false, error: null, readings: response.readings }
  } catch (err: unknown) {
    gpuReadings[event.event_id] = { loading: false, error: apiFailureOf(err), readings: null }
  }
}

function verdictClass(verdict: GpuSensorVerdict | null): string {
  if (verdict === 'critical') return 'text-red-500'
  if (verdict === 'warning') return 'text-amber-500'
  if (verdict === 'normal') return 'text-emerald-600'
  return 'text-muted-foreground'
}

function formatOccurredAt(occurredAt: string): string {
  return new Date(occurredAt).toLocaleString()
}
</script>
