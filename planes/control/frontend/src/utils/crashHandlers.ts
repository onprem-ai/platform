/**
 * Where the browser's crashes are caught: Vue's error handler (a render, a watcher, a
 * component's event handler), the window's `error` (a script outside Vue) and its
 * `unhandledrejection` (a promise nobody awaited). Each one becomes an error report
 * (`crashReports.ts`) and a toast naming its id; a page whose render failed shows the
 * id in its place too (`PageErrorBoundary.vue`).
 *
 * A repeat of a crash already shown (a render loop) is counted in its report and shows
 * no second toast.
 */
import type { App } from 'vue'
import type { Router } from 'vue-router'
import { toast } from 'vue-sonner'
import { toastBody } from '@/components/ui/sonner/toastBody'
import { errorReportDetailPath } from '@/utils/errorReports'
import { CrashReporter, installConsoleTail, type CrashContext, type ReportedCrash } from '@/utils/crashReports'

export type CrashToastRouter = Pick<Router, 'push' | 'currentRoute'>

/** The page the crash happened on: the router's route, or the browser's own address
 * for a component drawn outside a router (a test, a dialog mounted on its own). */
function routeOf(router: CrashToastRouter | undefined): string {
  return router?.currentRoute?.value?.path ?? window.location.pathname
}

let reporter = new CrashReporter()

/** The reporter the handlers use; a test gives its own. */
export function useCrashReporter(next: CrashReporter): void {
  reporter = next
}

function messageOf(thrown: unknown): string {
  if (thrown instanceof Error) return `${thrown.name}: ${thrown.message}`
  return String(thrown)
}

/** The toast of one crash: what failed, and the report's id with a way to open it once
 * the control plane stored it, or why it could not. */
export function showCrashToast(crash: ReportedCrash, thrown: unknown, router: CrashToastRouter): void {
  const title = 'This page hit an error it did not expect'
  const description = `${messageOf(thrown)}. It is not something you did; reloading the page may help.`
  const saving = 'The error report is still being saved.'
  const toastId = toast.error(title, {
    duration: Infinity,
    ...toastBody(`${description} Error report ${crash.errorReportId} is being saved.`, [
      { label: 'Open error report', primary: true, unavailableReason: saving, onClick: () => undefined },
    ]),
  })
  void crash.stored.then((reason) => {
    const saved = reason === null
    toast.error(title, {
      id: toastId,
      duration: Infinity,
      ...toastBody(
        saved
          ? `${description} Error report ${crash.errorReportId} has been saved in this platform's error report list; nothing is sent anywhere else. Give its id to your support contact.`
          : `${description} No error report could be saved: ${reason}. Reload the page once you are signed in; the failure is in the browser's console under ${crash.errorReportId}.`,
        [
          {
            label: 'Open error report',
            primary: true,
            unavailableReason: saved ? null : 'The error report was not saved, so there is none to open.',
            onClick: () => {
              void router.push(errorReportDetailPath(crash.errorReportId))
            },
          },
        ],
      ),
    })
  })
}

/** Report one crash and show it; answers the reported crash for a caller that shows its
 * id in place (the page boundary). */
export function reportCrash(
  thrown: unknown,
  context: Omit<CrashContext, 'route'>,
  router: CrashToastRouter | undefined,
): ReportedCrash {
  const crash = reporter.report(thrown, { ...context, route: routeOf(router) })
  if (!crash.repeat && router !== undefined) showCrashToast(crash, thrown, router)
  return crash
}

export function installCrashHandlers(app: App, router: CrashToastRouter, target: Window = window): void {
  installConsoleTail()
  const previous = app.config.errorHandler
  app.config.errorHandler = (error, instance, info) => {
    console.error(error)
    reportCrash(error, { stage: info || 'Vue', component: instance?.$options.name ?? instance?.$options.__name ?? null }, router)
    previous?.(error, instance, info)
  }
  target.addEventListener('error', (event: ErrorEvent) => {
    // A resource that failed to load is not an exception; the network panel says why.
    if (event.error === undefined && event.message === '') return
    reportCrash(event.error ?? new Error(event.message), { stage: 'script error' }, router)
  })
  target.addEventListener('unhandledrejection', (event: PromiseRejectionEvent) => {
    reportCrash(event.reason, { stage: 'unhandled promise rejection' }, router)
  })
}
