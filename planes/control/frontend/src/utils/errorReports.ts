/**
 * Everything the browser knows about presenting an error report, in one pure module.
 *
 * Enum names (`plane`, `package_location`, `package_state`) reach the browser as the
 * contract spells them and must never reach an operator that way, so this module owns
 * the one mapping to operator words -- and shows a name it does not know verbatim
 * rather than hiding it, exactly as `utils/inferenceServiceReplicaPhases.ts` does for
 * replica phases. It also owns the Markdown "copy summary" the detail page hands to
 * an operator who is reporting a problem to a developer.
 *
 * Nothing here performs I/O, so every rule in it is testable without a component.
 */
import type { ErrorReportView } from '@/stores/liveStats'
import { PILL_AMBER, PILL_NEUTRAL, PILL_PRIMARY } from '@/utils/statusPill'

/** The error code an unexpected exception always carries (docs/architecture/error-reports.md, "What writes a report"). It is
 * the whole definition of "crashes only": there is no kind field.
 */
export const UNEXPECTED_EXCEPTION_CODE = 'unexpected-exception'

export const CONTROL_PLANE_PLANE = 'ERROR_REPORT_PLANE_CONTROL_PLANE'
export const INFERENCE_NODE_PLANE = 'ERROR_REPORT_PLANE_INFERENCE_NODE'
export const API_GATEWAY_PLANE = 'ERROR_REPORT_PLANE_API_GATEWAY'
export const FRONTEND_PLANE = 'ERROR_REPORT_PLANE_FRONTEND'
export const CLI_CTL_PLANE = 'ERROR_REPORT_PLANE_CLI_CTL'
export const CONTROL_PLANE_PACKAGE_LOCATION = 'CONTROL_PLANE'
export const INFERENCE_NODE_PACKAGE_LOCATION = 'INFERENCE_NODE'

/** Route path of the list page; the detail path is built from it. */
export const ERROR_REPORTS_PATH = '/error-reports'

/** What the control plane uses when a package directory is not configured. Shown as
 * a placeholder on the Configuration page, never sent.
 */
export const DEFAULT_ERROR_REPORT_PACKAGE_DIRECTORY = '<data directory>/error-reports'

/** The 2 GiB cap both planes default to (error-reports.md, "Storage on the control plane"). */
export const DEFAULT_ERROR_REPORT_PACKAGE_CAP_BYTES = 2 * 1024 ** 3

export function isCrash(view: ErrorReportView): boolean {
  return view.error.code === UNEXPECTED_EXCEPTION_CODE
}

/** "ERROR_REPORT_PLANE_CONTROL_PLANE" -> "Control plane"; "PARTIAL" -> "Partial".
 * A name this frontend has never seen still reads as words, so a newer control plane
 * degrades to something legible instead of to a blank cell.
 */
function humanizeEnumName(name: string, prefix: string): string {
  const bare = name.startsWith(prefix) ? name.slice(prefix.length) : name
  const words = bare.toLowerCase().replace(/_/g, ' ').trim()
  if (words === '') return name
  return words.charAt(0).toUpperCase() + words.slice(1)
}

export function planeLabel(plane: string): string {
  // "API gateway" keeps its acronym, which the generic spelling would lower-case.
  if (plane === API_GATEWAY_PLANE) return 'API gateway'
  // The control plane's pages, as the person met them.
  if (plane === FRONTEND_PLANE) return 'Browser'
  // The control plane's command line, by the name the person ran.
  if (plane === CLI_CTL_PLANE) return 'onprem-ai-cli-ctl'
  return humanizeEnumName(plane, 'ERROR_REPORT_PLANE_')
}

export function packageLocationLabel(location: string): string {
  return humanizeEnumName(location, '')
}

export interface PackageStatePresentation {
  /** The words an operator reads. */
  label: string
  /** One of the four shared pill styles. */
  pillClass: string
  /** True while the platform is still working on the package, so the page can say so
   * without a second mapping. */
  inProgress: boolean
}

