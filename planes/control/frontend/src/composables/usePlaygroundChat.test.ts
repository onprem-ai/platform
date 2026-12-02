/**
 * The playground's chat transport: it carries the operator's stream choice,
 * reads either shape of answer, and never goes silent.
 *
 * The request body once carried no `stream` field, so the API's default answered
 * with one complete JSON completion -- which the line-buffered SSE parser read
 * to the end and rendered as nothing: the run "finished" with an empty output
 * pane while the whole answer sat in the network tab. These tests pin the ask
 * (the Stream switch travels as the API's own field), the read (both output
 * channels -- a reasoning model spends most of its wall time in the reasoning
 * channel, and hiding it made streaming look like buffering), the honesty
 * fallback (a complete completion renders whole; a response that is neither
 * stream nor completion is an error, never silence), and the display rule (each
 * channel starts at its first character -- reasoning models pad their channels
 * with leading blank lines, and the pane shows the answer and the thinking, not
 * the seams).
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { defineComponent } from 'vue'

import { usePlaygroundChat } from '@/composables/usePlaygroundChat'
import { usePlaygroundBinaryRequest } from '@/composables/usePlaygroundBinaryRequest'
import { usePlaygroundPassthroughRequest } from '@/composables/usePlaygroundPassthroughRequest'
import type { PlaygroundSendOptions } from '@/composables/usePlaygroundChat'

const fetchMock = vi.fn()

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})

afterEach(() => {
  vi.unstubAllGlobals()
})

const SEND_OPTIONS: PlaygroundSendOptions = {
  gatewayBaseUrl: 'http://gateway:8450',
  apiKey: 'onprem-key-material',
  model: 'qwen3.8-27b',
  systemPrompt: '',
  stream: true,
}

/** A Response whose body streams the given text chunks, as a real body would. */
function streamedResponse(chunks: string[], contentType: string): Response {
  const encoder = new TextEncoder()
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(encoder.encode(chunk))
      controller.close()
    },
  })
  return new Response(body, { status: 200, headers: { 'content-type': contentType } })
}

async function requestBodyOf(call: number): Promise<Record<string, unknown>> {
  const [, init] = fetchMock.mock.calls[call] as [string, RequestInit]
  return JSON.parse(String(init.body)) as Record<string, unknown>
}

describe('the chat transport', () => {
  it('asks for a stream and renders the deltas with the real usage numbers', async () => {
    fetchMock.mockResolvedValueOnce(
      streamedResponse(
        [
          'data: {"choices":[{"delta":{"content":"Hel"}}]}\n\n',
          'data: {"choices":[{"delta":{"content":"lo"}}]}\n\n',
          'data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}\n\n',
          'data: [DONE]\n\n',
        ],
        'text/event-stream',
      ),
    )
    const chat = usePlaygroundChat()

    await chat.runPrompt('Hi', [], SEND_OPTIONS)

    // The ask: the Stream switch travels as the API's own field.
    expect(await requestBodyOf(0)).toMatchObject({
      model: 'qwen3.8-27b',
      stream: true,
    })
    // The read: deltas rendered, the usage chunk became the real token counts.
    expect(chat.outputText.value).toBe('Hello')
    expect(chat.errorMessage.value).toBeNull()
    expect(chat.metrics.value.inputTokens).toBe(5)
    expect(chat.metrics.value.outputTokens).toBe(2)
    expect(chat.metrics.value.tokenCountsAreEstimated).toBe(false)
  })

  it('streams the reasoning channel and the answer channel, each from its first character', async () => {
    // A reasoning model's real shape: a long reasoning phase first (this is the
    // wall time an operator MUST see streaming, or the run looks buffered),
    // blank lines where the channels change, then the answer. Reasoning lands
    // in its own channel; the answer in its own; spaces inside each are
    // verbatim.
    fetchMock.mockResolvedValueOnce(
      streamedResponse(
        [
          'data: {"choices":[{"delta":{"reasoning":"The user says hi. "}}]}\n\n',
          'data: {"choices":[{"delta":{"reasoning":"A short, friendly reply."}}]}\n\n',
          'data: {"choices":[{"delta":{"content":"\\n\\n"}}]}\n\n',
          'data: {"choices":[{"delta":{"content":"Hi! How"}}]}\n\n',
          'data: {"choices":[{"delta":{"content":" can I help"}}]}\n\n',
          'data: {"choices":[{"delta":{"content":" you today?"}}]}\n\n',
          'data: {"choices":[],"usage":{"prompt_tokens":53,"completion_tokens":9,"total_tokens":62}}\n\n',
          'data: [DONE]\n\n',
        ],
        'text/event-stream',
      ),
    )
    const chat = usePlaygroundChat()

    await chat.runPrompt('Hi', [], SEND_OPTIONS)

    expect(chat.reasoningText.value).toBe(
      'The user says hi. A short, friendly reply.',
    )
    expect(chat.outputText.value).toBe('Hi! How can I help you today?')
    expect(chat.errorMessage.value).toBeNull()
    // Time to first token is measured from whichever channel opened first.
    expect(chat.metrics.value.ttftMs).not.toBeNull()
  })

  it('renders a complete completion whole when the operator turned streaming off', async () => {
    // The Stream switch off: the request asks for one complete answer, and the
    // fallback reads it whole. The leading blank lines the model pads its
    // answer with are stripped here too, same rule as the stream path.
    fetchMock.mockResolvedValueOnce(
      streamedResponse(
        [
          JSON.stringify({
            id: 'chatcmpl-914a2d33e17584e2',
            object: 'chat.completion',
            choices: [
              {
                index: 0,
                finish_reason: 'stop',
                message: {
                  role: 'assistant',
                  content: '\n\nHi! How can I help you today?',
                  reasoning: 'User says "hi". Simple greeting.',
                },
              },
            ],
            usage: { prompt_tokens: 53, completion_tokens: 35, total_tokens: 88 },
          }),
        ],
        'application/json',
      ),
    )
    const chat = usePlaygroundChat()

    await chat.runPrompt('Hi', [], { ...SEND_OPTIONS, stream: false })

    expect(await requestBodyOf(0)).toMatchObject({ stream: false })
    expect(chat.reasoningText.value).toBe('User says "hi". Simple greeting.')
    expect(chat.outputText.value).toBe('Hi! How can I help you today?')
    expect(chat.errorMessage.value).toBeNull()
    expect(chat.metrics.value.inputTokens).toBe(53)
    expect(chat.metrics.value.outputTokens).toBe(35)
    expect(chat.metrics.value.tokenCountsAreEstimated).toBe(false)
  })

  it('refuses loudly when the response is neither a stream nor a completion', async () => {
    fetchMock.mockResolvedValueOnce(
      streamedResponse(['<html>something else entirely</html>'], 'text/html'),
    )
    const chat = usePlaygroundChat()

    await chat.runPrompt('Hi', [], SEND_OPTIONS)

    expect(chat.outputText.value).toBe('')
    expect(chat.errorMessage.value).toContain('no stream events')
    // The bounded original detail travels with the refusal, per the error rules.
    expect(chat.errorMessage.value).toContain('something else entirely')
  })
})

