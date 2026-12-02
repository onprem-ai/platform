/**
 * The browser's crash reports: an exception in a page becomes an error report the
 * operator can find and send, like a failure of the control plane or the API gateway.
 *
 * The page writes no report itself. `reportCrash` builds one (the error's message and
 * stack, the route, the component Vue names, the last console lines) and hands it to the
 * control plane with `POST /api/v1/error-reports/submit`, with the signed-in person's
 * session: every role may submit, and the report names the person who met the crash.
 * The control plane redacts it again and stores it in its list, plane "Browser".
 *
 * - The id is minted here, so the page shows it at once, before the control plane
 *   answered.
 * - A crash with the same cause (message, top stack frame, route) within a minute of the
 *   last one joins its report: a render loop is one report with a repeat count, and its
 *   count is submitted again under the same id.
 * - A submit that fails is retried a few times; a crash on a page whose session is gone
 *   cannot be reported, and says so in the console.
 */
import axios from 'axios'
import { sourceMappedStack } from '@/utils/sourceMappedStack'

import { FRONTEND_PLANE } from '@/utils/errorReports'

export { FRONTEND_PLANE }
export const SUBMIT_PATH = '/api/v1/error-reports/submit'
export const COALESCING_WINDOW_MILLISECONDS = 60_000
export const CONSOLE_TAIL_LINES = 50
const MAXIMUM_MESSAGE_CHARACTERS = 4096
const MAXIMUM_FILE_CHARACTERS = 256 * 1024
const SUBMIT_ATTEMPTS = 4
const FIRST_RETRY_MILLISECONDS = 1000

/** Where the crash happened, as the page knows it. */
export interface CrashContext {
  /** The route's path, e.g. "/servers". */
  route: string
  /** "render", "event handler", "unhandled promise rejection", ... */
  stage: string
  /** The component Vue names, when it names one. */
  component?: string | null
}

export interface SubmittedReportFile {
  name: string
  description: string
  text: string
}

/** One report as `POST /api/v1/error-reports/submit` takes it. */
export interface CrashReport {
  error_report_id: string
  plane: string
  occurred_at: string
  last_occurred_at: string
  occurrence_count: number
  domain: string
  operation: string
  error_code: string
  error_message: string
  error_context: Record<string, string>
  exception_class_name: string
  source_file: string
  source_function: string
  source_line: number
  involved_object_ids: Record<string, string>
  files: SubmittedReportFile[]
}

