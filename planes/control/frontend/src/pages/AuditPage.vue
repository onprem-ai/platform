<template>
  <div class="space-y-4">
    <!-- The title, and what the log holds one click away behind its info icon. -->
    <div class="flex items-center gap-2">
      <ScrollText class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Audit log</h1>
      <InfoHint :text="AUDIT_LOG_INFO" data-testid="audit-log-info" />
    </div>

    <!-- Filters: one row of label and control pairs, styled like the Models page's
         filters (the `control` look of style.css). -->
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
      <div class="flex items-center gap-1.5">
        <label for="audit-filter-actor-kind" class="text-xs text-muted-foreground">Actor:</label>
        <select
          id="audit-filter-actor-kind"
          class="control h-8 cursor-pointer px-2 text-xs disabled:cursor-not-allowed disabled:opacity-50"
          :value="filters.actor_kind ?? ''"
          @change="setFilter('actor_kind', $event)"
        >
          <option value="">All</option>
          <option value="user">User</option>
          <option value="system">System</option>
        </select>
      </div>
      <!-- How the action reached the control plane: the four kinds the audit log
           records, in operator words. -->
      <div class="flex items-center gap-1.5">
        <label for="audit-filter-trigger-kind" class="text-xs text-muted-foreground">Through:</label>
        <select
          id="audit-filter-trigger-kind"
          class="control h-8 cursor-pointer px-2 text-xs disabled:cursor-not-allowed disabled:opacity-50"
          data-testid="audit-filter-trigger-kind"
          :value="filters.trigger_kind ?? ''"
          @change="setFilter('trigger_kind', $event)"
        >
          <option value="">All</option>
          <option
            v-for="triggerKind in TRIGGER_KINDS"
            :key="triggerKind.value"
            :value="triggerKind.value"
          >{{ triggerKind.label }}</option>
        </select>
      </div>
      <div class="flex items-center gap-1.5">
        <label for="audit-filter-action" class="text-xs text-muted-foreground">Action:</label>
        <select
          id="audit-filter-action"
          class="control h-8 cursor-pointer px-2 text-xs disabled:cursor-not-allowed disabled:opacity-50"
          data-testid="audit-filter-action"
          :value="filters.action ?? ''"
          :disabled="knownActions === null"
          :title="knownActions === null ? (actionsError ?? 'Loading the audit actions…') : undefined"
          @change="setFilter('action', $event)"
        >
          <option value="">All</option>
          <option v-for="action in knownActions ?? []" :key="action" :value="action">
            {{ action }}
          </option>
        </select>
      </div>
      <div class="flex items-center gap-1.5">
        <label for="audit-filter-outcome" class="text-xs text-muted-foreground">Outcome:</label>
        <select
          id="audit-filter-outcome"
          class="control h-8 cursor-pointer px-2 text-xs disabled:cursor-not-allowed disabled:opacity-50"
          :value="filters.outcome ?? ''"
          @change="setFilter('outcome', $event)"
        >
          <option value="">All</option>
          <option value="succeeded">Succeeded</option>
          <option value="refused">Refused</option>
          <option value="failed">Failed</option>
        </select>
      </div>
      <div class="flex items-center gap-1.5">
        <label for="audit-filter-node" class="text-xs text-muted-foreground">Inference node:</label>
        <select
          id="audit-filter-node"
          class="control h-8 cursor-pointer px-2 text-xs disabled:cursor-not-allowed disabled:opacity-50"
          :value="filters.inference_node_id ?? ''"
          @change="setFilter('inference_node_id', $event)"
        >
          <option value="">All</option>
          <option
            v-for="node in nodes"
            :key="node.inference_node_id"
            :value="node.inference_node_id"
          >
            {{ node.display_name }}
          </option>
        </select>
      </div>
      <div class="flex items-center gap-1.5">
        <span class="text-xs text-muted-foreground">Record:</span>
        <div class="control flex h-8 items-center gap-1 pl-2 pr-1 hover:bg-card dark:hover:bg-background/40">
          <span
            id="audit-filter-record"
            class="font-mono text-xs"
            :class="{ 'text-muted-foreground italic': filters.audit_log_id === undefined }"
            data-testid="audit-filter-record"
          >{{ filters.audit_log_id ?? 'All records' }}</span>
          <Button
            variant="ghost"
            size="sm"
            class="h-6 px-1.5 text-xs"
            :disabled="filters.audit_log_id === undefined"
            :title="filters.audit_log_id === undefined ? 'No single record is selected; links from the Status page select one' : 'Show every record again'"
            data-testid="audit-filter-record-clear"
            @click="clearRecordFilter"
          >
            Clear
          </Button>
        </div>
      </div>
      <Button variant="outline" size="sm" class="ml-auto gap-1.5 text-xs" :disabled="loading" @click="refresh">
        <RefreshCw class="h-3.5 w-3.5" :class="{ 'animate-spin': loading }" />
        Refresh
      </Button>
    </div>

    <!-- Error -->
    <ApiFailureMessage
      v-if="error"
      :failure="error"
      class="rounded-md border border-destructive/40 bg-destructive/10 p-3 text-xs text-destructive"
    />

    <!-- The table -->
    <div v-if="records.length > 0" class="surface overflow-x-auto">
      <table class="w-full text-sm">
        <thead class="text-xs text-muted-foreground">
          <tr>
            <th class="p-2 text-left font-medium">When</th>
            <th class="p-2 text-left font-medium">Actor</th>
            <th class="p-2 text-left font-medium">Action</th>
            <th class="p-2 text-left font-medium">Targets</th>
            <th class="p-2 text-left font-medium">Outcome</th>
            <th class="p-2 whitespace-nowrap text-left font-medium">Error report</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="record in records"
            :key="record.audit_log_id"
            class="border-t hover:bg-muted/30 cursor-pointer"
            :class="{ 'bg-muted/20': expandedId === record.audit_log_id }"
            @click="toggleDetail(record.audit_log_id)"
          >
            <td class="p-2 whitespace-nowrap text-xs text-muted-foreground">
              {{ formatTime(record.occurred_at) }}
            </td>
            <!-- Who acted, and how: a browser session shows the user alone; a control
                 plane API key adds ", with <key name>"; an agent's tool call through the
                 MCP endpoint adds ", through MCP" before it. -->
            <td class="p-2 text-xs" :data-testid="`audit-actor-${record.audit_log_id}`">
              <span v-if="record.actor_username" class="font-medium">{{ record.actor_username }}</span>
              <!-- The display label when the control plane itself acted
                   with no specific user: the label lives in the UI, never
                   in the stored data. -->
              <span v-else class="text-muted-foreground italic">system</span><span>{{ actorHow(record) }}</span>
            </td>
            <td class="p-2 whitespace-nowrap font-mono text-xs">{{ record.action }}</td>
            <td class="p-2 text-xs text-muted-foreground">
              <span v-if="record.targets.length > 0">
                {{ record.targets.map(t => t.kind).join(', ') }}
              </span>
              <span v-else class="italic">none</span>
            </td>
            <!-- The outcome inline; its reason, which can run long, one click away
                 behind the icon (DEVELOPMENT.md, UI: compact inline, depth in a dialog).
                 The icon is drawn only for a record with a reason: a conditional element
                 the human directing the UI asked for (2026-10-26). -->
            <td class="p-2 text-xs">
              <span class="inline-flex items-center gap-1.5 whitespace-nowrap">
                <span
                  :class="{
                    'text-emerald-600': record.outcome === 'succeeded',
                    'text-amber-600': record.outcome === 'refused',
                    'text-red-600': record.outcome === 'failed',
                  }"
                >
                  {{ record.outcome }}
                </span>
                <InfoHint
                  v-if="record.outcome_reason !== null"
                  tone="info"
                  :title="`${record.action}: ${record.outcome}`"
                  :text="record.outcome_reason"
                  :data-testid="`audit-outcome-reason-${record.audit_log_id}`"
                />
              </span>
            </td>
            <!-- Always drawn: the report the attempt wrote, or "-" with the control
                 plane's reason (DEVELOPMENT.md, UI). -->
            <td
              class="p-2 whitespace-nowrap text-xs"
              :data-testid="`audit-error-report-${record.audit_log_id}`"
            >
              <!-- Short form linking to the report, and a copy of the complete id:
                   the id is what an operator sends to support. -->
              <ShortUuid
                v-if="record.error_report_id"
                :uuid="record.error_report_id"
                :to="errorReportDetailPath(record.error_report_id)"
                :link-title="`Open error report ${record.error_report_id}`"
                @click.stop
              />
              <span
                v-else
                class="text-muted-foreground"
                :title="record.error_report_absent_reason ?? undefined"
              >
                -
              </span>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- Empty state -->
    <div
      v-else-if="!loading && !error"
      class="flex h-32 items-center justify-center rounded-md border border-dashed text-sm text-muted-foreground"
    >
      No audit records match the filters.
    </div>

    <!-- Row detail (expanded) -->
    <div
      v-if="expandedRecord"
      class="rounded-md border bg-muted/20 p-4 text-xs"
    >
      <div class="grid grid-cols-2 gap-4">
        <div>
          <h4 class="mb-2 font-semibold">Trigger</h4>
          <pre class="whitespace-pre-wrap rounded bg-background p-2 font-mono text-[11px]">{{ JSON.stringify(expandedRecord.trigger, null, 2) }}</pre>
        </div>
        <div>
          <h4 class="mb-2 font-semibold">Parameters</h4>
          <pre
            v-if="expandedRecord.parameters"
            class="whitespace-pre-wrap rounded bg-background p-2 font-mono text-[11px]"
          >{{ JSON.stringify(expandedRecord.parameters, null, 2) }}</pre>
          <p v-else class="text-muted-foreground italic">No parameters recorded.</p>
          <p class="mt-2" data-testid="audit-files-as-deployed">
            Files as deployed:
            <RouterLink
              v-if="deployedDigest !== null"
              :to="deployedProfileRoute(deployedDigest)"
              class="underline underline-offset-2"
              title="Open the files this deploy ran, with what was edited"
            >Open</RouterLink>
            <span v-else title="This action deployed no files, or its record does not name them">N/A</span>
          </p>
        </div>
        <div>
          <h4 class="mb-2 font-semibold">Targets</h4>
          <pre class="whitespace-pre-wrap rounded bg-background p-2 font-mono text-[11px]">{{ JSON.stringify(expandedRecord.targets, null, 2) }}</pre>
        </div>
      </div>
      <!-- The full record, exactly as the API returned it: the whole
           object in one place, so a reader can see every field's literal
           value -- including the actor fields -- without assembling them
           from the summary cells. -->
      <div class="mt-4">
        <h4 class="mb-2 font-semibold">Full record</h4>
        <JsonCodeView :value="expandedRecord" />
      </div>
    </div>

    <!-- Pagination -->
    <div v-if="nextCursor" class="flex justify-center">
      <Button variant="outline" size="sm" class="text-xs" :disabled="loading" @click="loadMore">
        Load more
      </Button>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import axios from 'axios'
