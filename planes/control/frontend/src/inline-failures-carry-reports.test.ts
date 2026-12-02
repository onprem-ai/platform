import { readFileSync, readdirSync, statSync } from 'node:fs'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'
import { mount, RouterLinkStub } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import {
  apiFailureOf,
  apiFailureWithDiagnosticsOf,
  formatApiErrorWithReport,
  localFailure,
} from '@/utils/error'

// DEVELOPMENT.md, UI: a failure the control plane reported carries its error report
// wherever it is shown -- a card, a dialog, an inline error, not only a toast. Any
// failed answer (a 4xx included) may carry `error_report_id`. `formatApiError` gives
// the sentence alone, so a surface that renders it drops the id; inline surfaces take
// `apiFailureOf` (rendered by ApiFailureMessage.vue, which links the report), and a
// sink that only takes text takes `formatApiErrorWithReport`, which keeps the id in
// the text. This test keeps a bare `formatApiError` from coming back to a surface.
//
// dirname(fileURLToPath(import.meta.url)): see removed-kserve-surface.test.ts for why
// not the two-argument URL form under happy-dom.
const SOURCE_ROOT = dirname(fileURLToPath(import.meta.url))

// A call of the sentence-only formatters. `formatApiErrorWithReport` is not matched.
const SENTENCE_ONLY_FORMATTER = /\bformatApiError(?:WithDiagnostics)?\(/

/** Files allowed to call the sentence-only formatters, each with its reason. */
const ALLOWED: ReadonlyMap<string, string> = new Map([
  ['utils/error.ts', 'defines the formatters and builds the report-carrying ones on them'],
])

function sourceFiles(directory: string): string[] {
  return readdirSync(directory).flatMap((name) => {
    const path = join(directory, name)
    if (statSync(path).isDirectory()) return sourceFiles(path)
    if (!/\.(vue|ts)$/.test(name) || name.endsWith('.test.ts')) return []
    return [path]
  })
}

/** Source without comments, so a comment that names the formatter is not a call. */
function withoutComments(source: string): string {
  return source
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/(^|[^:'"`\w])\/\/[^\n]*/g, '$1')
}

const REPORT_ID = '01a0e193-2643-794a-bdfc-eff89004127e'

function refusal(status: number, withReport: boolean) {
  return {
    response: {
      status,
      data: {
        detail: 'Inference node host-b refused the change.',
        ...(withReport ? { error_report_id: REPORT_ID } : {}),
      },
    },
  }
}

describe('inline API failure surfaces', () => {
  it('never render a sentence-only formatter, which drops the error report id', () => {
    const offenders = sourceFiles(SOURCE_ROOT)
      .map((path) => relative(SOURCE_ROOT, path))
      .filter((file) => !ALLOWED.has(file))
      .filter((file) => SENTENCE_ONLY_FORMATTER.test(withoutComments(readFileSync(join(SOURCE_ROOT, file), 'utf8'))))
    expect(offenders).toEqual([])
  })

  it('recognises the pattern it guards against', () => {
    // Pinned so a regex edit cannot quietly make the scan above vacuous.
    expect(SENTENCE_ONLY_FORMATTER.test('loadError.value = formatApiError(error, fallback)')).toBe(true)
    expect(SENTENCE_ONLY_FORMATTER.test('formatApiErrorWithDiagnostics(error)')).toBe(true)
    expect(SENTENCE_ONLY_FORMATTER.test('loadError.value = apiFailureOf(error, fallback)')).toBe(false)
    expect(SENTENCE_ONLY_FORMATTER.test('formatApiErrorWithReport(error)')).toBe(false)
  })
})

describe('apiFailureOf and formatApiErrorWithReport', () => {
  it.each([400, 401, 403, 404, 409, 422, 500])('keep the id a %i answer carried', (status) => {
    expect(apiFailureOf(refusal(status, true))).toEqual({
      message: 'Inference node host-b refused the change.',
      errorReportId: REPORT_ID,
    })
    expect(formatApiErrorWithReport(refusal(status, true))).toBe(
      `Inference node host-b refused the change. (error report ${REPORT_ID})`,
    )
  })

  it('invent no id when the answer carried none', () => {
    expect(apiFailureOf(refusal(422, false)).errorReportId).toBeNull()
    expect(formatApiErrorWithReport(refusal(422, false))).toBe(
      'Inference node host-b refused the change.',
    )
    expect(localFailure('Enter a number').errorReportId).toBeNull()
  })

  it('keep the diagnostics and the id together', () => {
    const failure = apiFailureWithDiagnosticsOf({
      response: {
        status: 500,
        data: {
          detail: 'foreign key violation',
          exception_class_name: 'sqlalchemy.exc.IntegrityError',
          stack_trace: null,
          error_report_id: REPORT_ID,
        },
      },
    })
    expect(failure).toEqual({
      message: 'sqlalchemy.exc.IntegrityError: foreign key violation',
      errorReportId: REPORT_ID,
    })
  })
})

describe('ApiFailureMessage', () => {
  function mountMessage(err: unknown) {
    return mount(ApiFailureMessage, {
      props: { failure: apiFailureOf(err) },
      global: { stubs: { RouterLink: RouterLinkStub } },
    })
  }

  it('shows the sentence, the error report id, and a link that opens the report', () => {
    const wrapper = mountMessage(refusal(403, true))
    expect(wrapper.get('[data-testid="api-failure-message"]').text()).toBe(
      'Inference node host-b refused the change.',
    )
    expect(wrapper.get('[data-testid="api-failure-error-report"]').text()).toContain(
      `Error report ${REPORT_ID}`,
    )
    const link = wrapper.getComponent(RouterLinkStub)
    expect(link.props('to')).toBe(`/error-reports/${REPORT_ID}`)
    expect(link.text()).toBe('Open error report')
  })

  it('names no report when the failure wrote none', () => {
    const wrapper = mountMessage(refusal(422, false))
    expect(wrapper.text()).toBe('Inference node host-b refused the change.')
    expect(wrapper.find('[data-testid="api-failure-error-report"]').exists()).toBe(false)
  })
})
