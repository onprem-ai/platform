/**
 * The only module that knows the error report command URLs.
 *
 * These are command-oriented HTTP (`/api/v1/<domain>/<method>`), not CRUD: listing
 * with filters, fetching one report with its frames and downloading a package are
 * operations. Live rows come from the `error_report_inventory` Socket.IO channel, so
 * `list` is called only for what the newest 200 cannot answer -- paging older with
 * `occurred_before`, and the finer filters (error code, inference service, replica,
 * `occurred_after`) the control plane applies -- and never on a timer.
 *
 * Every call goes through the shared axios instance so it carries the session cookie
 * and an expired session reaches the 401 rule in main.ts. Errors are rethrown
 * untouched: a refusal's `detail` is a complete operator-facing sentence and the
 * calling page renders it verbatim.
 *
 * `retrieve-package` asks the inference node that wrote a package to send it to the
 * control plane. It answers as soon as the control plane has started the inference
 * node file transfer; the `error_report_inventory` channel's `package_state` is what
 * says when the bytes have actually arrived.
 */
import axios from 'axios'
import type { ErrorReportView } from '@/stores/liveStats'

export const ERROR_REPORTS_COMMAND_PATH = '/api/v1/error-reports'

/** The control plane's own ceiling for one page (design section 7.4). */
export const MAX_ERROR_REPORT_PAGE_SIZE = 200

/** Mirrors the control-plane Pydantic `ListErrorReportsRequest`. Every field is
 * optional; an omitted filter means "do not filter by this".
 */
export interface ListErrorReportsCommand {
  plane?: string
  domain?: string
  inference_node_id?: string
  error_code?: string
  inference_service_id?: string
  inference_service_replica_id?: string
  crashes_only?: boolean
  /** Strictly before this moment (ISO 8601): the paging cursor. */
  occurred_before?: string
  /** Strictly after this moment (ISO 8601). */
  occurred_after?: string
  page_size?: number
}

export interface ListErrorReportsResult {
  /** When the control plane built this page, as on the channel. The control plane's
   * `list` response carries `generated_at` alongside `error_reports`; this type keeps
   * the field even though `listErrorReports` below drops it, so the wire shape stays
   * documented and complete.
   */
  generated_at: string
  error_reports: ErrorReportView[]
}

export interface GetErrorReportResult {
  error_report: ErrorReportView
  /** The frames from the package's `stack_trace.txt`, or null when there are none to
   * give. */
  stack_trace: string | null
  /** Why `stack_trace` is null, in the control plane's own words -- the package was
   * removed to stay under the storage limit, it is still being collected, it is on the
   * inference node, or the file could not be read and this says exactly why. Null when
   * `stack_trace` is present. Never summarized: the page renders it whole.
   */
  stack_trace_absent_reason: string | null
  /** The report as Markdown for a support request, built by the control plane from the
   * stored report: what "Copy to Clipboard" copies, as it comes. The page builds no
   * report text of its own. */
  support_text: string
  /** True when a part of `support_text` was cut to its limit; that part says so. */
  support_text_cropped: boolean
  /** A label for each context key the control plane knows: what the value is and which
   * process it came from. A key without a label is shown by its key. */
  context_labels: Record<string, string>
}

/** Returns the rows only. `generated_at` is answered too and is deliberately dropped
 * here: the list page labels its table with the channel's `generated_at`, which is the
 * live one, and a paged page would otherwise fight it.
 */
export async function listErrorReports(
  command: ListErrorReportsCommand = {},
): Promise<ErrorReportView[]> {
  const response = await axios.post<ListErrorReportsResult>(
    `${ERROR_REPORTS_COMMAND_PATH}/list`,
    command,
  )
  return response.data.error_reports
}

export async function getErrorReport(errorReportId: string): Promise<GetErrorReportResult> {
  const response = await axios.post<GetErrorReportResult>(
    `${ERROR_REPORTS_COMMAND_PATH}/get`,
    { error_report_id: errorReportId },
  )
  return response.data
}

export interface RetrieveErrorReportPackageResult {
  error_report_id: string
  file_transfer_id: string
  resource_name: string
  /** When the control plane stops waiting for the inference node, ISO-8601. */
  deadline: string
}

/** Asks the inference node that wrote this package to send it to the control plane.
 * Answers 202 with the transfer; the package state on the `error_report_inventory`
 * channel is what says when it arrived. Refusals are rethrown untouched so the page
 * renders the control plane's sentence verbatim.
 */
export async function retrieveErrorReportPackage(
  errorReportId: string,
): Promise<RetrieveErrorReportPackageResult> {
  const response = await axios.post<RetrieveErrorReportPackageResult>(
    `${ERROR_REPORTS_COMMAND_PATH}/retrieve-package`,
    { error_report_id: errorReportId },
  )
  return response.data
}

/** The download is a plain navigation rather than an axios call: the session cookie is
 * same-origin, and a package of up to 200 MiB should stream to disk instead of through
 * browser memory.
 */
export function errorReportPackageDownloadUrl(errorReportId: string): string {
  return `${ERROR_REPORTS_COMMAND_PATH}/download-package`
    + `?error_report_id=${encodeURIComponent(errorReportId)}`
}

export function errorReportPackageDownloadFilename(errorReportId: string): string {
  return `error-report-${errorReportId}.zip`
}
