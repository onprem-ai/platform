<template>
  <div class="flex flex-col gap-4">
    <!-- The title; what the list holds and when the control plane last sent it, one
         click away behind the info icon. -->
    <header class="flex items-center gap-2">
      <Bug class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Error reports</h1>
      <InfoHint :text="headerInfo" data-testid="error-reports-updated" />
    </header>

    <!-- Filters: one row of label and control pairs, styled like the Models page's
         filters (the `control` look of style.css). -->
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
      <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
        Where:
        <select
          v-model="planeFilter"
          data-testid="filter-plane"
          class="control h-8 cursor-pointer px-2 text-xs text-foreground"
        >
          <option value="">Everywhere</option>
          <option :value="CONTROL_PLANE_PLANE">Control plane</option>
          <option :value="INFERENCE_NODE_PLANE">Inference nodes</option>
          <option :value="API_GATEWAY_PLANE">API gateway</option>
          <option :value="FRONTEND_PLANE">Browser</option>
          <option :value="CLI_CTL_PLANE">onprem-ai-cli-ctl</option>
        </select>
      </label>

      <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
        Inference node:
        <select
          v-model="inferenceNodeFilter"
          data-testid="filter-inference-node"
          class="control h-8 cursor-pointer px-2 text-xs text-foreground"
        >
          <option value="">All inference nodes</option>
          <option v-for="node in inferenceNodeOptions" :key="node.id" :value="node.id">
            {{ node.name }}
          </option>
        </select>
      </label>

      <label class="flex items-center gap-1.5 text-xs text-muted-foreground">
        Area:
        <select
          v-model="domainFilter"
          data-testid="filter-domain"
          class="control h-8 cursor-pointer px-2 text-xs text-foreground"
        >
          <option value="">All areas</option>
          <option v-for="domain in domainOptions" :key="domain" :value="domain">{{ domain }}</option>
        </select>
      </label>

      <label class="flex h-8 cursor-pointer items-center gap-2 text-xs">
        <input v-model="crashesOnly" type="checkbox" data-testid="filter-crashes-only" />
        Crashes only
      </label>

      <!-- The finer filters, one step away (DEVELOPMENT.md, UI): the button carries how
           many are set, and the page address carries their values. The control plane
           applies them. -->
      <Popover>
        <PopoverTrigger as-child>
          <Button variant="outline" size="sm" class="gap-1.5 text-xs" data-testid="more-filters">
            <SlidersHorizontal class="h-4 w-4" />
            More filters
            <span
              data-testid="more-filters-count"
              class="rounded px-1.5 py-0.5 text-xs"
              :class="PILL_NEUTRAL"
            >{{ moreFiltersCount }}</span>
          </Button>
        </PopoverTrigger>
        <PopoverContent align="start" class="w-96 space-y-3">
          <label class="flex flex-col gap-1 text-xs text-muted-foreground">
            Error code
            <input
              v-model.lazy.trim="errorCodeFilter"
              type="text"
              list="error-report-codes"
              placeholder="Any error code, e.g. gpu-vram-drain-timeout"
              data-testid="filter-error-code"
              class="h-9 rounded-md border border-input bg-background px-2 font-mono text-sm text-foreground"
            />
            <datalist id="error-report-codes">
              <option v-for="code in errorCodeSuggestions" :key="code" :value="code" />
            </datalist>
          </label>

          <label class="flex flex-col gap-1 text-xs text-muted-foreground">
            <span class="flex items-center gap-1">
              Inference service
              <span
                v-if="inferenceServiceOptions.length === 0"
                data-testid="filter-inference-service-unavailable"
                class="inline-flex cursor-help"
                :title="inventoryUnavailableReason('inference service')"
                :aria-label="inventoryUnavailableReason('inference service')"
              ><Info class="h-3.5 w-3.5" /></span>
            </span>
            <select
              v-model="inferenceServiceFilter"
              data-testid="filter-inference-service"
              :disabled="inferenceServiceOptions.length === 0"
              class="h-9 rounded-md border border-input bg-background px-2 text-sm text-foreground"
            >
              <option value="">All inference services</option>
              <option v-for="option in inferenceServiceOptions" :key="option.id" :value="option.id">
                {{ option.name }}
              </option>
            </select>
          </label>

          <label class="flex flex-col gap-1 text-xs text-muted-foreground">
            <span class="flex items-center gap-1">
              Inference service replica
              <span
                v-if="inferenceServiceReplicaOptions.length === 0"
                data-testid="filter-inference-service-replica-unavailable"
                class="inline-flex cursor-help"
                :title="inventoryUnavailableReason('inference service replica')"
                :aria-label="inventoryUnavailableReason('inference service replica')"
              ><Info class="h-3.5 w-3.5" /></span>
            </span>
            <select
              v-model="inferenceServiceReplicaFilter"
              data-testid="filter-inference-service-replica"
              :disabled="inferenceServiceReplicaOptions.length === 0"
              class="h-9 rounded-md border border-input bg-background px-2 text-sm text-foreground"
            >
              <option value="">All replicas</option>
              <option
                v-for="option in inferenceServiceReplicaOptions"
                :key="option.id"
                :value="option.id"
              >{{ option.name }}</option>
            </select>
          </label>

          <label class="flex flex-col gap-1 text-xs text-muted-foreground">
            Occurred after
            <input
              :value="occurredAfterInputValue"
              type="datetime-local"
              step="1"
              data-testid="filter-occurred-after"
              class="h-9 rounded-md border border-input bg-background px-2 text-sm text-foreground"
              @change="setOccurredAfter(($event.target as HTMLInputElement).value)"
            />
          </label>

          <Button
            variant="outline"
            size="sm"
            data-testid="more-filters-clear"
            :disabled="moreFiltersCount === 0"
            :title="moreFiltersCount === 0 ? 'None of these filters is set.' : undefined"
            @click="clearMoreFilters"
          >Clear these filters</Button>
        </PopoverContent>
      </Popover>
    </div>

    <!-- The control plane's refusal of the filtered list: complete and selectable. -->
    <ApiFailureMessage
      v-if="filteredListErrorMessage !== null"
      :failure="filteredListErrorMessage"
      data-testid="filtered-list-error"
      class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
    />

    <p
      v-if="rows === null"
      data-testid="error-reports-loading"
      class="text-sm text-muted-foreground"
    >Loading error reports...</p>

    <p
      v-else-if="visibleRows.length === 0"
      data-testid="error-reports-empty"
      class="text-sm text-muted-foreground"
    >{{ filtersActive
      ? 'No error reports match these filters.'
      : 'No error reports. Nothing has failed unexpectedly.' }}</p>

    <!-- A table on the page by itself: the card look (style.css `.surface`). -->
    <div v-else class="surface overflow-x-auto">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>When</TableHead>
            <TableHead>Where</TableHead>
            <TableHead>Area</TableHead>
            <TableHead>Operation</TableHead>
            <TableHead>Error</TableHead>
            <TableHead class="whitespace-nowrap">Error Package</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <template v-for="group in visibleGroups" :key="group.key">
            <!-- A run of consecutive rows the operator cannot tell apart collapses into
                 this one row: the newest report, wearing the count of everything behind
                 it, with the older rows one chevron away. -->
            <TableRow
              v-if="group.collapsed"
              :data-testid="`error-report-group-${group.newest.error_report_id}`"
            >
              <TableCell class="whitespace-nowrap">
                <button
                  type="button"
                  :data-testid="`error-report-group-toggle-${group.newest.error_report_id}`"
                  :aria-expanded="groupIsExpanded(group.key)"
                  :title="groupIsExpanded(group.key)
                    ? 'Hide the older error reports behind this row'
                    : `Show the ${group.hidden.length} older error report${group.hidden.length === 1 ? '' : 's'} behind this row`"
                  class="mr-1 inline-flex h-5 w-5 items-center justify-center rounded align-middle text-muted-foreground transition-colors hover:text-foreground"
                  @click="toggleGroup(group.key)"
                >
                  <ChevronDown v-if="groupIsExpanded(group.key)" class="h-4 w-4" />
                  <ChevronRight v-else class="h-4 w-4" />
                </button>
                <router-link
                  :to="errorReportDetailPath(group.newest.error_report_id)"
                  class="underline underline-offset-2 hover:text-foreground"
                  :title="group.newest.occurred_at"
                >{{ occurredAgo(group.newest) }}</router-link>
              </TableCell>
              <TableCell class="whitespace-nowrap">
                {{ planeLabel(group.newest.plane) }}
                <span v-if="group.newest.inference_node_id !== null" class="text-muted-foreground">
                  &middot; {{ inferenceNodeName(group.newest.inference_node_id) }}
                </span>
              </TableCell>
              <TableCell>{{ group.newest.domain }}</TableCell>
              <TableCell class="font-mono text-xs">{{ group.newest.operation }}</TableCell>
              <TableCell>
                <div class="flex items-center gap-2">
                  <span class="font-mono text-xs">{{ group.newest.error.code }}</span>
                  <!-- The message, which can run long, one click away (DEVELOPMENT.md, UI:
                       compact inline, depth in a dialog); the detail page shows it whole. -->
                  <InfoHint
                    tone="info"
                    :title="`${group.newest.error.code}: ${group.newest.operation}`"
                    :text="group.newest.error.message"
                    :data-testid="`error-report-message-${group.newest.error_report_id}`"
                  />
                  <span
                    :data-testid="`error-report-group-occurrences-${group.newest.error_report_id}`"
                    :title="`${group.occurrences} failures in ${group.reportCount} error reports, last at ${group.newest.last_occurred_at}`"
                    class="rounded px-1.5 py-0.5 text-xs"
                    :class="PILL_NEUTRAL"
                  >&times;{{ group.occurrences }}</span>
                </div>
              </TableCell>
              <TableCell class="whitespace-nowrap">
                <span
                  class="rounded px-2 py-0.5 text-xs"
                  :class="describePackageState(group.newest.package_state).pillClass"
                  :title="group.newest.package_state_reason ?? undefined"
                >{{ describePackageState(group.newest.package_state).label }}</span>
                <a
                  v-if="hasDownloadablePackage(group.newest)"
                  :data-testid="`error-report-download-${group.newest.error_report_id}`"
                  :href="errorReportPackageDownloadUrl(group.newest.error_report_id)"
                  :download="errorReportPackageDownloadFilename(group.newest.error_report_id)"
                  :title="`Download error report package ${group.newest.error_report_id}`"
                  :aria-label="`Download error report package ${group.newest.error_report_id}`"
                  class="ml-1 inline-flex h-5 w-5 items-center justify-center rounded align-middle text-muted-foreground transition-colors hover:text-foreground"
                >
                  <Download class="h-3.5 w-3.5" />
                </a>
              </TableCell>
            </TableRow>
            <TableRow
              v-for="row in groupRows(group)"
              :key="row.error_report_id"
              :data-testid="`error-report-row-${row.error_report_id}`"
            >
              <TableCell class="whitespace-nowrap">
                <!-- Every row wears an icon in the chevron's slot, so the times line up
                     whether a row collapses others or not; the older rows of an opened
                     run sit one step further in, under the row that holds them. -->
                <span
                  :data-testid="`error-report-icon-${row.error_report_id}`"
                  class="mr-1 inline-flex h-5 w-5 items-center justify-center align-middle text-muted-foreground"
                  :class="{ 'ml-6': group.collapsed }"
                >
                  <FileText class="h-4 w-4" />
                </span>
                <router-link
                  :to="errorReportDetailPath(row.error_report_id)"
                  class="underline underline-offset-2 hover:text-foreground"
                  :title="row.occurred_at"
                >{{ occurredAgo(row) }}</router-link>
              </TableCell>
              <TableCell class="whitespace-nowrap">
                {{ planeLabel(row.plane) }}
                <span v-if="row.inference_node_id !== null" class="text-muted-foreground">
                  &middot; {{ inferenceNodeName(row.inference_node_id) }}
                </span>
              </TableCell>
              <TableCell>{{ row.domain }}</TableCell>
              <TableCell class="font-mono text-xs">{{ row.operation }}</TableCell>
              <TableCell>
                <div class="flex items-center gap-2">
                  <span class="font-mono text-xs">{{ row.error.code }}</span>
                  <!-- The message, which can run long, one click away (DEVELOPMENT.md, UI:
                       compact inline, depth in a dialog); the detail page shows it whole. -->
                  <InfoHint
                    tone="info"
                    :title="`${row.error.code}: ${row.operation}`"
                    :text="row.error.message"
                    :data-testid="`error-report-message-${row.error_report_id}`"
                  />
                  <span
                    v-if="row.occurrence_count > 1"
                    :data-testid="`error-report-occurrences-${row.error_report_id}`"
                    :title="`Last at ${row.last_occurred_at}`"
                    class="rounded px-1.5 py-0.5 text-xs"
                    :class="PILL_NEUTRAL"
                  >&times;{{ row.occurrence_count }}</span>
                </div>
              </TableCell>
              <TableCell class="whitespace-nowrap">
                <!-- The complete reason a package is partial or gone, in the control
                     plane's own words, on hover; the detail page shows it in full. -->
                <span
                  class="rounded px-2 py-0.5 text-xs"
                  :class="describePackageState(row.package_state).pillClass"
                  :title="row.package_state_reason ?? undefined"
                >{{ describePackageState(row.package_state).label }}</span>
                <a
                  v-if="hasDownloadablePackage(row)"
                  :data-testid="`error-report-download-${row.error_report_id}`"
                  :href="errorReportPackageDownloadUrl(row.error_report_id)"
                  :download="errorReportPackageDownloadFilename(row.error_report_id)"
                  :title="`Download error report package ${row.error_report_id}`"
                  :aria-label="`Download error report package ${row.error_report_id}`"
                  class="ml-1 inline-flex h-5 w-5 items-center justify-center rounded align-middle text-muted-foreground transition-colors hover:text-foreground"
                >
                  <Download class="h-3.5 w-3.5" />
                </a>
              </TableCell>
            </TableRow>
          </template>
        </TableBody>
      </Table>
    </div>

    <!-- The control plane's refusal of the last "Show older", kept until it is pressed
         again: complete, selectable, and never replaced by a status code. -->
    <ApiFailureMessage
      v-if="showOlderErrorMessage !== null"
      :failure="showOlderErrorMessage"
      data-testid="show-older-error"
      class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
    />

    <div v-if="rows !== null" class="flex justify-center">
      <Button
        variant="outline"
        size="sm"
        data-testid="show-older"
        :disabled="loadingOlder || noOlderReports"
        @click="showOlder"
      >
        <Loader2 v-if="loadingOlder" class="h-4 w-4 animate-spin" />
        {{ noOlderReports ? 'No older error reports' : 'Show older' }}
      </Button>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * `/error-reports`: every unexpected failure on either plane.
 *
 * The rows come from the `error_report_inventory` channel, which pushes the newest 200
 * every two seconds; the page never polls. "Show older" is the one place that calls
 * `list`, with `occurred_before` set to the oldest row it already shows and the filters
 * in force, and appends what comes back. The channel's copy of a row always wins over a
 * paged copy, so a report that repeats while the operator is paging updates in place.
 *
 * The toolbar filters (Where, Inference node, Area, Crashes only) narrow the live rows
 * in the browser, because the channel already holds the newest 200; they travel to the
 * control plane when paging past them. The finer filters of "More filters" (error code,
 * inference service, replica, occurred after) are the control plane's: while one is
 * set, the rows are the control plane's `list` answer for every filter in force,
 * fetched again when a filter changes and when the channel shows a new or repeated
 * report, and "Show older" pages that answer.
 *
 * Every filter set is in the page address under the `list` command's own names
 * (`/error-reports?inference_service_replica_id=...`), so a link -- the replica
 * actions menu's "Error reports" -- opens the page already filtered.
 *
 * Consecutive rows that agree on Where, Area, Operation and the error code -- the four
 * columns an operator scans -- collapse into one row: the newest report wearing the
 * total failure count, with the older rows one chevron away. Only neighbours collapse;
 * the same failure with a different row between two of its occurrences stays apart.
 */
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter, type LocationQuery } from 'vue-router'
import { formatDistanceToNow } from 'date-fns'
import { Bug, ChevronDown, ChevronRight, Download, FileText, Info, Loader2, SlidersHorizontal } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import {
  Table, TableBody, TableCell, TableHead, TableHeader, TableRow,
} from '@/components/ui/table'
import { useLiveStream, type ErrorReportView } from '@/stores/liveStats'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { inferenceNodeDisplayName } from '@/utils/inferenceNodeStatus'
import {
  MAX_ERROR_REPORT_PAGE_SIZE,
  type ListErrorReportsCommand,
  errorReportPackageDownloadFilename,
  errorReportPackageDownloadUrl,
  listErrorReports,
} from '@/utils/errorReportCommands'
import {
  API_GATEWAY_PLANE,
  CLI_CTL_PLANE,
  CONTROL_PLANE_PLANE,
  FRONTEND_PLANE,
  INFERENCE_NODE_PLANE,
  describePackageState,
  errorReportDetailPath,
  groupConsecutiveErrorReports,
  errorReportGroupOccurrenceCount,
  hasDownloadablePackage,
  isCrash,
  planeLabel,
} from '@/utils/errorReports'
import { PILL_NEUTRAL } from '@/utils/statusPill'