import { ScrollText, RefreshCw } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import JsonCodeView from '@/components/JsonCodeView.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import InfoHint from '@/components/InfoHint.vue'
import { deployedProfileRoute } from '@/router/deploy-profile-routes'
import { errorReportDetailPath } from '@/utils/errorReports'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, formatApiErrorWithReport, type ApiFailure } from '@/utils/error'

/** What the audit log holds, behind the info icon beside the title. */
const AUDIT_LOG_INFO =
  'Every mutating command on the control plane: who, what, to which target, when, '
  + 'with what outcome. Read-only; history is never edited.'

defineOptions({ name: 'AuditPage' })

interface AuditTarget {
  kind: string
  id: string
}

interface AuditRecord {
  audit_log_id: string
  occurred_at: string
  actor_kind: string
  actor_user_id: string | null
  actor_username: string | null
  /** The control plane API key the action was taken with; `null` for a browser
   * session and for the control plane acting on its own. */
  actor_control_plane_api_key_id: string | null
  /** That key's name; `null` exactly when no key is named. */
  actor_control_plane_api_key_name: string | null
  client_ip: string | null
  action: string
  /** How the action reached the control plane: `api`, `mcp`, `grpc` or `internal`. */
  trigger_kind: string
  trigger: Record<string, string>
  inference_node_id: string | null
  /** The routing model a deploy, restart, or undeploy touched; `null` for other actions. */
  routing_model_id: string | null
  targets: AuditTarget[]
  parameters: Record<string, unknown> | null
  outcome: string
  outcome_reason: string | null
  /** The error report the attempt wrote; `null` when it wrote none. */
  error_report_id: string | null
  /** Why no report is linked, from the control plane; `null` when one is. */
  error_report_absent_reason: string | null
}

