<template>
  <div class="flex flex-col gap-4">
    <router-link
      :to="ERROR_REPORTS_PATH"
      class="text-sm text-muted-foreground underline underline-offset-2 hover:text-foreground"
    >All error reports</router-link>

    <p v-if="loading && report === null" class="text-sm text-muted-foreground">
      Loading this error report...
    </p>

    <!-- The control plane's refusal, complete and selectable. -->
    <ApiFailureMessage
      v-else-if="report === null"
      :failure="loadErrorMessage ?? localFailure('This error report does not exist.')"
      data-testid="error-report-load-error"
      class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive"
    />

    <template v-else>
      <!-- The control plane's refusal of `get`, shown whole beside the channel's own
           copy of the report rather than dropped: a report can be current on the
           channel while the frames and package detail behind it stayed unreachable. -->
      <ApiFailureMessage
        v-if="loadErrorMessage !== null"
        :failure="loadErrorMessage"
        data-testid="error-report-load-error-banner"
        class="select-text whitespace-pre-wrap break-words text-sm text-destructive"
      />

      <Card data-testid="error-report-header">
        <CardHeader class="flex flex-row flex-wrap items-start justify-between gap-3">
          <CardTitle class="flex flex-wrap items-center gap-2">
            <span>{{ report.error.code }}</span>
            <span v-if="report.occurrence_count > 1" class="text-sm font-normal text-muted-foreground">
              &times;{{ report.occurrence_count }}, last at
              <span
                data-testid="error-report-last-occurred-at"
                :title="report.last_occurred_at"
              >{{ formatTimestamp(report.last_occurred_at) }}</span>
            </span>
          </CardTitle>
          <!-- What a customer sends support: the control plane's support text, copied as
               it comes. Always drawn; disabled while the text is loading or when the
               control plane did not answer, with the reason beside it. -->
          <div class="flex max-w-sm flex-col items-end gap-1">
            <div class="flex flex-wrap justify-end gap-2">
            <Button
              variant="default"
              size="sm"
              data-testid="copy-support-text"
              :disabled="supportText === null"
              :aria-describedby="supportTextUnavailable === null ? undefined : 'support-text-unavailable'"
              @click="copySupportText"
            >
              <Loader2 v-if="loading && supportText === null" class="h-4 w-4 animate-spin" data-testid="copy-support-text-loading" />
              <Copy v-else class="h-4 w-4" />
              Copy to Clipboard
            </Button>
            <Button
              variant="outline"
              size="sm"
              data-testid="open-package-dialog"
              :disabled="checkingDownload"
              @click="downloadPackage"
            >
              <Loader2 v-if="checkingDownload" class="h-4 w-4 animate-spin" data-testid="open-package-dialog-loading" />
              <Download v-else class="h-4 w-4" />
              Download
            </Button>
            </div>
            <p
              v-if="supportTextUnavailable !== null"
              id="support-text-unavailable"
              data-testid="support-text-unavailable"
              class="flex items-start gap-1 text-right text-xs text-muted-foreground"
            >
              <Info class="mt-0.5 h-3 w-3 shrink-0" aria-hidden="true" />{{ supportTextUnavailable }}
            </p>
          </div>
        </CardHeader>
        <CardContent class="grid gap-2 text-sm sm:grid-cols-2">
          <div class="flex items-center gap-2">
            <span class="text-muted-foreground">Error report</span>
            <span class="select-text font-mono text-xs">{{ report.error_report_id }}</span>
            <Button variant="ghost" size="xs" data-testid="copy-error-report-id" @click="copyId">
              <Copy class="h-3 w-3" /> Copy
            </Button>
          </div>
          <div>
            <span class="text-muted-foreground">Occurred at</span>
            <span
              data-testid="error-report-occurred-at"
              :title="report.occurred_at"
            >{{ formatTimestamp(report.occurred_at) }}</span>
          </div>
          <div>
            <span class="text-muted-foreground">Where</span> {{ planeLabel(report.plane) }}
            <router-link
              v-if="report.inference_node_id !== null"
              data-testid="error-report-inference-node-link"
              :to="serverPageLinkFor(inferenceNodeName(report.inference_node_id))"
              class="underline underline-offset-2"
            >{{ inferenceNodeName(report.inference_node_id) }}</router-link>
          </div>
          <div><span class="text-muted-foreground">Area</span> {{ report.domain }}</div>
          <div class="sm:col-span-2">
            <span class="text-muted-foreground">Operation</span>
            <span class="select-text font-mono text-xs">{{ report.operation }}</span>
          </div>
          <div v-if="report.correlation_id !== null" class="sm:col-span-2">
            <span class="text-muted-foreground">Correlation id</span>
            <span class="select-text font-mono text-xs">{{ report.correlation_id }}</span>
          </div>
          <div v-if="report.username !== null">
            <span class="text-muted-foreground">User</span> {{ report.username }}
          </div>
          <div v-if="report.client_ip !== null">
            <span class="text-muted-foreground">Client IP</span> {{ report.client_ip }}
          </div>
        </CardContent>
      </Card>

      <Card data-testid="error-report-error-card">
        <CardHeader><CardTitle>What failed</CardTitle></CardHeader>
        <CardContent class="flex flex-col gap-3 text-sm">
          <!-- The complete text the control plane wrote, redacted by it and never
               shortened here. -->
          <p
            data-testid="error-report-message"
            class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-4 text-base font-medium leading-relaxed text-destructive"
          >{{ report.error.message }}</p>
          <div class="grid gap-2 sm:grid-cols-2">
            <div><span class="text-muted-foreground">Code</span> {{ report.error.code }}</div>
            <div>
              <span class="text-muted-foreground">Retryable</span>
              {{ report.error.retryable ? 'Yes' : 'No' }}
            </div>
            <div v-if="report.exception_class_name !== ''" class="sm:col-span-2">
              <span class="text-muted-foreground">Exception</span>
              <span class="select-text font-mono text-xs">{{ report.exception_class_name }}</span>
            </div>
            <div class="sm:col-span-2">
              <span class="text-muted-foreground">Source</span>
              <span v-if="report.source_file !== ''" class="select-text font-mono text-xs">
                {{ report.source_file }}, {{ report.source_function }}, line {{ report.source_line }}
              </span>
              <span v-else class="text-xs text-muted-foreground" data-testid="error-report-source-absent">N/A</span>
            </div>
          </div>
          <div v-if="contextEntries.length > 0" class="flex flex-col gap-2">
            <p class="text-xs text-muted-foreground">Context</p>
            <!-- Each value under the control plane's label, which names what it is and
                 which process it came from; until the label answers, a spinner. -->
            <div
              v-for="[key, value] in contextEntries"
              :key="key"
              class="flex flex-col gap-0.5"
              :data-testid="`error-report-context-${key}`"
            >
              <p class="flex items-center gap-1 text-xs font-medium">
                <Loader2 v-if="contextLabels === null" class="h-3 w-3 animate-spin" aria-label="Loading" />
                <template v-else>{{ contextLabels[key] ?? key }}</template>
              </p>
              <pre
                v-if="value.includes('\n')"
                class="max-h-80 select-text overflow-auto whitespace-pre-wrap break-words rounded bg-muted p-2 font-mono text-xs"
              >{{ value }}</pre>
              <p v-else class="select-text whitespace-pre-wrap break-words font-mono text-xs">{{ value }}</p>
            </div>
          </div>
          <div v-if="involvedEntries.length > 0" data-testid="error-report-involved-objects">
            <p class="text-xs text-muted-foreground">Involved objects</p>
            <p v-for="[key, value] in involvedEntries" :key="key" class="font-mono text-xs">
              {{ key }}:
              <router-link
                v-if="involvedObjectLink(key, value) !== null"
                :data-testid="`involved-${key}`"
                :to="involvedObjectLink(key, value)!"
                class="select-text underline underline-offset-2"
              >{{ value }}</router-link>
              <span v-else class="select-text">{{ value }}</span>
            </p>
          </div>
        </CardContent>
      </Card>

      <Card v-if="hasStackTrace || stackTraceAbsentReason !== null">
        <CardHeader class="flex flex-row items-center justify-between">
          <CardTitle>Stack trace</CardTitle>
          <Button
            v-if="hasStackTrace"
            variant="outline"
            size="sm"
            data-testid="copy-stack-trace"
            @click="copyStackTrace"
          >
            <Copy class="h-4 w-4" /> Copy
          </Button>
        </CardHeader>
        <CardContent>
          <pre
            v-if="hasStackTrace"
            data-testid="error-report-stack-trace"
            class="select-text overflow-x-auto whitespace-pre-wrap break-words rounded bg-muted p-3 font-mono text-xs"
          >{{ stackTrace }}</pre>
          <!-- No frames, and the control plane said why: the package was removed, is
               still being collected, is on the inference node, or could not be read.
               Its sentence is shown whole rather than as an empty block. -->
          <p
            v-else
            data-testid="error-report-stack-trace-absent"
            class="select-text whitespace-pre-wrap break-words text-sm text-muted-foreground"
          >{{ stackTraceAbsentReason }}</p>
        </CardContent>
      </Card>

      <!-- The package: what it holds and how to get it, one step away from the page. -->
      <Dialog :open="packageDialogOpen" @update:open="(value: boolean) => { packageDialogOpen = value }">
        <DialogContent class="max-h-[85vh] max-w-2xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>Error report package</DialogTitle>
            <DialogDescription data-testid="package-dialog-description">
              {{ downloadStarted
                ? 'The download of a package with all relevant information was requested. It contains:'
                : 'The package cannot be downloaded now. It contains:' }}
            </DialogDescription>
          </DialogHeader>
          <!-- Why the last Download click started no download: the control plane's
               refusal with its error report, or the package's state. Always drawn,
               empty when the download was requested. -->
          <div data-testid="download-package-failure" role="status" aria-live="polite">
            <ApiFailureMessage
              v-if="downloadFailure !== null"
              :failure="downloadFailure"
              class="rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
            />
          </div>
          <div class="flex flex-col gap-3 text-sm" data-testid="error-report-package-card">
            <div class="flex flex-wrap items-center gap-2">
              <span
                class="rounded px-2 py-0.5 text-xs"
                :class="describePackageState(report.package_state).pillClass"
                :title="report.package_state_reason ?? undefined"
              >{{ describePackageState(report.package_state).label }}</span>
              <span class="text-muted-foreground">
                {{ packageLocationLabel(report.package_location) }}
                &middot; {{ formatSize(report.package_size_bytes) }}
              </span>
            </div>
            <!-- Why a package is partial or gone, in the control plane's own words. -->
            <p
              v-if="report.package_state_reason !== null"
              data-testid="package-state-reason"
              class="select-text whitespace-pre-wrap break-words rounded border border-amber-500/40 bg-amber-500/5 p-2 text-xs"
            >{{ report.package_state_reason }}</p>

            <ul v-if="report.package_files.length > 0" class="flex flex-col gap-1">
              <li
                v-for="file in report.package_files"
                :key="file.path"
                class="flex items-center gap-1 text-xs"
                data-testid="error-report-package-file"
              >
                <span class="select-text break-all font-mono">{{ file.path }}</span>
                <span class="shrink-0 text-muted-foreground">({{ formatSize(file.byte_size) }})</span>
                <!-- The file's description repeats for every report: it sits behind
                     an info icon, reachable by hover and by keyboard focus. -->
                <Tooltip>
                  <TooltipTrigger as-child>
                    <button
                      type="button"
                      class="inline-flex shrink-0 cursor-help rounded text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                      :aria-label="`About ${file.path}: ${file.description}`"
                      data-testid="error-report-package-file-description"
                    >
                      <Info class="h-3.5 w-3.5" aria-hidden="true" />
                    </button>
                  </TooltipTrigger>
                  <TooltipContent side="top" class="max-w-sm">{{ file.description }}</TooltipContent>
                </Tooltip>
              </li>
            </ul>

            <div class="flex flex-wrap items-center gap-2">
              <Button v-if="downloadAvailable" as-child variant="outline" size="sm">
                <a
                  data-testid="download-package"
                  :href="errorReportPackageDownloadUrl(report.error_report_id)"
                  :download="errorReportPackageDownloadFilename(report.error_report_id)"
                >
                  <Download class="h-4 w-4" /> Download package
                </a>
              </Button>
              <Button
                v-if="report.package_location === INFERENCE_NODE_PACKAGE_LOCATION"
                data-testid="retrieve-package"
                variant="outline"
                size="sm"
                :disabled="!retrievable || retrieving || requested"
                @click="retrievePackage"
              >
                <ArrowDownToLine class="h-4 w-4" /> Retrieve from node
              </Button>
            </div>
            <p v-if="!downloadAvailable" class="text-xs text-muted-foreground">
              {{ noDownloadReason }}
            </p>
            <ApiFailureMessage
              v-if="retrieveErrorMessage !== null"
              :failure="retrieveErrorMessage"
              data-testid="retrieve-package-error"
              class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs"
            />
          </div>
        </DialogContent>
      </Dialog>
    </template>
  </div>
