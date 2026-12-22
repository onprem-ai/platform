import { toast } from 'vue-sonner'
import { toastBody, type ToastBodyButton } from '@/components/ui/sonner/toastBody'
import {
  errorReportToastWasShown,
  type ErrorReportToastRouter,
} from '@/utils/errorReportToast'
import { errorReportDetailPath } from '@/utils/errorReports'

/** Axios-like error shape used for extracting API error details. `exception_class_name`
 * and `stack_trace` are the diagnostic fields of `ErrorReportResponse` (design section
 * 7.2 step 3); the `error_type`/`traceback` pair they replace no longer exists on the
 * wire.
 */
interface ApiErrorLike {
  config?: {
    method?: string
    url?: string
  }
  response?: {
    status?: number
    data?: {
      detail?: unknown
      exception_class_name?: unknown
      stack_trace?: unknown
      error_report_id?: unknown
    }
    headers?: unknown
  }
  message?: string
}

/** Individual validation error item from FastAPI (array-style detail). */
interface ValidationErrorItem {
  msg?: string
  loc?: (string | number)[]
  type?: string
}

/**
 * Format API error for display.
 * Handles FastAPI validation errors (array of {msg, loc, type}) and standard errors.
 */
export const formatApiError = (err: unknown, fallback = 'An error occurred'): string => {
  const apiErr = err as ApiErrorLike
  const detail = apiErr.response?.data?.detail
  if (Array.isArray(detail)) {
    return detail.map((e: ValidationErrorItem) => e.msg || JSON.stringify(e)).join(', ')
  }
  if (typeof detail === 'object' && detail !== null) {
    const detailObj = detail as Record<string, unknown>
    return (detailObj.msg as string) || (detailObj.message as string) || JSON.stringify(detail)
  }
  if (typeof detail === 'string' && detail !== '') {
    return detail
  }
  return undescribedFailure(apiErr) ?? (apiErr.message || fallback)
}

/**
 * The sentence for a failure whose response explained nothing: a proxy's HTML error page,
 * an empty body, or no response at all. Axios's own "Request failed with status code 502"
 * names neither the call nor what to do, and the operator's report to support would carry
 * nothing to look up; this names the call, what came back, and the next step.
 */
const undescribedFailure = (apiErr: ApiErrorLike): string | null => {
  const method = apiErr.config?.method?.toUpperCase()
  const url = apiErr.config?.url
  if (!method || !url) {
    return null
  }
  const call = `${method} ${url}`
  const status = apiErr.response?.status
  if (status === undefined) {
    return `The control plane could not be reached for ${call}`
      + (apiErr.message ? ` (${apiErr.message})` : '')
      + '. Check that the control plane is running and this browser can reach it, then retry.'
  }
  return `The control plane answered ${call} with HTTP ${status} and no explanation.`
    + ' This is a defect, not something you did: contact support with this message and the time it happened.'
}

/**
 * Whether a failed call never reached a control-plane backend instance: no response at
 * all, or a 502, 503 or 504 with no explanation, which is what the proxy in front of the
 * control plane answers while no instance runs behind it. A page that knows the control
 * plane is restarting (its own software update) waits through this instead of calling
 * it a defect.
 */
export const controlPlaneDidNotAnswer = (err: unknown): boolean => {
  const apiErr = err as ApiErrorLike | null
  const response = apiErr?.response
  if (response === undefined) return true
  const detail = response.data?.detail
  const explained = detail !== undefined && detail !== null && detail !== ''
  return !explained && (response.status === 502 || response.status === 503 || response.status === 504)
}

/**
 * Format an API error for a persistent diagnostic surface.
 *
 * An unexpected failure answers with an `ErrorReportResponse`, which names the Python
 * exception class and carries the stack frames for an authenticated caller. The compact
 * formatter stays suitable for a toast; diagnostic panels use this one so neither field
 * is silently discarded.
 */
export const formatApiErrorWithDiagnostics = (
  err: unknown,
  fallback = 'An error occurred',
): string => {
  const apiErr = err as ApiErrorLike
  const responseData = apiErr.response?.data
  const message = formatApiError(err, fallback)
  const exceptionClassName = responseData?.exception_class_name
  const stackTrace = responseData?.stack_trace
  const typedMessage =
    typeof exceptionClassName === 'string' && exceptionClassName !== ''
      ? `${exceptionClassName}: ${message}`
      : message

  if (typeof stackTrace !== 'string' || stackTrace.trim() === '') {
    return typedMessage
  }
  return `${typedMessage}\n\n${stackTrace}`
}

/**
 * The error report id a failed API call carries, or null when it carries none.
 *
 * The control plane puts it on every answer that wrote a report: a 500, a 409 refusal,
 * an unrouted call. A failure that was not reported (a 422 about the operator's own
 * input, a network error) has none, and nothing is invented in its place.
 */
export const errorReportIdOf = (err: unknown): string | null => {
  const id = (err as ApiErrorLike | null)?.response?.data?.error_report_id
  return typeof id === 'string' && id !== '' ? id : null
}

