/**
 * Single-shot streaming completion composable for the /playground page.
 *
 * POSTs directly to the API URL that the operator selected, with
 * the explicitly selected gateway key and reads the OpenAI-style SSE stream
 * with fetch + ReadableStream. Each run sends system prompt + ONE user prompt (the
 * lab-form model ported from onprem-ai/ai-api-lab Text.tsx) -- there is
 * deliberately no multi-turn history. The metrics model (TTFT at first
 * chunk, prompt tok/s = input tokens / TTFT seconds, char-estimated token
 * counts replaced by the real `usage` numbers at completion, metrics
 * preserved on abort) is ported from ai-api-lab llmService.ts.
 */
import { ref, type Ref } from 'vue'

export interface PlaygroundTextPart {
  type: 'text'
  text: string
}

export interface PlaygroundImagePart {
  type: 'image_url'
  image_url: { url: string }
}

export type PlaygroundContentPart = PlaygroundTextPart | PlaygroundImagePart

export interface PlaygroundApiMessage {
  role: 'system' | 'user'
  content: string | PlaygroundContentPart[]
}

export interface PlaygroundSendOptions {
  gatewayBaseUrl: string
  apiKey: string
  model: string
  systemPrompt: string
  maxTokens?: number
  temperature?: number
  /** Whether the request asks the API to stream (the panel's Stream switch). */
  stream: boolean
}

export interface PlaygroundStreamMetrics {
  isStreaming: boolean
  /** True when the run was aborted by the user (a cancelled run is still a measurement). */
  cancelled: boolean
  elapsedMs: number
  /** Milliseconds to the first content chunk; null until the first chunk arrives. */
  ttftMs: number | null
  inputTokens: number | null
  outputTokens: number | null
  /** True while token counts are char-based estimates (render with a ~ prefix). */
  tokenCountsAreEstimated: boolean
  /** inputTokens / TTFT seconds -- an honest prefill benchmark. */
  promptTokensPerSecond: number | null
  outputTokensPerSecond: number | null
}

interface ChatCompletionUsage {
  prompt_tokens: number
  completion_tokens: number
  total_tokens: number
}

interface ChatCompletionChunk {
  error?: unknown
  choices?: {
    delta?: { content?: string | null; reasoning?: string | null }
    finish_reason?: string | null
  }[]
  usage?: ChatCompletionUsage | null
}

/** One complete, non-streamed completion: what the API answers when nobody asked
 * for a stream -- `message` instead of `delta`, the whole answer in one object. */
interface CompleteChatCompletion {
  choices?: { message?: { content?: string | null; reasoning?: string | null } }[]
  usage?: ChatCompletionUsage | null
}

interface ChatStreamResult {
  usage: ChatCompletionUsage | null
}

/** One yielded piece of a running answer: which channel it belongs to.
 *
 * Reasoning models emit most of their wall time as `reasoning` deltas before the
 * first `content` delta; hiding that channel is what made streaming look like
 * buffering -- seconds of "Running..." over an empty pane, then the whole answer
 * in one burst. Both channels stream; the pane shows the thinking dimmed, live.
 */
type PlaygroundStreamDelta =
  | { kind: 'reasoning'; text: string }
  | { kind: 'content'; text: string }

interface PlaygroundChatRequestBody {
  api_key_name?: string
  ignore_eos?: boolean
  stream_options?: { include_usage: true }
  model: string
  messages: PlaygroundApiMessage[]
  max_tokens?: number
  temperature?: number
}

// Rough English-text heuristic used ONLY for the live estimate while the
// stream runs; the final numbers always come from the API usage chunk.
const ESTIMATED_CHARS_PER_TOKEN = 4

// Upper input bound for the max_tokens control (128k) -- shared by the LLM
// panel's input attributes and its send-time validation.
export const MAX_TOKENS_UPPER_BOUND = 131072

export function idlePlaygroundMetrics(): PlaygroundStreamMetrics {
  return {
    isStreaming: false,
    cancelled: false,
    elapsedMs: 0,
    ttftMs: null,
    inputTokens: null,
    outputTokens: null,
    tokenCountsAreEstimated: true,
    promptTokensPerSecond: null,
    outputTokensPerSecond: null,
  }
}

/**
 * The operator's message for a request the browser could not complete at all:
 * no HTTP answer came back. Browsers deliberately hide the reason from page code
 * (every cause reads `TypeError: Failed to fetch`).
 *
 * The cause seen in practice: the API gateway endpoint is a different address
 * (another port) than the page, and presents its own certificate. A browser that
 * accepted the page's certificate warning has not accepted that one, and a
 * request from page code cannot show the warning: the browser refuses the
 * connection silently.
 *
 * The message is three short pieces separated by blank lines: the next step, the
 * address alone (PlaygroundErrorMessage draws a piece that is only a URL as a link
 * that opens a new tab), and the reason with the browser's own words.
 */