</template>

<script setup lang="ts">
/**
 * `/error-reports/<id>`: one failure, with everything a developer needs on first
 * contact and everything an operator needs to hand it over.
 *
 * The row comes from the `error_report_inventory` channel while the report is among the
 * newest 200, so a package that is still being collected turns into a ready one within
 * two seconds without a request. `get` is called once on mount because it is the only
 * source of the stack frames, and because it is the only source of a report older than
 * those 200. When it answers with no frames it says why, and that sentence is shown
 * where the frames would have been.
 *
 * "Retrieve from node" asks the inference node that wrote a package to send it to the
 * control plane. Progress is the row's own state on the `error_report_inventory`
 * channel, so nothing here polls: the button goes quiet while the state is RETRIEVING
 * and the "Download package" path takes over once it is RETRIEVED.
 */
import { computed, onMounted, ref, watch } from 'vue'
import { ArrowDownToLine, Copy, Download, Info, Loader2 } from 'lucide-vue-next'
import type { RouteLocationRaw } from 'vue-router'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { RouteNames } from '@/router/route-names'
import { useLiveStream, type ErrorReportView } from '@/stores/liveStats'
import { copyToClipboard } from '@/utils/clipboard'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'
import { formatSize } from '@/utils/formatSize'
import { inferenceNodeDisplayName, serverPageLinkFor } from '@/utils/inferenceNodeStatus'
import {
  errorReportPackageDownloadFilename,
  errorReportPackageDownloadUrl,
  getErrorReport,
  retrieveErrorReportPackage,
} from '@/utils/errorReportCommands'
import {
  ERROR_REPORTS_PATH,
  INFERENCE_NODE_PACKAGE_LOCATION,
  canRetrieveFromNode,
  describePackageState,
  hasDownloadablePackage,
  packageLocationLabel,
  packageStateLabel,
  planeLabel,
} from '@/utils/errorReports'