const liveStats = useLiveStream('error_report_inventory')
// The node inventory is what turns an inference node id into the name the operator
// gave the machine; the error report rows carry only the id.
useLiveStream('inference_node_inventory')
// The inference services and replicas the finer filters choose among.
useLiveStream('inference_service_inventory')

const route = useRoute()
const router = useRouter()

const planeFilter = ref('')
const inferenceNodeFilter = ref('')
const domainFilter = ref('')
const crashesOnly = ref(false)
const errorCodeFilter = ref('')
const inferenceServiceFilter = ref('')
const inferenceServiceReplicaFilter = ref('')
/** ISO 8601, as the page address and the control plane carry it; '' for none. */
const occurredAfterFilter = ref('')

/** The page address's names for the filters: the `list` command's own. */
const QUERY_FILTERS = {
  plane: planeFilter,
  inference_node_id: inferenceNodeFilter,
  domain: domainFilter,
  error_code: errorCodeFilter,
  inference_service_id: inferenceServiceFilter,
  inference_service_replica_id: inferenceServiceReplicaFilter,
  occurred_after: occurredAfterFilter,
} as const

function queryText(query: LocationQuery, name: string): string {
  const value = query[name]
  const first = Array.isArray(value) ? value[0] : value
  return typeof first === 'string' ? first : ''
}

