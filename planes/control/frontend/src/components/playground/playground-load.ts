import { watch } from 'vue'
import { MAX_TOKENS_UPPER_BOUND, streamPlaygroundChatCompletion } from '@/composables/usePlaygroundChat'
import type { PlaygroundGatewayContext } from './playground-gateway-context'

export interface LoadRange {
  from: number
  to: number
  distribution: 'uniform' | 'log-uniform'
}

export interface LoadPlan {
  parallel: number
  delayMs: LoadRange & { enabled: boolean }
  prefill: LoadRange
  decode: LoadRange
  ignoreEos: boolean
}

export const MAX_PARALLEL = 128
// Browsers clamp larger timer delays to a short timeout.
export const MAX_DELAY_MS = 2_147_483_647

export function invalidPlan(plan: LoadPlan, contextLength: number | null): string | null {
  if (!Number.isInteger(plan.parallel) || plan.parallel < 1 || plan.parallel > MAX_PARALLEL) {
    return 'Choose between 1 and ' + MAX_PARALLEL + ' parallel requests.'
  }
  const delay = plan.delayMs
  if (delay.enabled) {
    if (![delay.from, delay.to].every(n => Number.isInteger(n) && n >= 0 && n <= MAX_DELAY_MS)) {
      return 'Time between requests must be whole milliseconds between 0 and ' + MAX_DELAY_MS.toLocaleString() + '.'
    }
    if (delay.distribution === 'log-uniform' && delay.from === 0) {
      return 'Time between requests must start at 1 ms or more for a log-uniform distribution.'
    }
    if (delay.from > delay.to) return 'Time between requests must start at or below its upper limit.'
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

export function sampleRange(range: LoadRange, u = Math.random()): number {
  if (range.from === range.to) return range.from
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

export function initialLoadStats() {
  return {
    phase: 'Ready' as 'Ready' | 'Calibrating' | 'Running' | 'Stopped' | 'Failed',
    completed: 0, inFlight: 0, waiting: 0, failed: 0, cancelled: 0,
    input: 0, output: 0, elapsedMs: 0, pausedReason: null as string | null, error: '',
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

// Each parallel slot is sending, waiting after a response, or free. A single
// timer wakes the first waiting slot. Editing the range keeps the elapsed
// time and the random percentile of each wait.
function runWorkers(
  plan: LoadPlan, controller: AbortController, stats: LoadStats,
  validate: () => string | null, send: () => ReturnType<typeof request>,
) {
  const { signal } = controller
  const waits: { since: number; percentile: number }[] = []
  let timer: ReturnType<typeof setTimeout> | undefined
  let next = 0
  let unwatch: () => void
  return new Promise<void>(resolve => {
    async function execute(number: number) {
      stats.inFlight++
      try {
        const usage = await send()
        signal.throwIfAborted()
        stats.completed++
        stats.input += usage.prompt_tokens
        stats.output += usage.completion_tokens
        if (plan.delayMs.enabled) waits.push({ since: performance.now(), percentile: Math.random() })
      } catch (error) {
        if (signal.aborted) stats.cancelled++
        else {
          stats.failed++
          stats.error = 'Request ' + number + ' failed. ' + (error instanceof Error ? error.message : String(error))
          controller.abort()
        }
      } finally {
        stats.inFlight--
        refill()
      }
    }

    function refill() {
      clearTimeout(timer)
      if (signal.aborted) {
        stats.waiting = 0
        stats.pausedReason = null
        if (!stats.inFlight) resolve()
        return
      }
      stats.pausedReason = validate()
      if (!plan.delayMs.enabled) waits.length = 0
      if (stats.pausedReason) {
        stats.waiting = waits.length
        return
      }

      // On a decrease, discard idle slots first and drain excess requests.
      const capacity = Math.max(0, plan.parallel - stats.inFlight)
      if (waits.length > capacity) waits.length = capacity
      const now = performance.now()
      let soonest = Infinity
      for (let i = waits.length - 1; i >= 0; i--) {
        const wait = waits[i]!
        const remaining = sampleRange(plan.delayMs, wait.percentile) - (now - wait.since)
        if (remaining <= 0) waits.splice(i, 1)
        else soonest = Math.min(soonest, remaining)
      }
      stats.waiting = waits.length
      if (soonest < Infinity) timer = setTimeout(refill, Math.ceil(soonest))
      while (!signal.aborted && stats.inFlight + waits.length < plan.parallel) void execute(++next)
    }

    signal.addEventListener('abort', refill, { once: true })
    unwatch = watch([() => plan.parallel, () => plan.delayMs, validate], refill, { deep: true, immediate: true })
  }).finally(() => unwatch())
}

export async function runLoad(
  plan: LoadPlan, gateway: PlaygroundGatewayContext, model: string,
  controller: AbortController, stats: LoadStats, problem = () => invalidPlan(plan, null),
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
    const wordCount = (tokens: number) => 1 + Math.round((tokens - short.prompt_tokens) / perWord)
    function validate() {
      const reason = problem()
      if (reason) return reason
      if (wordCount(plan.prefill.to) > MAX_TOKENS_UPPER_BOUND) {
        return 'The calibrated prompt is too large. Lower the maximum prefill length.'
      }
      if (plan.prefill.from < short.prompt_tokens) {
        return 'This model used ' + short.prompt_tokens + ' tokens for one word including the chat template. Raise the minimum prefill length.'
      }
      return null
    }
    signal.throwIfAborted()
    stats.phase = 'Running'
    started = performance.now()
    ticker = setInterval(tick, 250)
    await runWorkers(plan, controller, stats, validate, () => request(
      gateway, model, signal, wordCount(sampleRange(plan.prefill)), sampleRange(plan.decode), plan.ignoreEos,
    ))
  } catch (error) {
    if (!signal.aborted) stats.error = 'Calibration failed. ' + (error instanceof Error ? error.message : String(error))
  } finally {
    clearInterval(ticker)
    tick()
    stats.phase = stats.error ? 'Failed' : 'Stopped'
  }
}