const props = defineProps<{ errorReportId: string }>()

const liveStats = useLiveStream('error_report_inventory')
useLiveStream('inference_node_inventory')

const fetchedReport = ref<ErrorReportView | null>(null)
const stackTrace = ref<string | null>(null)
// Why there are no frames, when there are none. Rendered verbatim beside the empty
// stack trace card so the absence is explained, never silent.
const stackTraceAbsentReason = ref<string | null>(null)
// The control plane's support text: null until `get` answered with it.
const supportText = ref<string | null>(null)
const packageDialogOpen = ref(false)
// Whether the last Download click asked the browser to save the package, for the
// dialog's first line; and why it did not, when the control plane refused.
const downloadStarted = ref(false)
const downloadFailure = ref<ApiFailure | null>(null)
// While the control plane is asked whether it holds the package.
const checkingDownload = ref(false)
const contextLabels = ref<Record<string, string> | null>(null)
const loading = ref(true)
const loadErrorMessage = ref<ApiFailure | null>(null)
const retrieving = ref(false)
// The 202 is not the row: the inventory channel is up to two seconds behind it, so the
// row still says AVAILABLE for a moment after the control plane accepted the request.
// This latch keeps the button quiet across that gap, and is dropped the moment the row
// stops being retrievable -- or the request comes back refused, when asking again is
// exactly what the operator should be able to do.
const requested = ref(false)
const retrieveErrorMessage = ref<ApiFailure | null>(null)