function readFiltersFromQuery(query: LocationQuery): void {
  for (const [name, filter] of Object.entries(QUERY_FILTERS)) {
    filter.value = queryText(query, name)
  }
  crashesOnly.value = queryText(query, 'crashes_only') === 'true'
}

readFiltersFromQuery(route.query)
// A link followed while the page is open (another replica's "Error reports").
watch(() => route.query, (query) => readFiltersFromQuery(query))

const filterQuery = computed<Record<string, string>>(() => {
  const query: Record<string, string> = {}
  for (const [name, filter] of Object.entries(QUERY_FILTERS)) {
    if (filter.value !== '') query[name] = filter.value
  }
  if (crashesOnly.value) query.crashes_only = 'true'
  return query
})

/** One string per set of filters: a watch on it fires only when a filter changed. */
const filterKey = computed(() => JSON.stringify(filterQuery.value))

watch(filterKey, () => {
  const query = filterQuery.value
  const current = Object.fromEntries(
    Object.keys({ ...route.query, ...query }).map((name) => [name, queryText(route.query, name)]),
  )
  const unchanged = Object.keys(current).every((name) => current[name] === (query[name] ?? ''))
  if (!unchanged) void router.replace({ query })
})

const moreFiltersCount = computed(() =>
  [errorCodeFilter, inferenceServiceFilter, inferenceServiceReplicaFilter, occurredAfterFilter]
    .filter((filter) => filter.value !== '').length,
)
/** While a finer filter is set, the rows are the control plane's filtered answer. */
const filteredByControlPlane = computed(() => moreFiltersCount.value > 0)

