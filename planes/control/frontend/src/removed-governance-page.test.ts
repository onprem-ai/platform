import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'

// The Governance & Compliance page was a table of compliance-control claims
// hardcoded in the browser: static rows the panel rendered from its own
// sources, describing tooling this control plane does not deploy. The panel
// renders what the control plane sends; it does not carry static assurance
// tables of its own. The page is deleted rather than kept, and if governance
// coverage ever becomes a panel capability it arrives as control-plane data
// a page renders. This test keeps the page gone, the same pin the retired
// KServe surface carries.
//
// dirname(fileURLToPath(import.meta.url)) rather than fileURLToPath(new URL('.', ...)):
// under this repo's happy-dom test environment, the global URL constructor resolves a
// relative URL against the document's http://localhost location instead of the given
// file: base, so the two-argument form silently produces the wrong directory.
const SOURCE_ROOT = dirname(fileURLToPath(import.meta.url))

const RETIRED_FILES = [
  'pages/GovernancePage.vue',
]

const RETIRED_NAMES = [
  'GovernancePage',
  'Governance',
  'governance',
]

function sourceFiles(directory: string): string[] {
  return readdirSync(directory).flatMap((entry) => {
    const path = join(directory, entry)
    if (statSync(path).isDirectory()) return sourceFiles(path)
    return /\.(ts|vue)$/.test(entry) ? [path] : []
  })
}

describe('the removed Governance & Compliance page', () => {
  it('is gone from the tree', () => {
    for (const file of RETIRED_FILES) {
      expect(existsSync(join(SOURCE_ROOT, file)), `${file} still exists`).toBe(false)
    }
  })

  it('is referenced by nothing that is left', () => {
    // A retired name must not appear as an identifier/import-path token. Matched
    // at an identifier boundary (not merely as a substring), the same boundary
    // form the retired KServe surface's pin uses, so a longer name that merely
    // contains one of these (say a future `governanceSettings`) still trips
    // only when it starts with the retired token itself.
    const offenders: string[] = []
    for (const path of sourceFiles(SOURCE_ROOT)) {
      if (path.endsWith('removed-governance-page.test.ts')) continue
      const source = readFileSync(path, 'utf8')
      for (const name of RETIRED_NAMES) {
        const boundaryPattern = new RegExp(`(?<![A-Za-z0-9_])${name}`)
        if (boundaryPattern.test(source)) offenders.push(`${path} mentions ${name}`)
      }
    }
    expect(offenders).toEqual([])
  })
})