export function describePlaygroundNetworkFailure(requestUrl: string, err: unknown): string {
  const browserReason = err instanceof Error && err.message ? err.message : String(err)
  let certificateUrl = requestUrl
  try {
    certificateUrl = `${new URL(requestUrl).origin}/v1/models`
  } catch {
    // Not an absolute URL: name it as the operator configured it.
  }
  return [
    "Please accept the API gateway's certificate, then run again:",
    certificateUrl,
    `Your browser does not trust this address yet, so it blocked the request (${browserReason}).`,
  ].join('\n\n')
}

/**
 * fetch() for the playground's requests to the API gateway: a request the browser
 * could not complete becomes an error that says where, the likely cause, and what
 * to do. An answered request, an abort and anything else pass through unchanged.
 */
export async function fetchFromApiGateway(requestUrl: string, init: RequestInit): Promise<Response> {
  try {
    return await fetch(requestUrl, init)
  } catch (err: unknown) {
    // fetch() rejects with TypeError only when no HTTP answer arrived; an abort
    // is a DOMException named AbortError and keeps its meaning for the caller.
    if (err instanceof TypeError) {
      const networkFailure = new Error(describePlaygroundNetworkFailure(requestUrl, err))
      // The browser's original error stays reachable for the developer console.
      Object.defineProperty(networkFailure, 'cause', { value: err })
      throw networkFailure
    }
    throw err
  }
}

/**
 * API errors may arrive as JSON {detail: ...}; surface the detail verbatim.
 * Shared with the non-streaming playground transports.
 */
export function extractPlaygroundApiError(status: number, rawBody: string): string {
  try {
    const parsed = JSON.parse(rawBody) as { detail?: unknown }
    if (parsed.detail !== undefined) {
      const detailText =
        typeof parsed.detail === 'string' ? parsed.detail : JSON.stringify(parsed.detail)
      return `HTTP ${status}: ${detailText}`
    }
  } catch {
    // Not JSON -- fall through to the raw body.
  }
  return `HTTP ${status}: ${rawBody || 'request failed'}`
}

function sumTextChars(messages: PlaygroundApiMessage[]): number {
  return messages.reduce((total, message) => {
    if (typeof message.content === 'string') return total + message.content.length
    return (
      total +
      message.content.reduce(
        (partTotal, part) => (part.type === 'text' ? partTotal + part.text.length : partTotal),
        0,
      )
    )
  }, 0)
}

/** System prompt (when set) + ONE user message -- the whole request. */
function buildSingleShotMessages(
  systemPrompt: string,
  userText: string,
  imageDataUris: string[],
): PlaygroundApiMessage[] {
  const apiMessages: PlaygroundApiMessage[] = []
  if (systemPrompt.trim() !== '') {
    apiMessages.push({ role: 'system', content: systemPrompt })
  }
  if (imageDataUris.length > 0) {
    apiMessages.push({
      role: 'user',
      content: [
        { type: 'text', text: userText },
        ...imageDataUris.map(
          (dataUri): PlaygroundImagePart => ({ type: 'image_url', image_url: { url: dataUri } }),
        ),
      ],
    })
  } else {
    apiMessages.push({ role: 'user', content: userText })
  }
  return apiMessages
}

/**
 * The chat transport: carries the operator's stream choice, renders both output
 * channels as they arrive, and never goes silent when the answer is not a stream.
 *
 * Streaming on: the request asks for SSE and the line-buffered reader yields
 * reasoning and content deltas as they arrive -- reasoning models spend most of
 * their wall time in the reasoning channel, and an operator who cannot see it
 * cannot tell streaming from buffering. Streaming off -- or an API that answers
 * unstreamed anyway: the complete completion is read whole by the fallback
 * below, both channels included. A response that is neither a stream nor a
 * completion is an error, never an empty pane.
 *
 * One display rule in both paths and both channels: text starts at its first
 * character. Reasoning models separate their channels with leading blank lines,
 * and the pane shows the answer and the thinking, not the seams.
 */