function clearMoreFilters(): void {
  errorCodeFilter.value = ''
  inferenceServiceFilter.value = ''
  inferenceServiceReplicaFilter.value = ''
  occurredAfterFilter.value = ''
}

/** Every filter in force, under the `list` command's names. */
function listFilters(): ListErrorReportsCommand {
  return {
    ...(planeFilter.value === '' ? {} : { plane: planeFilter.value }),
    ...(inferenceNodeFilter.value === ''
      ? {}
      : { inference_node_id: inferenceNodeFilter.value }),
    ...(domainFilter.value === '' ? {} : { domain: domainFilter.value }),
    ...(errorCodeFilter.value === '' ? {} : { error_code: errorCodeFilter.value }),
    ...(inferenceServiceFilter.value === ''
      ? {}
      : { inference_service_id: inferenceServiceFilter.value }),
    ...(inferenceServiceReplicaFilter.value === ''
      ? {}
      : { inference_service_replica_id: inferenceServiceReplicaFilter.value }),
    ...(crashesOnly.value ? { crashes_only: true } : {}),
    ...(occurredAfterFilter.value === '' ? {} : { occurred_after: occurredAfterFilter.value }),
  }
}

const olderRows = ref<ErrorReportView[]>([])
const loadingOlder = ref(false)
const noOlderReports = ref(false)
const showOlderErrorMessage = ref<ApiFailure | null>(null)