// The operator words for the six package states (controller ruling, 2026-09-06). Each
// label says what happened to the package, not what the enum is called; wherever one is
// shown, `package_state_reason` goes into the element's tooltip in full, so the reason a
// package is partial or gone is never summarized away.
const PACKAGE_STATE_PRESENTATION: Record<string, PackageStatePresentation> = {
  PENDING: { label: 'Collecting', pillClass: PILL_NEUTRAL, inProgress: true },
  AVAILABLE: { label: 'Ready', pillClass: PILL_PRIMARY, inProgress: false },
  PARTIAL: { label: 'Partial (collection failed)', pillClass: PILL_AMBER, inProgress: false },
  RETRIEVING: { label: 'Retrieving from node', pillClass: PILL_AMBER, inProgress: true },
  RETRIEVED: { label: 'Ready (retrieved)', pillClass: PILL_PRIMARY, inProgress: false },
  EVICTED: { label: 'Removed (storage limit)', pillClass: PILL_NEUTRAL, inProgress: false },
}

export function describePackageState(state: string): PackageStatePresentation {
  return (
    PACKAGE_STATE_PRESENTATION[state]
    ?? { label: humanizeEnumName(state, ''), pillClass: PILL_NEUTRAL, inProgress: false }
  )
}

export function packageStateLabel(state: string): string {
  return describePackageState(state).label
}

/** The three states in which the control plane holds bytes it can stream. A package
 * still being collected, one that was deleted to stay under the cap, and one that
 * has never left the inference node have nothing to download.
 */
const DOWNLOADABLE_PACKAGE_STATES = new Set(['AVAILABLE', 'PARTIAL', 'RETRIEVED'])

export function hasDownloadablePackage(view: ErrorReportView): boolean {
  return (
    view.package_location === CONTROL_PLANE_PACKAGE_LOCATION
    && DOWNLOADABLE_PACKAGE_STATES.has(view.package_state)
  )
}

/** The two states an inference node's package can be retrieved from. A partial package
 * is worth retrieving: it holds the stack trace and the log tail. One still being
 * collected, one already on its way, and one the node deleted have nothing to fetch.
 */
const RETRIEVABLE_PACKAGE_STATES = new Set(['AVAILABLE', 'PARTIAL'])

export function canRetrieveFromNode(view: ErrorReportView): boolean {
  return (
    view.package_location === INFERENCE_NODE_PACKAGE_LOCATION
    && RETRIEVABLE_PACKAGE_STATES.has(view.package_state)
  )
}

export function errorReportDetailPath(errorReportId: string): string {
  return `${ERROR_REPORTS_PATH}/${errorReportId}`
}

/** The Error reports page, opened filtered: the query names are the `list` command's
 * own, which the page reads its filters from. */
export function errorReportsListPath(filters: Record<string, string>): string {
  const query = new URLSearchParams(filters).toString()
  return query === '' ? ERROR_REPORTS_PATH : `${ERROR_REPORTS_PATH}?${query}`
}

/** The four columns the list page collapses on: Where (plane and inference node),
 * Area, Operation and the error code. Rows that share this key and sit next to each
 * other in the newest-first list read as one failure the platform kept hitting, so
 * the page shows them as one row until the operator expands it.
 */
export function errorReportGroupKey(view: ErrorReportView): string {
  return [
    view.plane,
    view.inference_node_id ?? '',
    view.domain,
    view.operation,
    view.error.code,
  ].join('|')
}

export interface ErrorReportGroup {
  /** The key every member shares. Stable while the channel pushes newer rows, so
   * an expanded group stays expanded across a two-second refresh. */
  key: string
  /** Newest first, the order the page shows them in. */
  reports: ErrorReportView[]
}

/** Turns the newest-first list into runs of consecutive rows the operator cannot
 * tell apart. Only neighbours group: the same failure separated by a different row
 * stays two rows, because the rows between them are part of the story the list tells.
 */
export function groupConsecutiveErrorReports(rows: ErrorReportView[]): ErrorReportGroup[] {
  const groups: ErrorReportGroup[] = []
  for (const row of rows) {
    const key = errorReportGroupKey(row)
    const current = groups[groups.length - 1]
    if (current !== undefined && current.key === key) {
      current.reports.push(row)
    } else {
      groups.push({ key, reports: [row] })
    }
  }
  return groups
}

/** How many failures stand behind one collapsed row: every report's own coalesced
 * repeats counted, not only the reports themselves, so "×5" means five failures
 * whether they arrived as five rows or as one row that repeated within a minute.
 */
export function errorReportGroupOccurrenceCount(group: ErrorReportGroup): number {
  return group.reports.reduce(
    (total, report) => total + report.occurrence_count,
    0,
  )
}

/** The first line of a multi-line message, for a table cell. The complete message is
 * one click away on the detail page and is never shortened there.
 */
export function firstLine(text: string): string {
  const newline = text.indexOf('\n')
  return newline === -1 ? text : text.slice(0, newline)
}

