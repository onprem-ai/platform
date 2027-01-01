import { MAX_TOKENS_UPPER_BOUND, streamPlaygroundChatCompletion } from '@/composables/usePlaygroundChat'
import type { PlaygroundGatewayContext } from './playground-gateway-context'

export interface TokenRange {
  from: number
  to: number
  distribution: 'uniform' | 'log-uniform'
}

export interface LoadPlan {
  parallel: number
  total: number
  prefill: TokenRange
  decode: TokenRange
  ignoreEos: boolean
}

export const MAX_PARALLEL = 128
export const MAX_REQUESTS = 10000

export function invalidPlan(plan: LoadPlan, contextLength: number | null): string | null {
  if (!Number.isInteger(plan.parallel) || plan.parallel < 1 || plan.parallel > MAX_PARALLEL) {
    return 'Choose between 1 and ' + MAX_PARALLEL + ' parallel requests.'
  }
  if (!Number.isInteger(plan.total) || plan.total < plan.parallel || plan.total > MAX_REQUESTS) {
    return 'Total requests must be between ' + plan.parallel + ' and ' + MAX_REQUESTS + '.'
  }
  for (const [label, range] of [['Prefill', plan.prefill], ['Decode', plan.decode]] as const) {
    if (![range.from, range.to].every(n => Number.isInteger(n) && n > 0 && n <= MAX_TOKENS_UPPER_BOUND)) {
      return label + ' lengths must be whole numbers between 1 and ' + MAX_TOKENS_UPPER_BOUND + '.'
    }
    if (range.from > range.to) return label + ' must start at or below its upper limit.'
  }
  if (contextLength !== null && plan.prefill.to + plan.decode.to > contextLength) {
    return 'The longest prompt and answer together exceed this model’s ' + contextLength.toLocaleString() + ' token context.'
  }
  return null
}

export function drawTokens(range: TokenRange): number {
  if (range.from === range.to) return range.from
  const u = Math.random()
  if (range.distribution === 'uniform') return range.from + Math.floor(u * (range.to - range.from + 1))
  return Math.round(range.from * (range.to / range.from) ** u)
}

// Short, common words keep token lengths predictable. Randomize from the
// first word of every call rather than reusing a large, cacheable prefix.
const words = ('red green black white blue gold sun moon tree bird road rain star cloud river sea ' +
  'light dark small large day night west east north south air water wood stone house city ' +
  'glass field wave land hand story book page line word sound game time life space world ' +
  'open close find make move run tell read think learn speak write look change play build').split(' ')

function prompt(count: number): string {
  return Array.from({ length: count }, () => words[Math.floor(Math.random() * words.length)]).join(' ')
}

export interface LoadResult {
  number: number
  prefill: number
  decode: number
  input: number
  output: number
  elapsedMs: number
}

export function initialLoadStats() {
  return {
    phase: 'Ready' as 'Ready' | 'Calibrating' | 'Running' | 'Stopped' | 'Finished' | 'Failed',
    completed: 0, inFlight: 0, failed: 0, cancelled: 0,
    input: 0, output: 0, elapsedMs: 0, recent: [] as LoadResult[], error: '',
  }
}

type LoadStats = ReturnType<typeof initialLoadStats>

async function request(
  gateway: PlaygroundGatewayContext, model: string, signal: AbortSignal,
  wordCount: number, decode: number, ignoreEos: boolean,
) {
  signal.throwIfAborted()
  const stream = streamPlaygroundChatCompletion(
    { model, gatewayBaseUrl: gateway.endpoint.baseUrl, apiKey: gateway.apiKey.key, stream: true, systemPrompt: '' },
    {
      model, messages: [{ role: 'user', content: prompt(wordCount) }], max_tokens: decode,
      stream_options: { include_usage: true }, ...(ignoreEos ? { ignore_eos: true } : {}),
    },
    signal,
  )
  // Consume the stream without appending any completion text to the UI.
  let part = await stream.next()
  while (!part.done) part = await stream.next()
  const usage = part.value.usage
  if (!usage || !Number.isInteger(usage.prompt_tokens) || usage.prompt_tokens <= 0 ||
      !Number.isInteger(usage.completion_tokens) || usage.completion_tokens < 0) {
    throw new Error('The engine did not report valid prompt and completion token counts. It must support stream_options.include_usage.')
  }
  return usage
}

export async function runLoad(
  plan: LoadPlan, gateway: PlaygroundGatewayContext, model: string,
  controller: AbortController, stats: LoadStats,
) {
  const signal = controller.signal
  stats.phase = 'Calibrating'
  let started: number | null = null
  let ticker: ReturnType<typeof setInterval> | undefined
  const tick = () => { if (started !== null) stats.elapsedMs = performance.now() - started }
  try {
    // Two short calls isolate chat-template overhead from tokens per word.
    const short = await request(gateway, model, signal, 1, 1, plan.ignoreEos)
    const long = await request(gateway, model, signal, 129, 1, plan.ignoreEos)
    const perWord = (long.prompt_tokens - short.prompt_tokens) / 128
    if (perWord <= 0) throw new Error('The longer calibration prompt did not use more tokens. Check the engine’s usage counts.')
    if (1 + Math.round((plan.prefill.to - short.prompt_tokens) / perWord) > MAX_TOKENS_UPPER_BOUND) {
      throw new Error('The calibrated prompt is too large. Lower the maximum prefill length.')
    }
    if (plan.prefill.from < short.prompt_tokens) {
      throw new Error('This model used ' + short.prompt_tokens + ' tokens for one word including the chat template. Raise the minimum prefill length.')
    }
    signal.throwIfAborted()
    stats.phase = 'Running'
    started = performance.now()
    ticker = setInterval(tick, 250)
    let next = 0
    async function worker() {
      while (!signal.aborted && next < plan.total) {
        const number = ++next
        const prefill = drawTokens(plan.prefill)
        const decode = drawTokens(plan.decode)
        const count = 1 + Math.round((prefill - short.prompt_tokens) / perWord)
        const sent = performance.now()
        stats.inFlight++
        try {
          const usage = await request(gateway, model, signal, count, decode, plan.ignoreEos)
          signal.throwIfAborted()
          const input = usage.prompt_tokens
          const output = usage.completion_tokens
          stats.completed++
          stats.input += input
          stats.output += output
          stats.recent.unshift({ number, prefill, decode, input, output, elapsedMs: performance.now() - sent })
          if (stats.recent.length > 8) stats.recent.pop()
        } catch (error) {
          if (signal.aborted) stats.cancelled++
          else {
            stats.failed++
            stats.error = 'Request ' + number + ' failed. ' + (error instanceof Error ? error.message : String(error))
            controller.abort()
          }
        } finally {
          stats.inFlight--
        }
      }
    }
    await Promise.all(Array.from({ length: plan.parallel }, worker))
  } catch (error) {
    if (!signal.aborted) stats.error = 'Calibration failed. ' + (error instanceof Error ? error.message : String(error))
  } finally {
    clearInterval(ticker)
    tick()
    stats.phase = stats.error ? 'Failed' : signal.aborted ? 'Stopped' : 'Finished'
  }
}