/** The control plane's newest page for the finer filters; null until it answered. */
const filteredRows = ref<ErrorReportView[] | null>(null)
const filteredListErrorMessage = ref<ApiFailure | null>(null)
let filteredListRequest = 0

async function loadFilteredRows(): Promise<void> {
  if (!filteredByControlPlane.value) {
    filteredRows.value = null
    filteredListErrorMessage.value = null
    return
  }
  const request = ++filteredListRequest
  try {
    const answer = await listErrorReports({ ...listFilters(), page_size: MAX_ERROR_REPORT_PAGE_SIZE })
    if (request !== filteredListRequest) return
    filteredRows.value = answer
    filteredListErrorMessage.value = null
  } catch (error: unknown) {
    if (request !== filteredListRequest) return
    filteredRows.value = []
    filteredListErrorMessage.value = apiFailureOf(
      error,
      'The control plane did not return the filtered error reports',
    )
  }
}

// A different filter changes what "older" means, so a page fetched under the old one
// no longer belongs on screen: without this, "No older error reports" from before the
// change would keep the button disabled under a filter that has never been paged.
watch(filterKey, () => {
  olderRows.value = []
  noOlderReports.value = false
  showOlderErrorMessage.value = null
  filteredRows.value = null
  void loadFilteredRows()
}, { immediate: true })