export async function* streamPlaygroundChatCompletion(
  options: PlaygroundSendOptions,
  body: PlaygroundChatRequestBody,
  signal: AbortSignal,
): AsyncGenerator<PlaygroundStreamDelta, ChatStreamResult, unknown> {
  const requestUrl = `${options.gatewayBaseUrl.replace(/\/$/, '')}/v1/chat/completions`
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    Authorization: `Bearer ${options.apiKey}`,
  }
  const response = await fetchFromApiGateway(requestUrl, {
    method: 'POST',
    headers,
    // The operator's stream choice travels as the API's own field.
    body: JSON.stringify({ ...body, stream: options.stream }),
    signal,
  })

  if (!response.ok) {
    throw new Error(extractPlaygroundApiError(response.status, await response.text()))
  }
  if (!response.body) {
    throw new Error('Streaming response has no body')
  }

  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let lineBuffer = ''
  let usage: ChatCompletionUsage | null = null
  // Whitespace-only output before a channel's first real character is held back
  // (the seam between channels), so each channel starts at its first line.
  // Boxed so the seam rule below can advance the flag it reads.
  const contentStarted = { value: false }
  const reasoningStarted = { value: false }
  // The body up to the first `data:` line, kept so a response that turns out not
  // to be a stream at all can still be read as one complete completion. It stops
  // growing the moment the first stream event arrives, so a real stream costs a
  // few hundred bytes, never a second copy of itself.
  let bodyBeforeFirstEvent = ''
  let sawStreamEvent = false

  while (true) {
    const { value, done } = await reader.read()
    if (done) break
    const decoded = decoder.decode(value, { stream: true })
    lineBuffer += decoded
    if (!sawStreamEvent) bodyBeforeFirstEvent += decoded

    const lines = lineBuffer.split('\n')
    lineBuffer = lines.pop() ?? ''
    for (const line of lines) {
      const trimmedLine = line.trim()
      if (!trimmedLine.startsWith('data:')) continue
      // A `data:` line is a stream event even when it is [DONE] or something the
      // JSON parse below refuses: it proves the response is an SSE stream.
      sawStreamEvent = true
      const dataText = trimmedLine.slice(5).trimStart()
      if (dataText === '[DONE]') continue

      let chunk: ChatCompletionChunk
      try {
        chunk = JSON.parse(dataText) as ChatCompletionChunk
      } catch {
        continue // Tolerate malformed keep-alive/comment lines.
      }

      if (chunk.error || chunk.choices?.[0]?.finish_reason === 'error') {
        throw new Error(`Chat stream failed: ${JSON.stringify(chunk.error ?? chunk.choices?.[0])}`)
      }
      if (chunk.usage) usage = chunk.usage
      const delta = chunk.choices?.[0]?.delta
      if (delta?.reasoning) {
        const text = applySeamRule(delta.reasoning, reasoningStarted)
        if (text !== null) yield { kind: 'reasoning', text }
      }
      if (delta?.content) {
        const text = applySeamRule(delta.content, contentStarted)
        if (text !== null) {
          yield { kind: 'content', text }
        }
      }
    }
  }

  if (!sawStreamEvent) {
    // No event was ever seen, so nothing was ever consumed from the line buffer:
    // the pre-event accumulator holds every decoded byte of the body, whole.
    const wholeBody = bodyBeforeFirstEvent
    const complete = readCompleteCompletion(wholeBody)
    if (complete === null) {
      throw new Error(
        'The response contained no stream events and no complete completion to read '
        + `(first 200 characters: ${wholeBody.slice(0, 200)})`,
      )
    }
    if (complete.usage) usage = complete.usage
    const message = complete.choices?.[0]?.message
    // Both channels, same seam rule as the stream path: each starts at its
    // first character, not at the blank lines between channels.
    if (message?.reasoning) {
      const stripped = message.reasoning.replace(/^\s+/, '')
      if (stripped !== '') yield { kind: 'reasoning', text: stripped }
    }
    if (message?.content) {
      const stripped = message.content.replace(/^\s+/, '')
      if (stripped !== '') {
        yield { kind: 'content', text: stripped }
      }
    }
  }

  return { usage }
}

/** A body as one complete completion, or null when it is not one. */
function readCompleteCompletion(raw: string): CompleteChatCompletion | null {
  try {
    const parsed = JSON.parse(raw) as CompleteChatCompletion
    return Array.isArray(parsed.choices) ? parsed : null
  } catch {
    return null
  }
}

/** The seam rule for one output channel: whitespace before the channel's first
 * character is dropped (the blank lines reasoning models open their channels
 * with); everything after that first character is verbatim, spaces between
 * words included. Returns null while the piece is only seam. */
function applySeamRule(text: string, started: { value: boolean }): string | null {
  if (started.value) return text
  const stripped = text.replace(/^\s+/, '')
  if (stripped === '') return null
  started.value = true
  return stripped
}

