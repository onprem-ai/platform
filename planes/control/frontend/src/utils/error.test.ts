import type { ToastBodyButton } from '@/components/ui/sonner/toastBody'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { toast } from 'vue-sonner'
import {
  controlPlaneDidNotAnswer,
  formatApiError,
  formatApiErrorWithDiagnostics,
  installFailureToastRouter,
  responseHeaderOf,
  showApiError,
  showFailureToast,
} from '@/utils/error'
import { markErrorReportToastShown } from '@/utils/errorReportToast'

vi.mock('vue-sonner', () => ({ toast: { error: vi.fn(), success: vi.fn() } }))

type ToastOptionsLike = { componentProps?: { text: string; buttons: ToastBodyButton[] } } | undefined

function toastText(options: unknown): string | undefined {
  return (options as ToastOptionsLike)?.componentProps?.text
}

function toastButtons(options: unknown): ToastBodyButton[] {
  return (options as ToastOptionsLike)?.componentProps?.buttons ?? []
}

beforeEach(() => {
  vi.mocked(toast.error).mockReset()
})

describe('formatApiError', () => {
  it('keeps the control plane sentence exactly as it was written', () => {
    expect(formatApiError({
      response: { data: { detail: 'gpu-host-01 is not connected to the control plane' } },
    })).toBe('gpu-host-01 is not connected to the control plane')
  })
})

describe('formatApiError for a response that explained nothing', () => {
  it('names the call and the status instead of axios\'s bare status line', () => {
    const text = formatApiError({
      message: 'Request failed with status code 502',
      config: { method: 'post', url: '/api/v1/inference-nodes/restart' },
      response: { status: 502, data: '<html>Bad Gateway</html>' },
    })
    expect(text).toContain('POST /api/v1/inference-nodes/restart')
    expect(text).toContain('HTTP 502')
    expect(text).toContain('contact support')
  })

  it('says the control plane could not be reached when no response came back', () => {
    const text = formatApiError({
      message: 'Network Error',
      config: { method: 'post', url: '/api/v1/inference-nodes/restart' },
    })
    expect(text).toContain('could not be reached for POST /api/v1/inference-nodes/restart')
    expect(text).toContain('Network Error')
    expect(text).toContain('retry')
  })

  it('keeps the plain fallback for an error that is not an HTTP call', () => {
    expect(formatApiError(new Error('boom'))).toBe('boom')
  })
})

describe('responseHeaderOf', () => {
  it('reads a header of the failed answer, whatever the case of its name', () => {
    const refused = {
      response: { status: 403, data: {}, headers: { 'x-onprem-ai-confirm-identity': 'password' } },
    }
    expect(responseHeaderOf(refused, 'X-Onprem-Ai-Confirm-Identity')).toBe('password')
    expect(
      responseHeaderOf(
        { response: { headers: { 'X-Onprem-Ai-Confirm-Identity': 'recent-sign-in' } } },
        'x-onprem-ai-confirm-identity',
      ),
    ).toBe('recent-sign-in')
  })

  it('answers null, never an invented value, when the header or the answer is missing', () => {
    expect(responseHeaderOf({ response: { status: 403, headers: {} } }, 'X-Onprem-Ai-Confirm-Identity')).toBeNull()
    expect(responseHeaderOf({ response: { status: 403 } }, 'X-Onprem-Ai-Confirm-Identity')).toBeNull()
    expect(responseHeaderOf(new Error('Network Error'), 'X-Onprem-Ai-Confirm-Identity')).toBeNull()
    expect(responseHeaderOf(null, 'X-Onprem-Ai-Confirm-Identity')).toBeNull()
    expect(
      responseHeaderOf({ response: { headers: { 'x-onprem-ai-confirm-identity': '' } } }, 'X-Onprem-Ai-Confirm-Identity'),
    ).toBeNull()
  })
})