/** A UUIDv7 (RFC 9562), as the control plane mints, so ids sort by time. */
export function newErrorReportId(now: number = Date.now()): string {
  const bytes = new Uint8Array(16)
  crypto.getRandomValues(bytes)
  let milliseconds = now
  for (let index = 5; index >= 0; index -= 1) {
    bytes[index] = milliseconds % 256
    milliseconds = Math.floor(milliseconds / 256)
  }
  bytes[6] = (bytes[6] & 0x0f) | 0x70
  bytes[8] = (bytes[8] & 0x3f) | 0x80
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('')
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`
}

// --- The console tail ----------------------------------------------------------------

const consoleTail: string[] = []
let consoleTailInstalled = false

/** Keep the last console warnings and errors, for the report: what the page said just
 * before it failed. The console still prints everything as before. */
export function installConsoleTail(target: Pick<Console, 'warn' | 'error'> = console): void {
  if (consoleTailInstalled) return
  consoleTailInstalled = true
  for (const level of ['warn', 'error'] as const) {
    const original = target[level].bind(target)
    target[level] = (...args: unknown[]) => {
      consoleTail.push(`${new Date().toISOString()} ${level} ${args.map(describe).join(' ')}`)
      if (consoleTail.length > CONSOLE_TAIL_LINES) consoleTail.shift()
      original(...args)
    }
  }
}

function describe(value: unknown): string {
  if (value instanceof Error) return `${value.name}: ${value.message}`
  if (typeof value === 'string') return value
  try {
    return JSON.stringify(value)
  } catch {
    return String(value)
  }
}

// --- Building the report ---------------------------------------------------------------

/** The error as the report states it; a thrown non-Error is named for what it is. */
function asError(thrown: unknown): Error {
  if (thrown instanceof Error) return thrown
  const error = new Error(`A value that is not an Error was thrown: ${describe(thrown)}`)
  error.name = 'NonErrorThrown'
  return error
}

/** The first stack frame in the page's own code: file, function and line. */
export function topFrame(stack: string | undefined): { file: string; func: string; line: number } {
  for (const line of (stack ?? '').split('\n').slice(1)) {
    // Chrome: "    at fn (http://host/src/pages/X.vue:12:3)"; Firefox: "fn@http://host/src/x.ts:12:3"
    // A translated frame names the source without a host: "at fn (src/pages/X.vue:12:3)".
    const match = /(?:at\s+(?:(\S+)\s+\()?|^(\S*)@)(?:https?:\/\/[^/]+)?(\/?[^)\s:]+?):(\d+):\d+\)?\s*$/.exec(line.trim())
    if (match === null) continue
    const file = match[3].split('?')[0]
    if (file.includes('/node_modules/')) continue
    return { file, func: match[1] ?? match[2] ?? '', line: Number(match[4]) }
  }
  return { file: '', func: '', line: 0 }
}

function cropped(text: string, maximum: number): string {
  if (text.length <= maximum) return text
  return `[cropped: the first ${text.length - maximum} of ${text.length} characters were left out; the end is kept]\n${text.slice(-maximum)}`
}

export function buildCrashReport(thrown: unknown, context: CrashContext, now: Date = new Date()): CrashReport {
  const error = asError(thrown)
  const frame = topFrame(error.stack)
  const message = `${context.stage} on ${context.route} failed (${error.name}): ${error.message}`
  const files: SubmittedReportFile[] = [
    {
      name: 'stack-trace.txt',
      description: 'The JavaScript stack of the failure in the browser.',
      text: cropped(`${error.name}: ${error.message}\n${error.stack ?? '(no stack)'}`, MAXIMUM_FILE_CHARACTERS),
    },
    {
      name: 'console-tail.txt',
      description: `The browser console's last ${CONSOLE_TAIL_LINES} warnings and errors before the failure.`,
      text: consoleTail.length > 0 ? consoleTail.join('\n') : '(the console had no warning or error before the failure)',
    },
    {
      name: 'browser.txt',
      description: 'Where the failure happened: the page, the browser and the window size.',
      text: [
        `page: ${context.route}`,
        `stage: ${context.stage}`,
        `component: ${context.component ?? 'not named'}`,
        `user agent: ${navigator.userAgent}`,
        `window: ${window.innerWidth}x${window.innerHeight}`,
      ].join('\n'),
    },
  ]
  return {
    error_report_id: newErrorReportId(now.getTime()),
    plane: FRONTEND_PLANE,
    occurred_at: now.toISOString(),
    last_occurred_at: now.toISOString(),
    occurrence_count: 1,
    domain: 'frontend',
    operation: `${context.stage} ${context.route}`,
    error_code: 'unexpected-exception',
    error_message: message.slice(0, MAXIMUM_MESSAGE_CHARACTERS),
    error_context: context.component ? { component: context.component } : {},
    exception_class_name: error.name,
    source_file: frame.file,
    source_function: frame.func,
    source_line: frame.line,
    involved_object_ids: { route: context.route },
    files,
  }
}

function causeOf(report: CrashReport): string {
  return JSON.stringify([report.error_message, report.source_file, report.source_line, report.involved_object_ids.route])
}

// --- Coalescing and submitting -------------------------------------------------------

export type SubmitCrashReport = (report: CrashReport) => Promise<void>

/** Rewrites a built stack to the source; the reporter's default fetches the maps. */
export type MapStack = (stack: string) => Promise<string>

/** The report with its stack in the page's source: the translated stack replaces the
 * built one in stack-trace.txt (which keeps the built one below it), and the source
 * location is the translated top frame's. */
