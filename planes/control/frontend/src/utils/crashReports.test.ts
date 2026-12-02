import { describe, expect, it, vi } from 'vitest'
import {
  COALESCING_WINDOW_MILLISECONDS,
  CrashReporter,
  FRONTEND_PLANE,
  buildCrashReport,
  newErrorReportId,
  topFrame,
  type CrashReport,
} from '@/utils/crashReports'

function thrown(message = '___probe___ boom'): Error {
  const error = new TypeError(message)
  error.stack = [
    `TypeError: ${message}`,
    '    at render (http://127.0.0.1:3443/node_modules/.vite/deps/vue.js?v=1:5:5)',
    '    at NodeCards (http://127.0.0.1:3443/src/components/NodeCards.vue?t=1:212:9)',
    '    at http://127.0.0.1:3443/src/main.ts:10:1',
  ].join('\n')
  return error
}

/** A clock the test moves, and a wait that resolves at once: no time passes in a test. */
function reporterWith(submit: (report: CrashReport) => Promise<void>, now = { value: 1_760_000_000_000 }) {
  const waits: number[] = []
  const reporter = new CrashReporter(
    submit,
    async (milliseconds) => {
      waits.push(milliseconds)
    },
    () => now.value,
    // The stack as it was built: the default fetches each frame's source map from
    // the page's own origin, which a test has none of (sourceMappedStack has its
    // own tests, with the maps they serve).
    async (stack) => stack,
  )
  return { reporter, waits, now }
}

describe('a crash report', () => {
  it('is a UUIDv7 id, sortable by time', () => {
    const id = newErrorReportId(1_760_000_000_000)
    expect(id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/)
    expect(newErrorReportId(1_760_000_000_001) > id).toBe(true)
  })

  it('names the first frame in the page own code, not a dependency', () => {
    expect(topFrame(thrown().stack)).toEqual({
      file: '/src/components/NodeCards.vue',
      func: 'NodeCards',
      line: 212,
    })
  })

  it('carries the route, the stage, the stack and the console tail as the plane Browser', () => {
    const report = buildCrashReport(thrown(), { route: '/servers', stage: 'render', component: 'NodeCards' })
    expect(report.plane).toBe(FRONTEND_PLANE)
    expect(report.error_code).toBe('unexpected-exception')
    expect(report.error_message).toBe('render on /servers failed (TypeError): ___probe___ boom')
    expect(report.involved_object_ids).toEqual({ route: '/servers' })
    expect(report.error_context).toEqual({ component: 'NodeCards' })
    expect(report.files.map((file) => file.name)).toEqual(['stack-trace.txt', 'console-tail.txt', 'browser.txt'])
    expect(report.files[0].text).toContain('NodeCards.vue')
  })

  it('names a thrown value that is not an Error for what it is', () => {
    const report = buildCrashReport('___probe___ a string', { route: '/', stage: 'unhandled promise rejection' })
    expect(report.exception_class_name).toBe('NonErrorThrown')
    expect(report.error_message).toContain('___probe___ a string')
  })
})

describe('the crash reporter', () => {
  it('submits the report and says it was stored', async () => {
    const submitted: CrashReport[] = []
    const { reporter } = reporterWith(async (report) => {
      submitted.push(report)
    })
    const crash = reporter.report(thrown(), { route: '/servers', stage: 'render' })
    expect(await crash.stored).toBeNull()
    expect(submitted.map((report) => report.error_report_id)).toEqual([crash.errorReportId])
    expect(crash.repeat).toBe(false)
  })

  it('joins a render loop into one report with its count, submitted again under the same id', async () => {
    const submitted: CrashReport[] = []
    const { reporter, now } = reporterWith(async (report) => {
      submitted.push(report)
    })
    const first = reporter.report(thrown(), { route: '/servers', stage: 'render' })
    now.value += 10
    const second = reporter.report(thrown(), { route: '/servers', stage: 'render' })
    now.value += 10
    const third = reporter.report(thrown(), { route: '/servers', stage: 'render' })
    await reporter.settled()
    expect([second.errorReportId, third.errorReportId]).toEqual([first.errorReportId, first.errorReportId])
    expect([first.repeat, second.repeat, third.repeat]).toEqual([false, true, true])
    expect(submitted.map((report) => report.occurrence_count)).toEqual([1, 2, 3])
  })

  it('starts a new report after the window, and for another page', async () => {
    const { reporter, now } = reporterWith(async () => undefined)
    const first = reporter.report(thrown(), { route: '/servers', stage: 'render' })
    const elsewhere = reporter.report(thrown(), { route: '/apis', stage: 'render' })
    now.value += COALESCING_WINDOW_MILLISECONDS + 1
    const later = reporter.report(thrown(), { route: '/servers', stage: 'render' })
    await reporter.settled()
    expect(new Set([first.errorReportId, elsewhere.errorReportId, later.errorReportId]).size).toBe(3)
  })

  it('retries a failed submit, then stores', async () => {
    let calls = 0
    const { reporter, waits } = reporterWith(async () => {
      calls += 1
      if (calls < 3) throw Object.assign(new Error('Network Error'), { response: { status: 502 } })
    })
    const crash = reporter.report(thrown(), { route: '/', stage: 'render' })
    expect(await crash.stored).toBeNull()
    expect(calls).toBe(3)
    expect(waits).toEqual([1000, 2000])
  })

  it('says why a report was not stored, and does not retry a refusal', async () => {
    const error = vi.spyOn(console, 'error').mockImplementation(() => undefined)
    let calls = 0
    const { reporter } = reporterWith(async () => {
      calls += 1
      throw Object.assign(new Error('Request failed with status code 401'), { response: { status: 401 } })
    })
    const crash = reporter.report(thrown(), { route: '/', stage: 'render' })
    expect(await crash.stored).toContain('nobody is signed in')
    expect(calls).toBe(1)
    expect(error.mock.calls.some((call) => String(call[0]).includes(crash.errorReportId))).toBe(true)
    error.mockRestore()
  })
})
