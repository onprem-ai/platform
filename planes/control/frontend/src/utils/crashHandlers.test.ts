import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createApp, defineComponent, h, nextTick } from 'vue'
import { toast } from 'vue-sonner'
import type { ToastBodyButton } from '@/components/ui/sonner/toastBody'
import { installCrashHandlers, useCrashReporter } from '@/utils/crashHandlers'
import { CrashReporter, type CrashReport } from '@/utils/crashReports'

vi.mock('vue-sonner', () => ({ toast: { error: vi.fn(() => 'toast-1') } }))

const router = {
  push: vi.fn(),
  currentRoute: { value: { path: '/servers' } },
} as unknown as Parameters<typeof installCrashHandlers>[1]

let submitted: CrashReport[]
let reporter: CrashReporter

beforeEach(() => {
  submitted = []
  reporter = new CrashReporter(async (report) => {
    submitted.push(report)
  })
  useCrashReporter(reporter)
  vi.mocked(toast.error).mockClear()
  vi.spyOn(console, 'error').mockImplementation(() => undefined)
})

afterEach(() => {
  vi.restoreAllMocks()
})

function lastToastButtons(): ToastBodyButton[] {
  const options = vi.mocked(toast.error).mock.calls.at(-1)?.[1] as { componentProps: { buttons: ToastBodyButton[]; text: string } }
  return options.componentProps.buttons
}

function lastToastText(): string {
  const options = vi.mocked(toast.error).mock.calls.at(-1)?.[1] as { componentProps: { text: string } }
  return options.componentProps.text
}

describe('the crash handlers', () => {
  it('report an exception in an event handler, with the route, and toast its id', async () => {
    const Clicker = defineComponent({
      name: 'Clicker',
      setup() {
        return () =>
          h('button', {
            onClick: () => {
              throw new Error('___probe___ click failed')
            },
          })
      },
    })
    const host = document.createElement('div')
    const app = createApp(Clicker)
    installCrashHandlers(app, router, window)
    app.mount(host)
    host.querySelector('button')!.click()
    await reporter.settled()
    await nextTick()

    expect(submitted).toHaveLength(1)
    expect(submitted[0].operation).toContain('/servers')
    expect(submitted[0].error_message).toContain('___probe___ click failed')
    expect(lastToastText()).toContain(submitted[0].error_report_id)
    expect(lastToastText()).toContain('has been saved')
    // The link to the report is the toast's one action; it offers no Copy.
    expect(lastToastButtons().map((button) => button.label)).toEqual(['Open error report'])
    const open = lastToastButtons().find((button) => button.label === 'Open error report')!
    expect(open.unavailableReason).toBeNull()
    open.onClick()
    expect(router.push).toHaveBeenCalledWith(expect.stringContaining(submitted[0].error_report_id))
    app.unmount()
  })

  it('report an unhandled promise rejection', async () => {
    const app = createApp(defineComponent({ render: () => h('div') }))
    const target = new EventTarget() as unknown as Window
    installCrashHandlers(app, router, target)
    const event = new Event('unhandledrejection') as Event & { reason: unknown }
    event.reason = new Error('___probe___ nobody awaited this')
    target.dispatchEvent(event)
    await reporter.settled()
    expect(submitted.map((report) => report.operation)).toEqual(['unhandled promise rejection /servers'])
  })

  it('show one toast for a render loop, whose repeats count in the report', async () => {
    const app = createApp(defineComponent({ render: () => h('div') }))
    const target = new EventTarget() as unknown as Window
    installCrashHandlers(app, router, target)
    for (let index = 0; index < 3; index += 1) {
      const event = new Event('unhandledrejection') as Event & { reason: unknown }
      event.reason = new Error('___probe___ again and again')
      target.dispatchEvent(event)
    }
    await reporter.settled()
    // One "being saved" toast and its one update, not one per repeat.
    expect(vi.mocked(toast.error)).toHaveBeenCalledTimes(2)
    expect(submitted.at(-1)?.occurrence_count).toBe(3)
  })

  it('keep Open error report drawn and disabled with the reason when the report was not saved', async () => {
    useCrashReporter(
      new CrashReporter(async () => {
        throw Object.assign(new Error('Request failed with status code 401'), { response: { status: 401 } })
      }),
    )
    const app = createApp(defineComponent({ render: () => h('div') }))
    const target = new EventTarget() as unknown as Window
    installCrashHandlers(app, router, target)
    const event = new Event('unhandledrejection') as Event & { reason: unknown }
    event.reason = new Error('___probe___ signed out')
    target.dispatchEvent(event)
    await vi.waitFor(() => expect(lastToastText()).toContain('No error report could be saved'))
    const open = lastToastButtons().find((button) => button.label === 'Open error report')!
    expect(open.unavailableReason).toContain('not saved')
  })
})