export async function withSourceStack(report: CrashReport, mapStack: MapStack): Promise<CrashReport> {
  const builtFile = report.files.find((file) => file.name === 'stack-trace.txt')
  if (builtFile === undefined) return report
  const built = builtFile.text
  const translated = await mapStack(built)
  if (translated === built) return report
  const frame = topFrame(translated)
  return {
    ...report,
    source_file: frame.file || report.source_file,
    source_function: frame.func || report.source_function,
    source_line: frame.line || report.source_line,
    files: report.files.map((file) =>
      file === builtFile
        ? {
            ...file,
            description: 'The JavaScript stack of the failure in the browser, in the page source (the built stack follows it).',
            text: cropped(`${translated}\n\nAs the browser gave it:\n${built}`, MAXIMUM_FILE_CHARACTERS),
          }
        : file,
    ),
  }
}

async function submitWithAxios(report: CrashReport): Promise<void> {
  await axios.post(SUBMIT_PATH, report)
}

/** One reported crash: its id, whether it repeats one already reported (a render loop:
 * the page tells the person once), and whether the control plane stored it. */
export interface ReportedCrash {
  errorReportId: string
  repeat: boolean
  /** Resolves with null once the control plane stored the report, or with the reason
   * it could not be stored. Never rejects. */
  stored: Promise<string | null>
}

export type Wait = (milliseconds: number) => Promise<void>
const waitFor: Wait = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds))

/** The reports of this page's crashes: coalesced by cause and submitted. */
export class CrashReporter {
  private readonly latestByCause = new Map<string, { report: CrashReport; at: number }>()
  /** Every submit in flight; a test awaits them instead of waiting a time. */
  readonly inFlight = new Set<Promise<void>>()

  constructor(
    private readonly submit: SubmitCrashReport = submitWithAxios,
    private readonly wait: Wait = waitFor,
    private readonly clock: () => number = Date.now,
    private readonly mapStack: MapStack = (stack) => sourceMappedStack(stack),
  ) {}

  /** Report one crash: its id (the id of the report it joined, for a repeat) and the
   * outcome of handing it to the control plane. Never throws. */
  report(thrown: unknown, context: CrashContext): ReportedCrash {
    const built = buildCrashReport(thrown, context, new Date(this.clock()))
    const cause = causeOf(built)
    const latest = this.latestByCause.get(cause)
    const now = this.clock()
    let report = built
    const repeat = latest !== undefined && now - latest.at <= COALESCING_WINDOW_MILLISECONDS
    if (latest !== undefined && repeat) {
      report = {
        ...latest.report,
        occurrence_count: latest.report.occurrence_count + 1,
        last_occurred_at: built.last_occurred_at,
      }
    }
    this.latestByCause.set(cause, { report, at: now })
    const stored = this.send(report)
    const sending = stored.then(() => undefined)
    this.inFlight.add(sending)
    void sending.finally(() => this.inFlight.delete(sending))
    return { errorReportId: report.error_report_id, repeat, stored }
  }

  async settled(): Promise<void> {
    while (this.inFlight.size > 0) await Promise.all([...this.inFlight])
  }

  private async send(built: CrashReport): Promise<string | null> {
    // Translated before the first submit. A repeat carries the first report's
    // translation, so a render loop fetches each map once (sourceMappedStack caches).
    const report = await withSourceStack(built, this.mapStack)
    let delay = FIRST_RETRY_MILLISECONDS
    for (let attempt = 1; ; attempt += 1) {
      try {
        await this.submit(report)
        return null
      } catch (error) {
        const status = (error as { response?: { status?: number } }).response?.status
        // A refusal no retry changes (no session, a report the control plane refuses).
        const final = status !== undefined && status >= 400 && status < 500
        if (final || attempt >= SUBMIT_ATTEMPTS) {
          const reason =
            status === 401
              ? 'nobody is signed in on this page, so the control plane takes no report from it'
              : `the control plane did not take it${status !== undefined ? ` (HTTP ${status})` : ''}: ${describe(error)}`
          console.error(`Error report ${report.error_report_id} was not stored: ${reason}. The failure: ${report.error_message}`)
          return reason
        }
        await this.wait(delay)
        delay *= 2
      }
    }
  }
}