const records = ref<AuditRecord[]>([])
const loading = ref(false)
const error = ref<ApiFailure | null>(null)
const nextCursor = ref<string | null>(null)
const expandedId = ref<string | null>(null)
const nodes = ref<Array<{ inference_node_id: string; display_name: string }>>([])

const route = useRoute()
const router = useRouter()

/** A record named in the address (a link from the Status page's timeline). */
function auditLogIdFromRoute(): string | undefined {
  const value = route.query.audit_log_id
  return typeof value === 'string' && value !== '' ? value : undefined
}

/** The trigger kinds the audit log records, in operator words. `api` is every HTTP
 * request that did not come through the MCP endpoint, a browser session's and a
 * script's alike. */
const TRIGGER_KINDS = [
  { value: 'api', label: 'API or browser' },
  { value: 'mcp', label: 'MCP (an AI agent)' },
  { value: 'grpc', label: 'Inference node' },
  { value: 'internal', label: 'Control plane itself' },
] as const

/** How the actor acted, after their name: through the MCP endpoint, and with which
 * control plane API key. Empty for a browser session. */
function actorHow(record: AuditRecord): string {
  const through = record.trigger_kind === 'mcp' ? ', through MCP' : ''
  const withKey =
    record.actor_control_plane_api_key_name === null
      ? ''
      : `, with ${record.actor_control_plane_api_key_name}`
  return through + withKey
}

