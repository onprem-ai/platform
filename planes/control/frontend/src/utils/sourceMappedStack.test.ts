import { beforeEach, describe, expect, it } from 'vitest'
import { GenMapping, addMapping, toEncodedMap } from '@jridgewell/gen-mapping'
import { forgetSourceMaps, sourceMappedStack } from '@/utils/sourceMappedStack'
import { topFrame, withSourceStack, buildCrashReport } from '@/utils/crashReports'

const SCRIPT = 'http://127.0.0.1:3443/assets/index-___probe___.js'

/** A built script whose line 1, column 48213 came from NodeCards.vue line 212. */
function servedFiles(): Record<string, string> {
  const map = new GenMapping({ file: 'index-___probe___.js' })
  addMapping(map, {
    generated: { line: 1, column: 48212 },
    original: { line: 212, column: 8 },
    source: '../../src/components/NodeCards.vue',
  })
  return {
    [SCRIPT]: 'built();\n//# sourceMappingURL=index-___probe___.js.map',
    [`${SCRIPT}.map`]: JSON.stringify(toEncodedMap(map)),
  }
}

function fetching(files: Record<string, string>) {
  const fetched: string[] = []
  const fetchFile = async (url: string) => {
    fetched.push(url)
    return files[url] ?? null
  }
  return { fetchFile, fetched }
}

const BUILT_STACK = [
  "TypeError: Cannot read properties of undefined (reading 'gpus')",
  `    at Xy (${SCRIPT}:1:48213)`,
  '    at http://127.0.0.1:3443/assets/vendor-___probe___.js:3:10',
].join('\n')

beforeEach(() => forgetSourceMaps())

describe('a source-mapped stack', () => {
  it('names the source file and line of a frame its map knows', async () => {
    const { fetchFile } = fetching(servedFiles())
    const mapped = await sourceMappedStack(BUILT_STACK, fetchFile)
    expect(mapped.split('\n')[1]).toBe('    at Xy (src/components/NodeCards.vue:212:9)')
  })

  it('keeps a frame whose map cannot be loaded, and says why', async () => {
    const { fetchFile } = fetching(servedFiles())
    const mapped = await sourceMappedStack(BUILT_STACK, fetchFile)
    expect(mapped).toContain('vendor-___probe___.js:3:10')
    expect(mapped).toContain('Frames left as the browser gave them')
    expect(mapped).toContain('vendor-___probe___.js could not be fetched')
  })

  it('fetches each map once for a crash loop', async () => {
    const { fetchFile, fetched } = fetching(servedFiles())
    await sourceMappedStack(BUILT_STACK, fetchFile)
    await sourceMappedStack(BUILT_STACK, fetchFile)
    expect(fetched.filter((url) => url === `${SCRIPT}.map`)).toHaveLength(1)
  })

  it('makes the report name the source, keeping the built stack below', async () => {
    const error = new TypeError("Cannot read properties of undefined (reading 'gpus')")
    error.stack = BUILT_STACK
    const report = buildCrashReport(error, { route: '/servers', stage: 'render' })
    const { fetchFile } = fetching(servedFiles())
    const translated = await withSourceStack(report, (stack) => sourceMappedStack(stack, fetchFile))
    expect([translated.source_file, translated.source_line]).toEqual(['src/components/NodeCards.vue', 212])
    const stackFile = translated.files.find((file) => file.name === 'stack-trace.txt')!
    expect(stackFile.text).toContain('src/components/NodeCards.vue:212:9')
    expect(stackFile.text).toContain('As the browser gave it:')
    expect(stackFile.text).toContain(`${SCRIPT}:1:48213`)
  })

  it('reads a translated frame as the top frame', () => {
    expect(topFrame('TypeError: x\n    at Xy (src/components/NodeCards.vue:212:9)')).toEqual({
      file: 'src/components/NodeCards.vue',
      func: 'Xy',
      line: 212,
    })
  })
})
