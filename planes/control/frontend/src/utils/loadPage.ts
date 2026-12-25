/**
 * Loading the page from the control plane again, which brings the UI of the release that
 * runs now. The two calls live here because a test cannot replace the browser's own
 * `window.location`.
 */
export function reloadPage(): void {
  window.location.reload()
}

export function loadPage(path: string): void {
  window.location.assign(path)
}
