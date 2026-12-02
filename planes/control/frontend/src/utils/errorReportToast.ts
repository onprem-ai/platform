/**
 * The one axios rule that turns an unexpected failure into something an operator can
 * act on.
 *
 * Before error reports, a 500 reached the operator as "Request failed with status code
 * 500" and the reason existed only in the control-plane log. Now every unexpected
 * failure answers with an `ErrorReportResponse`, and this rule turns that into a toast
 * that stays on screen, carries the error code and the complete message, copies both
 * plus the report id, and opens the report page. 4xx handling is untouched: a refusal
 * already carries a readable sentence and is the page's business, not this rule's.
 *
 * It lives in its own module rather than inline in `main.ts` so it can be tested; the
 * only thing `main.ts` does is install it on the shared axios instance.
 */
import type { AxiosInstance } from 'axios'
import type { Router } from 'vue-router'
import { toast } from 'vue-sonner'
import type { ErrorDetailView } from '@/stores/liveStats'
import { toastBody } from '@/components/ui/sonner/toastBody'
import { errorReportDetailPath } from '@/utils/errorReports'

/** The only member of `Router` this rule needs. Typed narrowly, rather than as the
 * full `vue-router` `Router`, so a test double only has to provide `push` -- the same
 * shape the fixture-style `{ push: vi.fn() }` router used across this frontend's
 * component tests already has.
 */
export type ErrorReportToastRouter = Pick<Router, 'push'>

/** The body of a 500 (design section 7.2 step 3). `detail` repeats `error.message`
 * so `formatApiError` keeps working for every page written before error reports;
 * `stack_trace` holds the frames without locals and is null for an anonymous caller.
 */
export interface ErrorReportResponse {
  error_report_id: string
  occurred_at: string
  domain: string
  operation: string
  error: ErrorDetailView
  exception_class_name: string
  stack_trace: string | null
  detail: string
}

/** The mark the interceptor leaves on the rejected error so `showApiError` does not
 * toast the same failure a second time. Nothing else reads it.
 */
interface ErrorReportToastMarker {
  errorReportToastShown?: boolean
}

/** The error report body of a rejected request, or null when the response is not one
 * -- a refusal, a network error, anything from before this contract.
 */
export function errorReportResponseOf(error: unknown): ErrorReportResponse | null {
  const data = (error as { response?: { data?: unknown } } | null)?.response?.data
  if (typeof data !== 'object' || data === null) return null
  const candidate = data as Partial<ErrorReportResponse>
  if (typeof candidate.error_report_id !== 'string' || candidate.error_report_id === '') {
    return null
  }
  if (typeof candidate.error !== 'object' || candidate.error === null) return null
  return candidate as ErrorReportResponse
}

/** Code and complete message. Never shortened: the whole point of the design is that
 * the reason reaches the person looking at the screen.
 */
export function errorReportToastDescription(body: ErrorReportResponse): string {
  return `${body.error.code}: ${body.error.message}`
}

export function markErrorReportToastShown(error: unknown): void {
  if (typeof error === 'object' && error !== null) {
    ;(error as ErrorReportToastMarker).errorReportToastShown = true
  }
}

export function errorReportToastWasShown(error: unknown): boolean {
  return (error as ErrorReportToastMarker | null)?.errorReportToastShown === true
}

/**
 * The persistent toast itself: the message, and "Open error report" below it. The link
 * leaves the toast open; only its close button closes it. The message stays selectable
 * for an operator who wants to copy it.
 */
export function showErrorReportToast(body: ErrorReportResponse, router: ErrorReportToastRouter): void {
  toast.error(`${body.operation} failed`, {
    duration: Infinity,
    ...toastBody(errorReportToastDescription(body), [
      {
        label: 'Open error report',
        primary: true,
        onClick: () => {
          void router.push(errorReportDetailPath(body.error_report_id))
        },
      },
    ]),
  })
}

export function installErrorReportToastInterceptor(
  client: AxiosInstance,
  router: ErrorReportToastRouter,
): void {
  client.interceptors.response.use(
    (response) => response,
    (error: unknown) => {
      const body = errorReportResponseOf(error)
      if (body !== null) {
        // Marked before the toast so a synchronous handler further down the chain
        // already sees it.
        markErrorReportToastShown(error)
        showErrorReportToast(body, router)
      }
      return Promise.reject(error)
    },
  )
}
