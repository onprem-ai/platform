/**
 * The edge proxy's control plane port forwards the control plane's endpoints and never
 * one of the application's own page routes.
 *
 * In production and in development alike, the browser opens the edge proxy
 * (planes/control/frontend/edge/nginx.conf). It passes /api/, /mcp, /mcp/flat and /socket.io/ to
 * the control plane and everything else to the UI. A location that merely matched a
 * prefix would also forward the /apis and /mcp-access pages to the control plane, and
 * reloading such a page would answer with the control plane's `{"detail":"Not Found"}`
 * instead of the app. Locations are therefore anchored to whole path segments, and
 * every route the router declares is checked against every one of them.
 *
 * The configuration is read as text: the invariant under test is the location
 * spelling, and the gate planes/control/frontend/edge/test-edge.sh runs the real nginx.
 */

import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { describe, expect, it } from 'vitest'

// Resolved from the working directory rather than import.meta.url: under the test
// environment the module URL is virtual, and the suite always runs from the frontend
// root.
const edgeText = readFileSync(resolve(process.cwd(), 'edge/nginx.conf'), 'utf-8')

/** The control plane port's server block. */
function controlPlaneServer(): string {
  const start = edgeText.indexOf('listen 3443 ssl;')
  expect(start).toBeGreaterThan(-1)
  const end = edgeText.indexOf('include /etc/nginx/edge/control-plane-ui.conf;', start)
  expect(end).toBeGreaterThan(start)
  return edgeText.slice(start, end)
}

interface EdgeLocation {
  modifier: string
  path: string
}

/** Every location the control plane port sends to the control plane. */
function controlPlaneLocations(): EdgeLocation[] {
  return [...controlPlaneServer().matchAll(/location\s+(=|\^~)\s+(\S+)\s*{/g)].map(
    (match) => ({ modifier: match[1], path: match[2] }),
  )
}

function matches(location: EdgeLocation, path: string): boolean {
  return location.modifier === '=' ? path === location.path : path.startsWith(location.path)
}

describe('the edge proxy\'s control plane port', () => {
  it('forwards API calls under /api/ and only under /api/', () => {
    const api = controlPlaneLocations().find((location) => location.path === '/api/')!
    expect(api).toBeDefined()
    expect(matches(api, '/api/auth/me')).toBe(true)
    expect(matches(api, '/api/v1/model-catalog/deploy-profiles/list')).toBe(true)
    expect(matches(api, '/apis')).toBe(false)
  })

  it('passes the browser\'s Host through to the control plane', () => {
    // The control plane builds the addresses it shows operators from the Host header.
    expect(edgeText).toMatch(/proxy_set_header Host \$http_host;/)
  })

  it('forwards exactly the MCP paths and nothing that merely starts with /mcp', () => {
    const mcp = controlPlaneLocations().filter((location) => location.path.startsWith('/mcp'))
    // Exact locations only: the two views, and their spellings with a trailing slash,
    // which the control plane answers with a 404 naming the right path.
    expect(mcp).toEqual([
      { modifier: '=', path: '/mcp' },
      { modifier: '=', path: '/mcp/flat' },
      { modifier: '=', path: '/mcp/' },
      { modifier: '=', path: '/mcp/flat/' },
    ])
    const forwarded = (path: string) => mcp.some((location) => matches(location, path))
    expect(forwarded('/mcp')).toBe(true)
    expect(forwarded('/mcp/flat')).toBe(true)
    expect(forwarded('/mcp/')).toBe(true)
    expect(forwarded('/mcp/flat/')).toBe(true)
    expect(forwarded('/mcp/anything')).toBe(false)
    expect(forwarded('/mcp-access')).toBe(false)
  })

  it('passes the MCP paths on as they are, with no redirect of its own', () => {
    // A redirect would be a second spelling of the endpoint, and many MCP clients do
    // not follow one for a POST.
    const mcpBlocks = [
      ...controlPlaneServer().matchAll(/location\s+=\s+\/mcp(?:\/flat)?\/?\s*{([^}]*)}/g),
    ]
    expect(mcpBlocks).toHaveLength(4)
    for (const block of mcpBlocks) {
      expect(block[1]).toMatch(/proxy_pass \$control_plane;/)
      expect(block[1]).not.toMatch(/\b(return|rewrite|proxy_redirect)\b/)
    }
  })

  it('no control plane location swallows any page route of the application', () => {
    const routePaths = pageRoutePaths()
    expect(routePaths).toContain('/apis')
    expect(routePaths).toContain('/mcp-access')
    for (const location of controlPlaneLocations()) {
      for (const routePath of routePaths) {
        expect(
          matches(location, routePath),
          `the location ${location.path} swallows the page route ${routePath}`,
        ).toBe(false)
      }
    }
  })
})

/** Every static page path the router declares (parameters cut at the first ':'). */
function pageRoutePaths(): string[] {
  const routerText = readFileSync(resolve(process.cwd(), 'src/router/index.ts'), 'utf-8')
  const paths = [...routerText.matchAll(/path:\s*'([^']+)'/g)].map((match) =>
    match[1].split('/:')[0],
  )
  return [...new Set(paths)].filter((path) => path !== '/')
}