/**
 * The value of a response header a failed API call carried, or null when the answer
 * has no such header (or there was no answer).
 *
 * For a fact about a refusal that the control plane states beside its sentence, so a
 * page reacts to the fact and never parses the sentence. The name is matched whatever
 * its case: axios keeps response header names in lower case.
 */
export const responseHeaderOf = (err: unknown, name: string): string | null => {
  const headers = (err as ApiErrorLike | null)?.response?.headers
  if (typeof headers !== 'object' || headers === null) return null
  const wanted = name.toLowerCase()
  for (const [key, value] of Object.entries(headers as Record<string, unknown>)) {
    if (key.toLowerCase() === wanted && typeof value === 'string' && value !== '') return value
  }
  return null
}

/**
 * A failure as an inline surface shows it: the sentence, and the error report the
 * answer carried (null when it carried none). `ApiFailureMessage.vue` renders it, with
 * the id and a link that opens the report (DEVELOPMENT.md, UI: a reported failure
 * carries its report wherever it is shown). A failure the page itself found (an input
 * it could not send) is `{ message, errorReportId: null }`: nothing is invented.
 */
export interface ApiFailure {
  message: string
  errorReportId: string | null
}

/** The failure of an API call, for an inline surface: `formatApiError`'s sentence and
 * the error report id. Inline surfaces use this, never `formatApiError` alone, which
 * drops the id. */
export const apiFailureOf = (err: unknown, fallback = 'An error occurred'): ApiFailure => ({
  message: formatApiError(err, fallback),
  errorReportId: errorReportIdOf(err),
})

/** `apiFailureOf` for a persistent diagnostic surface: the sentence of
 * `formatApiErrorWithDiagnostics` (exception class and frames) and the error report id. */
export const apiFailureWithDiagnosticsOf = (
  err: unknown,
  fallback = 'An error occurred',
): ApiFailure => ({
  message: formatApiErrorWithDiagnostics(err, fallback),
  errorReportId: errorReportIdOf(err),
})

/** A failure the page found itself, before or without asking the control plane. */
export const localFailure = (message: string): ApiFailure => ({ message, errorReportId: null })

/**
 * The failure as one line of text, for a sink that can only take a string (a value
 * passed on to a component that renders text, a composable's error string): the
 * sentence, and "(error report <id>)" whenever the answer carried one, so the id
 * survives even where no link can be drawn. A surface that renders the failure itself
 * uses `apiFailureOf` and `ApiFailureMessage.vue`, which also links the report.
 */
export const formatApiErrorWithReport = (err: unknown, fallback = 'An error occurred'): string => {
  const message = formatApiError(err, fallback)
  const errorReportId = errorReportIdOf(err)
  return errorReportId === null ? message : `${message} (error report ${errorReportId})`
}

/**
 * The one error toast for a failed API call: the page's title, the control plane's
 * sentence, and -- whenever the failure was reported -- the error report's id and a
 * way to open it (DEVELOPMENT.md, UI: a reported failure carries its report wherever it
 * is shown). Stays until dismissed, because the sentence is what the operator acts on.
 *
 * Skips the toast when the error report interceptor already showed one for this exact
 * failure (a 500): a second toast would say the same thing twice. Returns the sentence
 * either way, so a caller can also render it inline.
 */
/** The router the failure toast opens reports with: the application's own, installed
 * once at startup (`installFailureToastRouter` in main.ts), like the error report
 * interceptor's. Passed in rather than imported so this module, which every page
 * imports, does not import every page back through the router. */
let failureToastRouter: ErrorReportToastRouter | null = null

export const installFailureToastRouter = (router: ErrorReportToastRouter): void => {
  failureToastRouter = router
}

export const showFailureToast = (
  title: string,
  err: unknown,
  fallback = 'An error occurred',
  options: { toastId?: string | number } = {},
): string => {
  const description = formatApiError(err, fallback)
  if (errorReportToastWasShown(err)) {
    // The loading toast this failure was replacing must not stay spinning.
    if (options.toastId !== undefined) toast.dismiss(options.toastId)
    return description
  }
  const errorReportId = errorReportIdOf(err)
  const buttons: ToastBodyButton[] = []
  if (errorReportId !== null) {
    buttons.push({
      label: 'Open error report',
      primary: true,
      onClick: () => {
        void failureToastRouter?.push(errorReportDetailPath(errorReportId))
      },
    })
  }
  toast.error(title, {
    ...(options.toastId === undefined ? {} : { id: options.toastId }),
    duration: Infinity,
    ...toastBody(
      errorReportId === null ? description : `${description} (error report ${errorReportId})`,
      buttons,
    ),
  })
  return description
}

/**
 * Show an error toast with the formatted API error message, and return that text.
 *
 * An unexpected failure has already been toasted by the error report interceptor in
 * `utils/errorReportToast.ts`, which marks the rejected error; toasting it again would
 * put the same sentence on screen twice, once without the link to the report. The text
 * is returned either way so a caller can also render it inline.
 */
export const showApiError = (err: unknown, fallback = 'An error occurred'): string =>
  showFailureToast(formatApiError(err, fallback), err, fallback)
