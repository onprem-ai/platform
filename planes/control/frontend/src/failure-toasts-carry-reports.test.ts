import { readFileSync, readdirSync, statSync } from 'node:fs'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'

// DEVELOPMENT.md, UI: a failure the control plane reported carries its error report
// wherever it is shown. A toast built by hand from an API error --
// `toast.error(title, { description: formatApiError(err) })` -- shows the sentence and
// drops the report id the answer carried, so the operator has nothing to open. Every
// such toast goes through `showFailureToast`, which adds the id and the link whenever
// there is one. This test keeps a hand-built API failure toast from coming back.
//
// dirname(fileURLToPath(import.meta.url)): see removed-kserve-surface.test.ts for why
// not the two-argument URL form under happy-dom.
const SOURCE_ROOT = dirname(fileURLToPath(import.meta.url))

// `toast.error(` whose arguments format an API error: the one pattern that drops the id.
const HAND_BUILT_API_FAILURE_TOAST = /toast\.error\([^;]*?formatApiError(?:WithDiagnostics)?\(/s

function sourceFiles(directory: string): string[] {
  return readdirSync(directory).flatMap((name) => {
    const path = join(directory, name)
    if (statSync(path).isDirectory()) return sourceFiles(path)
    if (!/\.(vue|ts)$/.test(name) || name.endsWith('.test.ts')) return []
    return [path]
  })
}

describe('API failure toasts', () => {
  it('go through showFailureToast, which carries the error report link', () => {
    const offenders = sourceFiles(SOURCE_ROOT)
      .filter((path) => HAND_BUILT_API_FAILURE_TOAST.test(readFileSync(path, 'utf8')))
      .map((path) => relative(SOURCE_ROOT, path))
    expect(offenders).toEqual([])
  })

  it('recognises the pattern it guards against', () => {
    // Pinned so a regex edit cannot quietly make the scan above vacuous.
    expect(HAND_BUILT_API_FAILURE_TOAST.test(
      "toast.error('Could not revoke', { description: formatApiError(error) })",
    )).toBe(true)
    expect(HAND_BUILT_API_FAILURE_TOAST.test(
      "showFailureToast('Could not revoke', error)",
    )).toBe(false)
  })
})
