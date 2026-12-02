/**
 * Hot module replacement in development uses the page's own origin.
 *
 * The browser reaches the Vite dev server only through the edge proxy's control plane
 * port, and that port is published under any number (CONTROL_PLANE_PORT), or served
 * behind a gateway on yet another one (443). Vite's client opens its websocket on the
 * page's own port and scheme only when the configuration names neither; a pinned
 * `clientPort`, `port` or `protocol` sends the websocket to that one port for every
 * address, and hot reload fails everywhere else.
 */

import { resolve } from 'node:path'
import { loadConfigFromFile } from 'vite'
import { describe, expect, it } from 'vitest'

describe('the Vite dev server hot module replacement', () => {
  it('pins no websocket port or scheme, so the browser uses the page origin', async () => {
    // Loaded the way Vite loads it, from the working directory: under the test
    // environment the module URL is virtual, and the suite always runs from the
    // frontend root.
    const loaded = await loadConfigFromFile(
      { command: 'serve', mode: 'development' },
      resolve(process.cwd(), 'vite.config.js'),
    )
    expect(loaded).not.toBeNull()
    const hmr = loaded?.config.server?.hmr
    const hmrOptions = typeof hmr === 'object' ? hmr : {}
    expect(hmrOptions).not.toHaveProperty('clientPort')
    expect(hmrOptions).not.toHaveProperty('port')
    expect(hmrOptions).not.toHaveProperty('protocol')
    expect(hmrOptions).not.toHaveProperty('host')
    expect(hmr).not.toBe(false)
  })
})
