/**
 * A browser stack in the page's own source: `index-_feKbQhU.js:1:48213` becomes
 * `src/components/NodeCards.vue:212:9`.
 *
 * A browser's `error.stack` names the built, minified files; only its developer tools
 * apply source maps. The build ships a map beside every file (vite.config.js,
 * `build.sourcemap`), so a crash report fetches the maps its stack names and rewrites
 * each frame before it is sent: the report then reads like the source, for support and
 * for the customer's own administrators. The way error tracking tools translate a
 * browser stack.
 *
 * A frame whose map cannot be loaded or has no position for it keeps its built
 * position, and the reason a map could not be loaded is listed under the stack; the
 * report carries the stack as the browser gave it too.
 */
import { TraceMap, originalPositionFor } from '@jridgewell/trace-mapping'

/** A script's map, or the reason there is none. */
type LoadedMap = { map: TraceMap } | { reason: string }

/** The maps of one page load, by script URL: a crash loop fetches each map once. */
const mapsByScript = new Map<string, Promise<LoadedMap>>()

export type FetchText = (url: string) => Promise<string | null>

const fetchText: FetchText = async (url) => {
  const response = await fetch(url, { credentials: 'same-origin' })
  return response.ok ? await response.text() : null
}

/** One frame's script URL, line and column, in Chrome's and Firefox's spellings. */
const FRAME = /(https?:\/\/[^\s)]+?):(\d+):(\d+)/

async function mapOf(scriptUrl: string, fetchFile: FetchText): Promise<LoadedMap> {
  let loaded = mapsByScript.get(scriptUrl)
  if (loaded === undefined) {
    loaded = (async (): Promise<LoadedMap> => {
      try {
        const script = await fetchFile(scriptUrl)
        if (script === null) return { reason: `${scriptUrl} could not be fetched` }
        const named = /\/\/# sourceMappingURL=(\S+)\s*$/.exec(script)
        if (named === null) return { reason: `${scriptUrl} names no source map` }
        const mapUrl = new URL(named[1], scriptUrl).toString()
        const text = await fetchFile(mapUrl)
        if (text === null) return { reason: `${mapUrl} could not be fetched` }
        return { map: new TraceMap(text, mapUrl) }
      } catch (error) {
        return {
          reason: `the source map of ${scriptUrl} could not be read (${error instanceof Error ? `${error.name}: ${error.message}` : String(error)})`,
        }
      }
    })()
    mapsByScript.set(scriptUrl, loaded)
  }
  return loaded
}

/** A source path as the reader knows it: `src/...` rather than the map's relative or
 * absolute spelling. */
function readable(source: string): string {
  const index = source.lastIndexOf('/src/')
  if (index >= 0) return source.slice(index + 1)
  return source.replace(/^(\.\.\/)+/, '')
}

/** The stack with every frame the maps know rewritten to its source position, and
 * the reason for each script whose map could not be used. */
export async function sourceMappedStack(stack: string, fetchFile: FetchText = fetchText): Promise<string> {
  const reasons = new Set<string>()
  const mapped = await Promise.all(
    stack.split('\n').map(async (line) => {
      const match = FRAME.exec(line)
      if (match === null) return line
      const [whole, scriptUrl, lineText, columnText] = match
      const loaded = await mapOf(scriptUrl, fetchFile)
      if ('reason' in loaded) {
        reasons.add(loaded.reason)
        return line
      }
      const position = originalPositionFor(loaded.map, { line: Number(lineText), column: Number(columnText) - 1 })
      if (position.source === null || position.line === null) return line
      return line.replace(whole, `${readable(position.source)}:${position.line}:${(position.column ?? 0) + 1}`)
    }),
  )
  if (reasons.size === 0) return mapped.join('\n')
  return [...mapped, '', 'Frames left as the browser gave them, because:', ...[...reasons].map((reason) => `- ${reason}`)].join('\n')
}

/** Forget the fetched maps (a test, or a page that was updated in place). */
export function forgetSourceMaps(): void {
  mapsByScript.clear()
}
