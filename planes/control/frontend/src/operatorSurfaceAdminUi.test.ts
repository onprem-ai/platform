/**
 * The Admin UI column of the operator surface table stays true.
 *
 * A control plane route declares `**admin_ui()` in its decorator when the pages call
 * it (planes/control/backend/control_plane/admin_ui.py); the MCP access page shows the
 * declaration in its operator surface table. Only this side can see which routes the
 * pages call, so this test holds the two together:
 *
 * - every route the pages call declares `admin_ui()`, and
 * - every route that declares it is called by a page, and
 * - every control plane route the pages call is served at all, apart from the
 *   calls docs/proposals/flagged-gaps.md lists as not yet served -- a list that may
 *   only shrink.
 *
 * Both sides are read as source text: the backend's route decorators (each router's
 * literal prefix plus each decorator's literal method and path) and the frontend's
 * request calls (literal paths, and `${CONSTANT}/tail` paths whose constant is a
 * literal). A path built any other way fails the test by name, so a new spelling is
 * taught here rather than slipping past.
 */

import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join, relative, resolve } from 'node:path'
import { describe, expect, it } from 'vitest'

const FRONTEND_SOURCE = resolve(process.cwd(), 'src')
const BACKEND_SOURCE = resolve(process.cwd(), '../backend/control_plane')

type Operation = `${'GET' | 'POST' | 'PUT' | 'DELETE'} ${string}`

function filesUnder(root: string, extensions: string[]): string[] {
  const files: string[] = []
  for (const entry of readdirSync(root)) {
    if (entry === '__pycache__' || entry === 'node_modules') continue
    const path = join(root, entry)
    if (statSync(path).isDirectory()) files.push(...filesUnder(path, extensions))
    else if (extensions.some((extension) => entry.endsWith(extension))) files.push(path)
  }
  return files
}