// The channel shows every new report and every repeat (a later last_occurred_at): when
// it does, the control plane's filtered answer may have changed too.
const liveChangeSignature = computed(() =>
  (liveStats.errorReportInventory?.error_reports ?? [])
    .map((row) => `${row.error_report_id}@${row.last_occurred_at}`)
    .join(','),
)
watch(liveChangeSignature, () => {
  if (filteredByControlPlane.value) void loadFilteredRows()
})

const rows = computed<ErrorReportView[] | null>(() => {
  const first = filteredByControlPlane.value
    ? filteredRows.value
    : liveStats.errorReportInventory?.error_reports ?? null
  if (first === null && olderRows.value.length === 0) return null
  const byId = new Map<string, ErrorReportView>()
  for (const row of [...(first ?? []), ...olderRows.value]) {
    // The first page (the channel, or the control plane's filtered answer) is the
    // newest copy, and it comes first, so a paged duplicate loses.
    if (!byId.has(row.error_report_id)) byId.set(row.error_report_id, row)
  }
  return [...byId.values()].sort((left, right) =>
    right.occurred_at.localeCompare(left.occurred_at),
  )
})

const filtersActive = computed(() => Object.keys(filterQuery.value).length > 0)

// The control plane already applied every filter to its own answer.
const visibleRows = computed(() => filteredByControlPlane.value
  ? rows.value ?? []
  : (rows.value ?? []).filter((row) =>
    (planeFilter.value === '' || row.plane === planeFilter.value)
    && (inferenceNodeFilter.value === '' || row.inference_node_id === inferenceNodeFilter.value)
    && (domainFilter.value === '' || row.domain === domainFilter.value)
    && (!crashesOnly.value || isCrash(row)),
  ))