const liveReport = computed<ErrorReportView | null>(() =>
  liveStats.errorReportInventory?.error_reports.find(
    (row) => row.error_report_id === props.errorReportId,
  ) ?? null,
)

// The channel wins while the report is among the newest 200; the fetched copy carries
// everything older.
const report = computed<ErrorReportView | null>(() => liveReport.value ?? fetchedReport.value)

// Whitespace-only frames are functionally absent: rendering them would be an empty
// block with a Copy button that copies nothing.
const hasStackTrace = computed(() => (stackTrace.value?.trim() ?? '') !== '')

const contextEntries = computed(() => Object.entries(report.value?.error.context ?? {}))
const involvedEntries = computed(() => Object.entries(report.value?.involved_object_ids ?? {}))

const downloadAvailable = computed(
  () => report.value !== null && hasDownloadablePackage(report.value),
)

const retrievable = computed(
  () => report.value !== null && canRetrieveFromNode(report.value),
)

watch(retrievable, (canRetrieve) => {
  // The row has left AVAILABLE/PARTIAL, so the row itself is what disables the button
  // now; if it ever comes back -- a retrieval that failed -- the operator may ask again.
  if (!canRetrieve) requested.value = false
})

// Why the button is disabled once loading ended without the text: the control
// plane's own refusal is shown above the cards, so this names only the consequence.
const supportTextUnavailable = computed<string | null>(() => {
  if (supportText.value !== null || loading.value) return null
  return 'The control plane did not answer with this report\'s text, so there is nothing to copy. Reload the page.'
})

