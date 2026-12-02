import { beforeEach, describe, expect, it, vi } from 'vitest'
import { toast } from 'vue-sonner'
import type { ToastBodyButton } from '@/components/ui/sonner/toastBody'
import {
  errorReportResponseOf,
  errorReportToastWasShown,
  installErrorReportToastInterceptor,
  showErrorReportToast,
} from '@/utils/errorReportToast'
import { ERROR_REPORT_ID } from '@/testing/errorReportFixture'

vi.mock('vue-sonner', () => ({ toast: { error: vi.fn(), success: vi.fn() } }))

type ToastOptionsLike = { componentProps?: { text: string; buttons: ToastBodyButton[] } } | undefined

function toastText(options: unknown): string | undefined {
  return (options as ToastOptionsLike)?.componentProps?.text
}

function toastButtons(options: unknown): ToastBodyButton[] {
  return (options as ToastOptionsLike)?.componentProps?.buttons ?? []
}

function toastButton(options: unknown, label: string): ToastBodyButton {
  const button = toastButtons(options).find((candidate) => candidate.label === label)
  if (button === undefined) throw new Error(`The toast has no ${label} button`)
  return button
}

const MESSAGE =
  'insert or update on table "inference_service_replicas" violates foreign key constraint\n'
  + 'DETAIL:  Key (inference_service_id)=(service-1) is not present.'

function errorReportBody() {
  return {
    error_report_id: ERROR_REPORT_ID,
    occurred_at: '2026-09-06T09:05:00Z',
    domain: 'inference-services',
    operation: 'POST /api/v1/inference-services/deploy',
    error: {
      code: 'unexpected-exception',
      message: MESSAGE,
      retryable: false,
      context: {},
    },
    exception_class_name: 'sqlalchemy.exc.IntegrityError',
    stack_trace: 'File "control_plane/inference_services.py", line 214',
    detail: MESSAGE,
  }
}

function axiosErrorWith(data: unknown, status = 500) {
  return { message: `Request failed with status code ${status}`, response: { status, data } }
}

/** The smallest thing that behaves like the axios default instance for this rule. */
function fakeAxios() {
  let onRejected: ((error: unknown) => unknown) | null = null
  return {
    client: {
      interceptors: {
        response: {
          use(_onFulfilled: unknown, rejected: (error: unknown) => unknown) {
            onRejected = rejected
          },
        },
      },
    },
    reject: (error: unknown) => onRejected?.(error),
  }
}

const router = { push: vi.fn() }

beforeEach(() => {
  vi.mocked(toast.error).mockReset()
  router.push.mockReset()
})

describe('errorReportResponseOf', () => {
  it('recognises a 500 body that carries an error report', () => {
    const body = errorReportResponseOf(axiosErrorWith(errorReportBody()))
    expect(body?.error_report_id).toBe(ERROR_REPORT_ID)
    expect(body?.error.code).toBe('unexpected-exception')
  })

  it('leaves a refusal that carries only a sentence alone', () => {
    expect(errorReportResponseOf(axiosErrorWith(
      { detail: 'This model is already deployed on gpu-host-01' }, 409,
    ))).toBeNull()
    expect(errorReportResponseOf(new Error('Network Error'))).toBeNull()
  })
})

describe('showErrorReportToast', () => {
  it('stays on screen with the code and the complete message', () => {
    showErrorReportToast(errorReportBody(), router)
    const [title, options] = vi.mocked(toast.error).mock.calls[0]
    expect(title).toBe('POST /api/v1/inference-services/deploy failed')
    expect(options?.duration).toBe(Infinity)
    expect(toastText(options)).toBe(`unexpected-exception: ${MESSAGE}`)
  })

  it('offers its buttons in the toast\'s own row, none of them in the library slots that close it', () => {
    showErrorReportToast(errorReportBody(), router)
    const options = vi.mocked(toast.error).mock.calls[0][1]
    expect(options?.action).toBeUndefined()
    expect(options?.cancel).toBeUndefined()
    expect(toastButtons(options).map((button) => button.label)).toEqual(['Open error report'])
  })

  it('opens the error report the control plane wrote', () => {
    showErrorReportToast(errorReportBody(), router)
    const options = vi.mocked(toast.error).mock.calls[0][1]
    toastButton(options, 'Open error report').onClick()
    expect(router.push).toHaveBeenCalledWith(`/error-reports/${ERROR_REPORT_ID}`)
  })
})

describe('installErrorReportToastInterceptor', () => {
  it('toasts an error report, marks the error and rejects it unchanged', async () => {
    const axiosLike = fakeAxios()
    installErrorReportToastInterceptor(
      axiosLike.client as never,
      router as never,
    )
    const error = axiosErrorWith(errorReportBody())
    await expect(axiosLike.reject(error)).rejects.toBe(error)
    expect(toast.error).toHaveBeenCalledTimes(1)
    expect(errorReportToastWasShown(error)).toBe(true)
  })

  it('toasts the error report of a call no route served, whatever its 404 status', async () => {
    const axiosLike = fakeAxios()
    installErrorReportToastInterceptor(axiosLike.client as never, router as never)
    const body = {
      ...errorReportBody(),
      operation: 'POST /api/v1/inference-nodes/restart',
      exception_class_name: 'starlette.exceptions.HTTPException',
      stack_trace: null,
    }
    const error = axiosErrorWith(body, 404)
    await expect(axiosLike.reject(error)).rejects.toBe(error)
    expect(toast.error).toHaveBeenCalledTimes(1)
    expect(errorReportToastWasShown(error)).toBe(true)
  })

  it('says nothing about a refusal, and marks nothing', async () => {
    const axiosLike = fakeAxios()
    installErrorReportToastInterceptor(axiosLike.client as never, router as never)
    const error = axiosErrorWith({ detail: 'Already deployed' }, 409)
    await expect(axiosLike.reject(error)).rejects.toBe(error)
    expect(toast.error).not.toHaveBeenCalled()
    expect(errorReportToastWasShown(error)).toBe(false)
  })
})