/** One run of consecutive rows the operator cannot tell apart, ready to render. */
interface VisibleErrorReportGroup {
  /** The grouping key; also the identity an expansion is remembered by. */
  key: string
  /** True when the run has more than one report, so it gets a summary row. */
  collapsed: boolean
  /** The report the collapsed row shows: the newest of the run. */
  newest: ErrorReportView
  /** The older reports hidden behind the collapsed row. */
  hidden: ErrorReportView[]
  /** How many reports are in the run, for the badge's tooltip. */
  reportCount: number
  /** How many failures stand behind the row, coalesced repeats included. */
  occurrences: number
}

const visibleGroups = computed<VisibleErrorReportGroup[]>(() =>
  groupConsecutiveErrorReports(visibleRows.value).map((group) => ({
    key: group.key,
    collapsed: group.reports.length > 1,
    newest: group.reports[0],
    hidden: group.reports.slice(1),
    reportCount: group.reports.length,
    occurrences: errorReportGroupOccurrenceCount(group),
  })),
)

// Which collapsed rows the operator has opened. Keyed by the group key, not a report
// id, so a group stays expanded while the channel keeps pushing newer rows into it.
const expandedGroupKeys = ref(new Set<string>())

function groupIsExpanded(key: string): boolean {
  return expandedGroupKeys.value.has(key)
}

function toggleGroup(key: string): void {
  const next = new Set(expandedGroupKeys.value)
  if (next.has(key)) {
    next.delete(key)
  } else {
    next.add(key)
  }
  expandedGroupKeys.value = next
}

/** The plain rows a group renders below its summary: a single report renders as
 * itself, and a collapsed run renders its older members only while expanded (the
 * newest is already on screen as the summary row).
 */
function groupRows(group: VisibleErrorReportGroup): ErrorReportView[] {
  if (!group.collapsed) return [group.newest]
  return groupIsExpanded(group.key) ? group.hidden : []
}

const domainOptions = computed(() =>
  [...new Set((rows.value ?? []).map((row) => row.domain))].sort((left, right) => left.localeCompare(right)),
)

const generatedAt = computed(() => liveStats.errorReportInventory?.generated_at ?? null)

const generatedAgo = computed(() => {
  const at = generatedAt.value
  if (at === null) return ''
  const parsed = new Date(at)
  return Number.isNaN(parsed.getTime()) ? at : formatDistanceToNow(parsed, { addSuffix: true })
})

/** What the info icon beside the title says: what the list holds, and when the control
 * plane last sent it (with the exact moment), once it has. */
const headerInfo = computed(() => {
  const what = 'Every unexpected failure on the control plane and on the inference nodes, newest first.'
  const at = generatedAt.value
  return at === null ? what : `${what} Updated ${generatedAgo.value} (${at}).`
})

const inferenceNodeOptions = computed(() => {
  const options = new Map<string, string>()
  for (const entry of Object.values(
    liveStats.inferenceNodeInventory?.inference_nodes_by_id ?? {},
  )) {
    options.set(entry.inference_node_id, inferenceNodeDisplayName(entry.overview))
  }
  // An inference node the control plane no longer knows still has error reports. Its id
  // is the only name left, so it becomes its own option rather than an unreachable row.
  for (const row of rows.value ?? []) {
    if (row.inference_node_id !== null && !options.has(row.inference_node_id)) {
      options.set(row.inference_node_id, row.inference_node_id)
    }
  }
  return [...options].map(([id, name]) => ({ id, name }))
})

interface FilterOption {
  id: string
  name: string
}

/** Options in the operator's names, plus the chosen id and the ids the rows name that
 * the inventory no longer carries: a removed replica still has error reports, and a
 * link may name it, so its id becomes its own option rather than an unreachable one. */
function withUnknownIds(
  known: Map<string, string>,
  involvedObjectKey: string,
  chosen: string,
): FilterOption[] {
  const options = new Map(known)
  for (const row of rows.value ?? []) {
    const id = row.involved_object_ids[involvedObjectKey]
    if (id !== undefined && !options.has(id)) options.set(id, id)
  }
  if (chosen !== '' && !options.has(chosen)) options.set(chosen, chosen)
  return [...options]
    .map(([id, name]) => ({ id, name }))
    .sort((left, right) => left.name.localeCompare(right.name))
}