describe('formatApiErrorWithDiagnostics', () => {
  it('names the exception class and appends the frames the 500 body carried', () => {
    const text = formatApiErrorWithDiagnostics({
      response: {
        data: {
          detail: 'foreign key violation',
          exception_class_name: 'sqlalchemy.exc.IntegrityError',
          stack_trace: 'File "control_plane/inference_services.py", line 214',
        },
      },
    })
    expect(text).toBe(
      'sqlalchemy.exc.IntegrityError: foreign key violation\n\n'
      + 'File "control_plane/inference_services.py", line 214',
    )
  })

  it('gives the message alone when the caller was not authenticated enough for frames', () => {
    expect(formatApiErrorWithDiagnostics({
      response: {
        data: {
          detail: 'foreign key violation',
          exception_class_name: 'sqlalchemy.exc.IntegrityError',
          stack_trace: null,
        },
      },
    })).toBe('sqlalchemy.exc.IntegrityError: foreign key violation')
  })
})

describe('showApiError', () => {
  it('toasts a failure nothing else has reported, and returns the text', () => {
    expect(showApiError({ response: { data: { detail: 'Timezone is not valid' } } }))
      .toBe('Timezone is not valid')
    expect(toast.error).toHaveBeenCalledTimes(1)
    expect(vi.mocked(toast.error).mock.calls[0][0]).toBe('Timezone is not valid')
  })

  it('stays silent when the interceptor already toasted the error report, and still returns the text', () => {
    const error = { response: { data: { detail: 'foreign key violation' } } }
    markErrorReportToastShown(error)
    expect(showApiError(error)).toBe('foreign key violation')
    expect(toast.error).not.toHaveBeenCalled()
  })
})

describe('showFailureToast', () => {
  const REPORT_ID = '01a0e193-2643-794a-bdfc-eff89004127e'
  const router = { push: vi.fn() }

  beforeEach(() => {
    router.push.mockReset()
    installFailureToastRouter(router)
  })

  it('links the error report a refusal carries: the id is shown, copied, and opens', () => {
    // The live case: a 409 that wrote a report now carries its id beside the sentence.
    const refusal = {
      response: {
        status: 409,
        data: {
          detail: 'Inference node host-b did not confirm the restart in time.',
          error_report_id: REPORT_ID,
        },
      },
    }
    expect(showFailureToast('Could not restart inference node host-b', refusal))
      .toBe('Inference node host-b did not confirm the restart in time.')

    const [title, options] = vi.mocked(toast.error).mock.calls[0]
    expect(title).toBe('Could not restart inference node host-b')
    expect(options?.duration).toBe(Infinity)
    expect(toastText(options)).toContain(REPORT_ID)
    expect(toastButtons(options).map((button) => button.label)).toEqual(['Open error report'])
    toastButtons(options)[0].onClick()
    expect(router.push).toHaveBeenCalledWith(`/error-reports/${REPORT_ID}`)
    // Buttons in the library's own slots would close the toast on click.
    expect(options?.action).toBeUndefined()
    expect(options?.cancel).toBeUndefined()
  })

  it('offers no report link when the failure wrote no report, and invents no id', () => {
    const invalidInput = {
      response: { status: 422, data: { detail: 'Enter an absolute path, then retry.' } },
    }
    showFailureToast('Could not change the directory', invalidInput)
    const options = vi.mocked(toast.error).mock.calls[0][1]
    expect(toastButtons(options)).toEqual([])
    expect(toastText(options)).not.toContain('error report')
  })

  it('does not toast a failure the error report interceptor already showed', () => {
    const failure = {
      response: { status: 500, data: { detail: 'boom', error_report_id: REPORT_ID } },
    }
    markErrorReportToastShown(failure)
    showFailureToast('Could not restart', failure)
    expect(toast.error).not.toHaveBeenCalled()
  })
})

describe('controlPlaneDidNotAnswer', () => {
  it('is true for no response and for an unexplained 502, 503 or 504', () => {
    expect(controlPlaneDidNotAnswer({ message: 'Network Error' })).toBe(true)
    for (const status of [502, 503, 504]) {
      expect(controlPlaneDidNotAnswer({ response: { status, data: '<html>Bad Gateway</html>' } })).toBe(true)
    }
  })

  it('is false for an answer the control plane explained, and for other statuses', () => {
    expect(controlPlaneDidNotAnswer({ response: { status: 502, data: { detail: 'Could not read: refused.' } } }))
      .toBe(false)
    expect(controlPlaneDidNotAnswer({ response: { status: 500, data: '' } })).toBe(false)
    expect(controlPlaneDidNotAnswer({ response: { status: 404, data: '' } })).toBe(false)
  })
})
