/**
 * A failed control-plane request is shown with formatApiError, never with the
 * request library's bare message.
 *
 * Axios reports a request that got no answer as "Network Error" and one that got an
 * empty answer as "Request failed with status code 502": neither names the call, why
 * it failed, or what to do, and an operator who reports it gives support nothing to
 * look up. formatApiError (src/utils/error.ts) turns both into a sentence naming the
 * call, what came back and the next step. This test reads the source and refuses the
 * spellings that bypass it.
 */

import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join, relative, resolve } from 'node:path'
import { describe, expect, it } from 'vitest'

const FRONTEND_SOURCE = resolve(process.cwd(), 'src')

/** The bypasses: the API's detail or the library's bare message, without formatApiError. */
const BYPASSES: RegExp[] = [
  /err(?:or)?\.response\?\.data\?\.detail\s*\|\|\s*err(?:or)?\.message/,
  /`[^`]*\$\{err(?:or)?\.message\}\)?`/,
]

/**
 * Files whose bare messages are not control-plane request failures: a failure the
 * browser itself raised (reading a file, a model's own answer in the playground).
 */
const NOT_REQUEST_FAILURES = new Set<string>([
  'components/playground/PlaygroundLlmPanel.vue',
  'components/playground/PlaygroundPassthroughJsonPanel.vue',
  'components/playground/PlaygroundSamplePicker.vue',
  'components/playground/PlaygroundTranscriptionPanel.vue',
  'composables/usePlaygroundBinaryRequest.ts',
  'composables/usePlaygroundChat.ts',
  'composables/usePlaygroundPassthroughRequest.ts',
  // The Socket.IO handshake's refusal, recorded as the reason a session ended.
  'stores/liveStats.ts',
  // A crash of the page itself (a render, a handler), described for its error report.
  'components/PageErrorBoundary.vue',
  'utils/crashReports.ts',
  // A source map the page could not read, named under a crash report's stack.
  'utils/sourceMappedStack.ts',
])

function sourceFiles(directory: string): string[] {
  return readdirSync(directory).flatMap((name) => {
    const path = join(directory, name)
    if (statSync(path).isDirectory()) return sourceFiles(path)
    return /\.(vue|ts)$/.test(name) && !/\.test\.ts$/.test(name) ? [path] : []
  })
}

describe('control-plane request failures', () => {
  it('are described with formatApiError, not the library message', () => {
    const offenders = sourceFiles(FRONTEND_SOURCE)
      .map((path) => ({ file: relative(FRONTEND_SOURCE, path), text: readFileSync(path, 'utf8') }))
      .filter(({ file }) => !NOT_REQUEST_FAILURES.has(file))
      .flatMap(({ file, text }) =>
        text.split('\n').flatMap((line, index) =>
          BYPASSES.some((pattern) => pattern.test(line)) ? [`${file}:${index + 1}: ${line.trim()}`] : [],
        ),
      )
    expect(offenders).toEqual([])
  })
})

/**
 * The playground calls the API gateway with the browser's fetch(), not the control
 * plane's request library, so the guard above exempts it. A fetch() that gets no
 * answer at all rejects with the browser's bare `TypeError: Failed to fetch`, which
 * once reached the operator as the whole message. fetchFromApiGateway
 * (src/composables/usePlaygroundChat.ts) turns it into a sentence naming the
 * address, the usual cause and each next step; this test refuses a playground
 * transport that calls fetch() directly.
 */
const PLAYGROUND_TRANSPORTS = [
  'composables/usePlaygroundBinaryRequest.ts',
  'composables/usePlaygroundChat.ts',
  'composables/usePlaygroundPassthroughRequest.ts',
]

describe('playground requests to the API gateway', () => {
  it('go through fetchFromApiGateway, never a bare fetch()', () => {
    const offenders = PLAYGROUND_TRANSPORTS.flatMap((file) =>
      readFileSync(join(FRONTEND_SOURCE, file), 'utf8')
        .split('\n')
        .flatMap((line, index) => {
          const isComment = /^\s*(\*|\/\/|\/\*)/.test(line)
          const callsFetch = !isComment && /(?<![\w.])fetch\(/.test(line)
          // The one sanctioned call: inside fetchFromApiGateway itself.
          const isTheWrapper = /return await fetch\(requestUrl, init\)/.test(line)
          return callsFetch && !isTheWrapper ? [`${file}:${index + 1}: ${line.trim()}`] : []
        }),
    )
    expect(offenders).toEqual([])
  })
})