const inventoryReplicas = computed(() =>
  Object.values(liveStats.inferenceServiceInventory?.inference_nodes_by_id ?? {}).flatMap((node) =>
    Object.values(node.inference_service_replicas_by_id).map((replica) => ({
      replica,
      nodeName: node.display_name,
    })),
  ),
)

const inferenceServiceOptions = computed<FilterOption[]>(() => {
  const known = new Map<string, string>()
  for (const { replica } of inventoryReplicas.value) {
    known.set(
      replica.inference_service_id,
      `${replica.routing_model_id ?? replica.deploy_profile_path} (${replica.inference_service_id.slice(0, 8)})`,
    )
  }
  return withUnknownIds(known, 'inference_service_id', inferenceServiceFilter.value)
})

const inferenceServiceReplicaOptions = computed<FilterOption[]>(() => {
  const known = new Map<string, string>()
  for (const { replica, nodeName } of inventoryReplicas.value) {
    known.set(
      replica.inference_service_replica_id,
      `${replica.routing_model_id ?? replica.deploy_profile_path} on ${nodeName} (${replica.inference_service_replica_id.slice(0, 8)})`,
    )
  }
  return withUnknownIds(known, 'inference_service_replica_id', inferenceServiceReplicaFilter.value)
})

function inventoryUnavailableReason(thing: string): string {
  return liveStats.inferenceServiceInventory === null
    ? `The list of ${thing}s is still loading.`
    : `No ${thing} is deployed and no error report names one. Deploy a model on the Deploy page.`
}

/** Suggestions only: the codes of the reports on screen. The field takes any code,
 * because a filter built from incidental data would drop every code not in them. */
const errorCodeSuggestions = computed(() =>
  [...new Set((rows.value ?? []).map((row) => row.error.code))].sort((left, right) => left.localeCompare(right)),
)

/** The `datetime-local` input's own format, in the browser's time zone. */
const occurredAfterInputValue = computed(() => {
  if (occurredAfterFilter.value === '') return ''
  const parsed = new Date(occurredAfterFilter.value)
  if (Number.isNaN(parsed.getTime())) return ''
  const local = new Date(parsed.getTime() - parsed.getTimezoneOffset() * 60_000)
  return local.toISOString().slice(0, 19)
})

function setOccurredAfter(localValue: string): void {
  if (localValue === '') {
    occurredAfterFilter.value = ''
    return
  }
  const parsed = new Date(localValue)
  occurredAfterFilter.value = Number.isNaN(parsed.getTime()) ? '' : parsed.toISOString()
}

/** The operator's name for a node, or the id when the control plane has not reported
 * that node -- never a blank cell.
 */
function inferenceNodeName(inferenceNodeId: string): string {
  const entry = liveStats.inferenceNodeInventory?.inference_nodes_by_id[inferenceNodeId]
  return entry === undefined ? inferenceNodeId : inferenceNodeDisplayName(entry.overview)
}

function occurredAgo(row: ErrorReportView): string {
  const parsed = new Date(row.occurred_at)
  if (Number.isNaN(parsed.getTime())) return row.occurred_at
  return formatDistanceToNow(parsed, { addSuffix: true })
}

async function showOlder(): Promise<void> {
  loadingOlder.value = true
  showOlderErrorMessage.value = null
  try {
    const shown = rows.value ?? []
    const oldest = shown[shown.length - 1]
    const older = await listErrorReports({
      ...listFilters(),
      ...(oldest === undefined ? {} : { occurred_before: oldest.occurred_at }),
      page_size: MAX_ERROR_REPORT_PAGE_SIZE,
    })
    olderRows.value = [...olderRows.value, ...older]
    noOlderReports.value = older.length === 0
  } catch (error: unknown) {
    showOlderErrorMessage.value = apiFailureOf(
      error,
      'The control plane did not return older error reports',
    )
  } finally {
    loadingOlder.value = false
  }
}
</script>