export function usePlaygroundChat() {
  /** The streamed completion text of the CURRENT run (single-shot, no history). */
  const outputText = ref('')
  /** The model's reasoning channel of the CURRENT run, streamed as it happens:
   *  reasoning models spend most of their wall time here, and an operator who
   *  cannot see it cannot tell streaming from buffering. */
  const reasoningText = ref('')
  const metrics: Ref<PlaygroundStreamMetrics> = ref(idlePlaygroundMetrics())
  const isStreaming = ref(false)
  const errorMessage: Ref<string | null> = ref(null)

  let abortController: AbortController | null = null
  let elapsedTicker: ReturnType<typeof setInterval> | null = null

  function stopElapsedTicker(): void {
    if (elapsedTicker !== null) {
      clearInterval(elapsedTicker)
      elapsedTicker = null
    }
  }

  async function runPrompt(
    userText: string,
    imageDataUris: string[],
    options: PlaygroundSendOptions,
  ): Promise<void> {
    if (isStreaming.value) return

    errorMessage.value = null
    outputText.value = ''
    reasoningText.value = ''

    const apiMessages = buildSingleShotMessages(options.systemPrompt, userText, imageDataUris)
    const requestBody: PlaygroundChatRequestBody = {
      model: options.model,
      messages: apiMessages,
    }
    // Only forward what the operator explicitly set -- never invent defaults.
    if (options.maxTokens !== undefined) requestBody.max_tokens = options.maxTokens
    if (options.temperature !== undefined) requestBody.temperature = options.temperature

    const estimatedInputTokens = sumTextChars(apiMessages) / ESTIMATED_CHARS_PER_TOKEN
    const startedAtMs = Date.now()
    let firstChunkAtMs: number | null = null
    let outputChars = 0

    isStreaming.value = true
    metrics.value = {
      ...idlePlaygroundMetrics(),
      isStreaming: true,
      inputTokens: estimatedInputTokens,
    }
    // Tick elapsed between chunks too, so a stalled stream is visible.
    elapsedTicker = setInterval(() => {
      metrics.value = { ...metrics.value, elapsedMs: Date.now() - startedAtMs }
    }, 200)

    abortController = new AbortController()
    const generator = streamPlaygroundChatCompletion(
      options,
      requestBody,
      abortController.signal,
    )

    function metricsSnapshot(usage: ChatCompletionUsage | null): PlaygroundStreamMetrics {
      const elapsedMs = Date.now() - startedAtMs
      const ttftMs = firstChunkAtMs === null ? null : firstChunkAtMs - startedAtMs
      const inputTokens = usage ? usage.prompt_tokens : estimatedInputTokens
      const outputTokens = usage
        ? usage.completion_tokens
        : outputChars / ESTIMATED_CHARS_PER_TOKEN
      return {
        isStreaming: isStreaming.value,
        cancelled: metrics.value.cancelled,
        elapsedMs,
        ttftMs,
        inputTokens,
        outputTokens,
        tokenCountsAreEstimated: usage === null,
        promptTokensPerSecond:
          ttftMs !== null && ttftMs > 0 ? inputTokens / (ttftMs / 1000) : null,
        outputTokensPerSecond: elapsedMs > 0 ? outputTokens / (elapsedMs / 1000) : null,
      }
    }

    try {
      // Iterate via next() so the generator's return value (usage) is captured.
      let streamResult: ChatStreamResult | undefined
      while (true) {
        const { value, done } = await generator.next()
        if (done) {
          streamResult = value
          break
        }
        // First token of EITHER channel: reasoning tokens are tokens, and for a
        // reasoning model this is the honest time-to-first-token.
        if (firstChunkAtMs === null) firstChunkAtMs = Date.now()
        if (value.kind === 'reasoning') {
          reasoningText.value += value.text
        } else {
          outputText.value += value.text
          outputChars = outputText.value.length
        }
        metrics.value = metricsSnapshot(null)
      }
      // Completion: replace the char-based estimates with the real usage
      // numbers (when the backend forwarded a usage chunk).
      metrics.value = metricsSnapshot(streamResult?.usage ?? null)
    } catch (err: unknown) {
      if (err instanceof Error && err.name === 'AbortError') {
        // Cancelled by the user -- keep the metrics, they are a valid
        // measurement of the partial run.
        metrics.value = { ...metricsSnapshot(null), cancelled: true }
      } else {
        const detail = err instanceof Error ? err.message : String(err)
        errorMessage.value = detail
        metrics.value = metricsSnapshot(null)
      }
    } finally {
      stopElapsedTicker()
      isStreaming.value = false
      metrics.value = { ...metrics.value, isStreaming: false }
      abortController = null
    }
  }

  function cancelStream(): void {
    abortController?.abort()
  }

  function resetOutput(): void {
    if (isStreaming.value) cancelStream()
    outputText.value = ''
    reasoningText.value = ''
    errorMessage.value = null
    metrics.value = idlePlaygroundMetrics()
  }

  return {
    outputText,
    reasoningText,
    metrics,
    isStreaming,
    errorMessage,
    runPrompt,
    cancelStream,
    resetOutput,
  }
}