function noDownloadReasonOf(view: ErrorReportView | null): string {
  if (view === null || hasDownloadablePackage(view)) return ''
  if (view.package_location === INFERENCE_NODE_PACKAGE_LOCATION) {
    return 'This error report package is on the inference node. Retrieve it to download it.'
  }
  return `This error report package cannot be downloaded: ${packageStateLabel(view.package_state)}.`
}

const noDownloadReason = computed(() => noDownloadReasonOf(report.value))

/** Like the list page's relative time: a readable local rendering with the exact ISO
 * instant kept on hover, rather than the raw wire timestamp on screen.
 */
function formatTimestamp(iso: string): string {
  const parsed = new Date(iso)
  return Number.isNaN(parsed.getTime()) ? iso : parsed.toLocaleString()
}

function inferenceNodeName(inferenceNodeId: string): string {
  const entry = liveStats.inferenceNodeInventory?.inference_nodes_by_id[inferenceNodeId]
  return entry === undefined ? inferenceNodeId : inferenceNodeDisplayName(entry.overview)
}

/** The two involved objects an operator can open. Everything else stays visible as
 * text with its key, because the key is what a developer searches for.
 */
function involvedObjectLink(key: string, value: string): RouteLocationRaw | null {
  if (key === 'deploy_profile_path') {
    return { name: RouteNames.Models, query: { search: value } }
  }
  if (key === 'inference_node_id') return serverPageLinkFor(inferenceNodeName(value))
  return null
}

async function load(): Promise<void> {
  loading.value = true
  loadErrorMessage.value = null
  // A route-param change means a different report id: the previous fetch's content
  // must never linger while its successor is pending, and the channel copy of the
  // old id (via `liveReport`) is keyed off `props.errorReportId` and already gone.
  fetchedReport.value = null
  stackTrace.value = null
  stackTraceAbsentReason.value = null
  supportText.value = null
  contextLabels.value = null
  try {
    const result = await getErrorReport(props.errorReportId)
    fetchedReport.value = result.error_report
    stackTrace.value = result.stack_trace
    stackTraceAbsentReason.value = result.stack_trace_absent_reason
    supportText.value = result.support_text
    contextLabels.value = result.context_labels
  } catch (error: unknown) {
    loadErrorMessage.value = apiFailureOf(
      error,
      'The control plane did not return this error report',
    )
  } finally {
    loading.value = false
  }
}

onMounted(load)
watch(() => props.errorReportId, load)

function copyId(): void {
  void copyToClipboard(props.errorReportId, 'Error report id copied')
}

function copyStackTrace(): void {
  if (stackTrace.value !== null) void copyToClipboard(stackTrace.value, 'Stack trace copied')
}

// One click: the control plane is asked for the report first, and the browser is asked
// to save the package only when that answer says the control plane holds it. A download
// started blind fails inside the browser's own download list, where the page cannot show
// why; here the control plane's refusal, with its error report, is shown in the dialog.
// A download link cannot report how it ended, so the dialog says "requested", never
// "is being downloaded".
async function downloadPackage(): Promise<void> {
  downloadStarted.value = false
  downloadFailure.value = null
  checkingDownload.value = true
  try {
    const result = await getErrorReport(props.errorReportId)
    fetchedReport.value = result.error_report
    if (hasDownloadablePackage(result.error_report)) {
      const link = document.createElement('a')
      link.href = errorReportPackageDownloadUrl(result.error_report.error_report_id)
      link.download = errorReportPackageDownloadFilename(result.error_report.error_report_id)
      document.body.appendChild(link)
      link.click()
      link.remove()
      downloadStarted.value = true
    } else {
      downloadFailure.value = localFailure(noDownloadReasonOf(result.error_report))
    }
  } catch (error: unknown) {
    downloadFailure.value = apiFailureOf(
      error,
      'The control plane did not confirm that it holds this error report package, so it was not downloaded',
    )
  } finally {
    checkingDownload.value = false
  }
  packageDialogOpen.value = true
}

function copySupportText(): void {
  if (supportText.value !== null) void copyToClipboard(supportText.value, 'Copied')
}

/** Asks the node for the package. Progress is the row's own state on the channel, so
 * nothing here polls and nothing here guesses: the button goes quiet and the package card
 * says "Retrieving from node" until the package arrives.
 */
async function retrievePackage(): Promise<void> {
  const current = report.value
  if (current === null) return
  retrieving.value = true
  retrieveErrorMessage.value = null
  try {
    await retrieveErrorReportPackage(current.error_report_id)
    requested.value = true
  } catch (error: unknown) {
    requested.value = false
    retrieveErrorMessage.value = apiFailureOf(
      error,
      'The control plane could not ask the inference node for this error report package',
    )
  } finally {
    retrieving.value = false
  }
}
</script>