const filters = ref<{
  actor_kind?: string
  trigger_kind?: string
  action?: string
  outcome?: string
  inference_node_id?: string
  audit_log_id?: string
}>(auditLogIdFromRoute() === undefined ? {} : { audit_log_id: auditLogIdFromRoute() })

/** The action filter's choices, from the control plane's audit vocabulary; null
 * until they arrive, and while they could not be loaded. */
const knownActions = ref<string[] | null>(null)
const actionsError = ref<string | null>(null)

const expandedRecord = computed(() =>
  records.value.find(r => r.audit_log_id === expandedId.value) ?? null,
)

/** The kept files the expanded action deployed, by their digest. */
const deployedDigest = computed(() => {
  const digest = expandedRecord.value?.parameters?.deployed_profile_snapshot_digest
  return typeof digest === 'string' ? digest : null
})

let refreshTimer: ReturnType<typeof setInterval> | null = null

async function fetchRecords(cursor?: string) {
  loading.value = true
  error.value = null
  try {
    const response = await axios.post<{
      records: AuditRecord[]
      next_cursor: string | null
    }>('/api/v1/audit-log/list', {
      ...filters.value,
      limit: 100,
      include_details: true,
      ...(cursor ? { cursor } : {}),
    })
    if (cursor) {
      records.value = [...records.value, ...response.data.records]
    } else {
      records.value = response.data.records
    }
    // A record named by a link opens with its detail shown.
    if (filters.value.audit_log_id !== undefined && expandedId.value === null) {
      expandedId.value = records.value[0]?.audit_log_id ?? null
    }
    nextCursor.value = response.data.next_cursor
  } catch (err: unknown) {
    error.value = apiFailureOf(err, 'Could not load the audit log')
  } finally {
    loading.value = false
  }
}

async function fetchActions() {
  try {
    const response = await axios.get<{ actions: string[] }>('/api/v1/audit-log/list-actions')
    knownActions.value = response.data.actions
    actionsError.value = null
  } catch (err: unknown) {
    actionsError.value = formatApiErrorWithReport(err, 'The audit actions could not be loaded')
  }
}

async function fetchNodes() {
  try {
    const response = await axios.get<{
      inference_nodes: Array<{ inference_node_id: string; display_name: string }>
    }>('/api/v1/inference-nodes/list')
    nodes.value = response.data.inference_nodes
  } catch {
    // The node filter stays empty; the page still works.
  }
}

function refresh() {
  void fetchRecords()
}

function loadMore() {
  if (nextCursor.value) {
    void fetchRecords(nextCursor.value)
  }
}

function setFilter(key: string, event: Event) {
  const value = (event.target as HTMLSelectElement).value
  if (value === '') {
    delete (filters.value as Record<string, string | undefined>)[key]
  } else {
    ;(filters.value as Record<string, string | undefined>)[key] = value
  }
  void fetchRecords()
}

function clearRecordFilter() {
  delete filters.value.audit_log_id
  void router.replace({ query: { ...route.query, audit_log_id: undefined } })
  void fetchRecords()
}

function toggleDetail(auditLogId: string) {
  expandedId.value = expandedId.value === auditLogId ? null : auditLogId
}

function formatTime(iso: string) {
  const date = new Date(iso)
  return date.toLocaleString(undefined, {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

onMounted(() => {
  void fetchRecords()
  void fetchActions()
  void fetchNodes()
  refreshTimer = setInterval(() => void fetchRecords(), 30_000)
})

onUnmounted(() => {
  if (refreshTimer) clearInterval(refreshTimer)
})
</script>