/**
 * A request the browser could not complete at all (an untrusted certificate on the
 * API gateway's own address, a blocked port, a wrong address) reaches page code as
 * `TypeError: Failed to fetch` and nothing else: the browser hides the reason. The
 * pane once showed exactly that, which tells an operator nothing. Every playground
 * transport now gives the next step in three short pieces: what to do, the address to
 * open on its own (the error pane draws it as a link), and why, with the browser's own
 * words.
 */
describe('a request the browser could not complete', () => {
  const GATEWAY_URL = 'https://192.168.0.245'
  const failedToFetch = (): TypeError => new TypeError('Failed to fetch')

  function expectActionable(message: string | null): void {
    expect(message?.split('\n\n')).toEqual([
      "Please accept the API gateway's certificate, then run again:",
      // The gateway's own address, alone, so the pane can make it a link.
      `${GATEWAY_URL}/v1/models`,
      // The browser's own words survive, never replaced.
      'Your browser does not trust this address yet, so it blocked the request (Failed to fetch).',
    ])
  }

  it('says where, why and what to do in the chat transport', async () => {
    fetchMock.mockRejectedValueOnce(failedToFetch())
    const chat = usePlaygroundChat()

    await chat.runPrompt('Hi', [], { ...SEND_OPTIONS, gatewayBaseUrl: GATEWAY_URL })

    expectActionable(chat.errorMessage.value)
  })

  it('says where, why and what to do in the JSON and transcription transports', async () => {
    const requestUrl = `${GATEWAY_URL}/v1/embeddings`
    fetchMock.mockRejectedValueOnce(failedToFetch())
    const passthrough = usePlaygroundPassthroughRequest()

    await passthrough.postPassthroughJson(requestUrl, 'onprem-key-material', { input: 'x' })

    expectActionable(passthrough.errorMessage.value)
  })

  it('says where, why and what to do in the binary transport', async () => {
    const requestUrl = `${GATEWAY_URL}/v1/images/generations`
    fetchMock.mockRejectedValueOnce(failedToFetch())
    // The binary transport frees its media URL on unmount: host it in a component.
    let binary!: ReturnType<typeof usePlaygroundBinaryRequest>
    const host = mount(
      defineComponent({
        setup() {
          binary = usePlaygroundBinaryRequest()
          return () => null
        },
      }),
    )

    await binary.postPassthroughBinary(requestUrl, 'onprem-key-material', { prompt: 'x' }, 'image/png')

    expectActionable(binary.errorMessage.value)
    host.unmount()
  })

  it('keeps a cancelled run a cancellation, not an error', async () => {
    fetchMock.mockRejectedValueOnce(new DOMException('The operation was aborted.', 'AbortError'))
    const chat = usePlaygroundChat()

    await chat.runPrompt('Hi', [], { ...SEND_OPTIONS, gatewayBaseUrl: GATEWAY_URL })

    expect(chat.errorMessage.value).toBeNull()
    expect(chat.metrics.value.cancelled).toBe(true)
  })
})