function withoutComments(source: string): string {
  return source
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/(^|[^:'"`\w])\/\/[^\n]*/g, '$1')
}

interface BackendRoute {
  operation: Operation
  adminUi: boolean
}

/** Every route the backend's routers declare, from their decorators. */
function backendRoutes(): BackendRoute[] {
  const routes: BackendRoute[] = []
  for (const file of filesUnder(BACKEND_SOURCE, ['.py'])) {
    const source = readFileSync(file, 'utf-8')
    const prefixes = new Map<string, string>()
    for (const match of source.matchAll(/^(\w+)\s*=\s*APIRouter\(\s*prefix="([^"]*)"/gm)) {
      prefixes.set(match[1], match[2])
    }
    for (const match of source.matchAll(/^@(\w+)\.(get|post|put|delete)\(\s*"([^"]*)"([\s\S]*?)\n(?:async )?def /gm)) {
      const [, routerName, method, path, rest] = match
      const prefix = routerName === 'fastapi_app' ? '' : prefixes.get(routerName)
      if (prefix === undefined) continue
      routes.push({
        operation: `${method.toUpperCase()} ${prefix}${path}` as Operation,
        adminUi: /\*\*admin_ui\(/.test(rest),
      })
    }
  }
  return routes
}

/** Every control plane operation the pages call. */
function frontendCalls(): { operations: Set<Operation>; unresolved: string[] } {
  const files = filesUnder(FRONTEND_SOURCE, ['.ts', '.vue']).filter(
    (file) => !file.endsWith('.test.ts'),
  )
  const texts = new Map(files.map((file) => [file, withoutComments(readFileSync(file, 'utf-8'))]))
  const constantPattern = /\bconst\s+([A-Z][A-Z0-9_]*)\s*=\s*['"`](\/api[^'"`$]*)['"`]/g
  const exportedConstants = new Map<string, string>()
  const fileConstants = new Map<string, Map<string, string>>()
  for (const [file, text] of texts) {
    const own = new Map<string, string>()
    for (const match of text.matchAll(constantPattern)) own.set(match[1], match[2])
    fileConstants.set(file, own)
    for (const match of text.matchAll(/export\s+const\s+([A-Z][A-Z0-9_]*)\s*=\s*['"`](\/api[^'"`$]*)['"`]/g)) {
      exportedConstants.set(match[1], match[2])
    }
  }
  const operations = new Set<Operation>()
  const unresolved: string[] = []
  for (const [file, text] of texts) {
    // A constant is the file's own, else the one another module exports.
    const constantOf = (name: string): string | undefined =>
      fileConstants.get(file)!.get(name) ?? exportedConstants.get(name)
    /** A path expression's value: a literal, a constant, or `${CONSTANT}/tail`. */
    const pathOf = (expression: string): string | undefined => {
      if (/^[A-Z][A-Z0-9_]*$/.test(expression)) return constantOf(expression)
      const body = expression.slice(1, -1)
      const templated = body.match(/^\$\{([A-Z][A-Z0-9_]*)\}(\/[^$?]*)?(?:\?.*)?$/)
      if (templated) {
        const base = constantOf(templated[1])
        return base === undefined ? undefined : base + (templated[2] ?? '')
      }
      return body.includes('${') ? undefined : body.split('?')[0]
    }
    // Local path variables: `const path = `${CONSTANT}/list``.
    const locals = new Map<string, string>()
    for (const match of text.matchAll(/\bconst\s+([a-z]\w*)\s*=\s*(`[^`]*`|'[^']*')/g)) {
      const value = pathOf(match[2])
      if (value?.startsWith('/api/')) locals.set(match[1], value)
    }
    const callPattern =
      /axios\.(get|post|put|delete)(?:<[^()]*?>)?\(\s*(`[^`]*`|'[^']*'|"[^"]*"|[A-Za-z_]\w*)/g
    for (const match of text.matchAll(callPattern)) {
      const method = match[1].toUpperCase()
      const argument = match[2]
      const path = /^[a-z]\w*$/.test(argument) ? locals.get(argument) : pathOf(argument)
      if (path === undefined) {
        if (!/^[a-z]\w*$/.test(argument) || argument === 'path') {
          unresolved.push(`${relative(FRONTEND_SOURCE, file)}: ${method} ${argument}`)
        }
        continue
      }
      if (path.startsWith('/api/')) operations.add(`${method} ${path}` as Operation)
    }
    // A link to a control plane path is a GET the browser makes itself.
    for (const match of text.matchAll(/\bhref="(\/api\/[^"?#]*)"/g)) {
      operations.add(`GET ${match[1]}` as Operation)
    }
    // A download link is a GET the browser makes itself (`/download` or `/download-<what>`).
    for (const match of text.matchAll(/\$\{([A-Z][A-Z0-9_]*)\}(\/download(?:-[a-z-]+)?)(?![\w-])/g)) {
      const base = constantOf(match[1])
      if (base !== undefined) operations.add(`GET ${base}${match[2]}` as Operation)
    }
  }
  return { operations, unresolved }
}

/** The routes a page loads from a URL the control plane gives in an answer, never
 * from a path the page names: the page cannot be read for them, so they are listed.
 * The deploy profile's logo (display.logo_url) is drawn by an <img>. */
const CALLED_THROUGH_URLS_THE_CONTROL_PLANE_GIVES: ReadonlySet<Operation> = new Set<Operation>([
  'GET /api/v1/model-catalog/deploy-profiles/read-logo',
])

describe('the Admin UI column of the operator surface table', () => {
  const routes = backendRoutes()
  const served = new Set(routes.map((route) => route.operation))
  const declared = new Set(routes.filter((route) => route.adminUi).map((route) => route.operation))
  const { operations: calledByPath, unresolved } = frontendCalls()
  const called = new Set([...calledByPath, ...CALLED_THROUGH_URLS_THE_CONTROL_PLANE_GIVES])

  it('lists only served admin UI routes as called through URLs the control plane gives', () => {
    expect([...CALLED_THROUGH_URLS_THE_CONTROL_PLANE_GIVES].filter((operation) => !declared.has(operation)))
      .toEqual([])
  })

  it('reads both sides', () => {
    expect(served.size).toBeGreaterThan(80)
    expect(declared.size).toBeGreaterThan(80)
    expect(called.size).toBeGreaterThan(50)
    expect(unresolved, 'request paths this test cannot read; teach it the spelling').toEqual([])
  })

  it('every route a page calls declares admin_ui()', () => {
    const undeclared = [...called].filter((operation) => served.has(operation) && !declared.has(operation))
    expect(undeclared.sort()).toEqual([])
  })

  it('every route a page calls is served', () => {
    const unserved = [...called].filter((operation) => !served.has(operation)).sort()
    expect(unserved).toEqual([])
  })

  it('every route that declares admin_ui() is called by a page', () => {
    const uncalled = [...declared].filter((operation) => !called.has(operation))
    expect(uncalled.sort()).toEqual([])
  })
})
