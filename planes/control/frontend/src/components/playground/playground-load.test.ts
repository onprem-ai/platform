import { flushPromises } from '@vue/test-utils'
import { nextTick, reactive } from 'vue'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { sampleRange, initialLoadStats, invalidPlan, runLoad, type LoadPlan } from './playground-load'

const plan: LoadPlan = {
  parallel: 3, ignoreEos: true,
  delayMs: { enabled: false, from: 100, to: 100, distribution: 'uniform' },
  prefill: { from: 128, to: 128, distribution: 'uniform' },
  decode: { from: 32, to: 32, distribution: 'log-uniform' },
}
const gateway = {
  endpoint: { label: 'test', baseUrl: 'https://test.example/' },
  apiKey: { name: 'test', key: '___probe___' },
}

function reply(input: number, output: number) {
  const usage = { prompt_tokens: input, completion_tokens: output }
  return new Response('data: ' + JSON.stringify({ choices: [], usage }) + '\n\ndata: [DONE]\n\n')
}

// Hold each simulated response until the test completes it or the generator stops.
async function start(parallel: number, delay = false) {
  const live = reactive(structuredClone(plan))
  live.parallel = parallel
  live.delayMs.enabled = delay
  const stats = initialLoadStats()
  const controller = new AbortController()
  const pending: (() => void)[] = []
  const fetch = vi.fn((_url: string, init: RequestInit) => new Promise<Response>((resolve, reject) => {
    const signal = init.signal!
    const cancel = () => reject(signal.reason)
    signal.addEventListener('abort', cancel, { once: true })
    pending.push(() => {
      signal.removeEventListener('abort', cancel)
      resolve(reply(129, 30))
    })
  }))
  fetch.mockResolvedValueOnce(reply(13, 1)).mockResolvedValueOnce(reply(141, 1))
  vi.stubGlobal('fetch', fetch)
  const done = runLoad(live, gateway, 'probe', controller, stats)
  await flushPromises()
  return {
    live, stats, fetch,
    async finish() { pending.shift()!(); await flushPromises() },
    async stop() { controller.abort(); await done },
  }
}

afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('Playground load generator', () => {
  it('validates parallelism, integer token ranges and the whole context', () => {
    expect(invalidPlan(plan, 160)).toBeNull()
    expect(invalidPlan(plan, 159)).toMatch(/context/)
    for (const parallel of [0, -1, 1.5, Infinity, 129]) {
      expect(invalidPlan({ ...plan, parallel }, null)).toMatch(/parallel/)
    }
    expect(invalidPlan({ ...plan, decode: { ...plan.decode, to: 31 } }, null)).toMatch(/Decode/)
    expect(invalidPlan({ ...plan, prefill: { ...plan.prefill, from: 0 } }, null)).toMatch(/Prefill/)
  })

  it('validates only enabled waits and permits zero for uniform delays', () => {
    const delayMs = { ...plan.delayMs, enabled: true, from: 0 }
    expect(invalidPlan({ ...plan, delayMs }, null)).toBeNull()
    expect(invalidPlan({ ...plan, delayMs: { ...delayMs, distribution: 'log-uniform' } }, null)).toMatch(/Time between/)
    for (const from of [-1, 0.5, 101, NaN]) {
      expect(invalidPlan({ ...plan, delayMs: { ...delayMs, from } }, null)).toMatch(/Time between/)
      expect(invalidPlan({ ...plan, delayMs: { ...delayMs, from, enabled: false } }, null)).toBeNull()
    }
    expect(invalidPlan({ ...plan, delayMs: { ...delayMs, to: 2 ** 31 } }, null)).toMatch(/Time between/)
  })

  it('samples both endpoints, fixed lengths and the geometric midpoint independently', () => {
    const random = vi.spyOn(Math, 'random')
    const range = { from: 16, to: 256, distribution: 'uniform' as const }
    expect(sampleRange(plan.prefill)).toBe(128)
    random.mockReturnValue(0)
    expect(sampleRange(range)).toBe(16)
    random.mockReturnValue(1 - Number.EPSILON)
    expect(sampleRange(range)).toBe(256)
    random.mockReturnValue(0.5)
    expect(sampleRange(range)).toBe(136)
    expect(sampleRange({ ...range, distribution: 'log-uniform' })).toBe(64)
  })

  it('streams continuously at the selected parallelism and keeps only aggregate usage', async () => {
    const { stats, fetch, finish, stop } = await start(3)
    expect(stats.inFlight).toBe(3)
    const [url, init] = fetch.mock.calls[2]!
    expect(url).toBe('https://test.example/v1/chat/completions')
    expect(init.headers).toMatchObject({ Authorization: 'Bearer ___probe___' })
    const body = JSON.parse(String(init.body))
    expect(body).toMatchObject({
      model: 'probe', stream: true, ignore_eos: true, stream_options: { include_usage: true }, max_tokens: 32,
    })
    expect(body.messages[0].content.split(' ')).toHaveLength(116)
    for (let i = 0; i < 30; i++) await finish()
    expect(fetch).toHaveBeenCalledTimes(35)
    expect(stats).toMatchObject({ phase: 'Running', completed: 30, inFlight: 3, failed: 0, input: 3870, output: 900 })
    expect(stats).not.toHaveProperty('recent')
    await stop()
    expect(stats).toMatchObject({ phase: 'Stopped', inFlight: 0, cancelled: 3 })
  })

  it('grows immediately, drains excess workers and applies the latest mix without recalibrating', async () => {
    const { live, stats, fetch, finish, stop } = await start(2)
    live.parallel = 4
    await nextTick()
    expect(stats.inFlight).toBe(4)
    live.parallel = 1
    live.prefill.from = live.prefill.to = 256
    live.decode.from = live.decode.to = 80
    live.ignoreEos = false
    for (let i = 0; i < 3; i++) await finish()
    expect(fetch).toHaveBeenCalledTimes(6)
    expect(stats.inFlight).toBe(1)
    await finish()
    expect(fetch).toHaveBeenCalledTimes(7)
    const body = JSON.parse(String(fetch.mock.lastCall![1].body))
    expect(body).not.toHaveProperty('ignore_eos')
    expect(body.max_tokens).toBe(80)
    expect(body.messages[0].content.split(' ')).toHaveLength(244)
    await stop()
    live.parallel = 8
    await nextTick()
    expect(fetch).toHaveBeenCalledTimes(7)
  })

  it('pauses on incomplete edits or a prompt below the calibrated minimum and resumes on correction', async () => {
    const { live, stats, fetch, finish, stop } = await start(1)
    live.decode.to = 0
    await finish()
    expect(stats.pausedReason).toMatch(/Decode/)
    live.decode.to = 32
    live.prefill.from = 10
    await nextTick()
    expect(stats.pausedReason).toMatch(/13 tokens/)
    expect(fetch).toHaveBeenCalledTimes(3)
    live.prefill.from = 128
    await nextTick()
    expect(stats.pausedReason).toBeNull()
    expect(fetch).toHaveBeenCalledTimes(4)
    await stop()
  })

  it('waits independently from each response and adjusts running timers from their original start', async () => {
    vi.useFakeTimers()
    const { live, stats, fetch, finish, stop } = await start(2, true)
    await finish()
    await vi.advanceTimersByTimeAsync(50)
    await finish()
    expect(stats).toMatchObject({ waiting: 2, inFlight: 0 })
    await vi.advanceTimersByTimeAsync(49)
    expect(fetch).toHaveBeenCalledTimes(4)
    await vi.advanceTimersByTimeAsync(1)
    expect(stats).toMatchObject({ waiting: 1, inFlight: 1 })
    live.delayMs.from = live.delayMs.to = 60
    await nextTick()
    await vi.advanceTimersByTimeAsync(9)
    expect(fetch).toHaveBeenCalledTimes(5)
    await vi.advanceTimersByTimeAsync(1)
    expect(stats).toMatchObject({ waiting: 0, inFlight: 2 })
    await finish()
    live.delayMs.enabled = false
    await nextTick()
    expect(fetch).toHaveBeenCalledTimes(7)
    expect(stats).toMatchObject({ waiting: 0, inFlight: 2 })
    await stop()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('holds dispatch while changing to a log-uniform delay and reuses time already spent waiting', async () => {
    vi.useFakeTimers()
    const { live, stats, fetch, finish, stop } = await start(1, true)
    vi.spyOn(Math, 'random').mockReturnValue(0.5)
    live.delayMs.from = 0
    live.delayMs.to = 400
    await finish()
    live.delayMs.distribution = 'log-uniform'
    await nextTick()
    expect(stats.pausedReason).toMatch(/log-uniform/)
    await vi.advanceTimersByTimeAsync(50)
    live.delayMs.from = 25
    await nextTick()
    expect(stats.pausedReason).toBeNull()
    await vi.advanceTimersByTimeAsync(49)
    expect(fetch).toHaveBeenCalledTimes(3)
    await vi.advanceTimersByTimeAsync(1)
    expect(fetch).toHaveBeenCalledTimes(4)
    await stop()
  })

  it('discards surplus waits and stops while all workers are waiting', async () => {
    vi.useFakeTimers()
    const { live, stats, fetch, finish, stop } = await start(2)
    live.delayMs.enabled = true
    await finish()
    await finish()
    live.parallel = 1
    await nextTick()
    expect(stats).toMatchObject({ waiting: 1, inFlight: 0 })
    await stop()
    expect(stats).toMatchObject({ phase: 'Stopped', waiting: 0, cancelled: 0 })
    expect(vi.getTimerCount()).toBe(0)
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetch).toHaveBeenCalledTimes(4)
  })

  it('stops all workers and schedules no more requests after cancellation', async () => {
    const stats = initialLoadStats()
    const controller = new AbortController()
    const fetch = vi.fn((_url: string, init: RequestInit) =>
      new Promise<Response>((_, reject) => {
        expect(JSON.parse(String(init.body))).not.toHaveProperty('ignore_eos')
        init.signal!.addEventListener('abort', () => reject(init.signal!.reason))
        if (stats.inFlight === 3) controller.abort()
      }))
    fetch.mockResolvedValueOnce(reply(10, 1)).mockResolvedValueOnce(reply(138, 1))
    vi.stubGlobal('fetch', fetch)
    await runLoad({ ...plan, ignoreEos: false }, gateway, 'probe', controller, stats)
    expect(fetch).toHaveBeenCalledTimes(5)
    expect(stats).toMatchObject({ phase: 'Stopped', inFlight: 0, cancelled: 3, failed: 0 })
  })

  it('stops during calibration without starting the next request', async () => {
    const controller = new AbortController()
    const stats = initialLoadStats()
    const fetch = vi.fn().mockResolvedValueOnce(reply(10, 1))
    vi.stubGlobal('fetch', fetch)
    const done = runLoad(plan, gateway, 'probe', controller, stats)
    controller.abort()
    await done
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(stats).toMatchObject({ phase: 'Stopped', inFlight: 0, failed: 0 })
  })

  it('does not launch a batch if calibration fails', async () => {
    const fetch = vi.fn().mockResolvedValue(new Response('{"detail":"Key refused"}', { status: 403 }))
    vi.stubGlobal('fetch', fetch)
    const stats = initialLoadStats()
    await runLoad(plan, gateway, 'probe', new AbortController(), stats)
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(stats.phase).toBe('Failed')
    expect(stats.error).toContain('HTTP 403: Key refused')
  })

  it('reports a stream error after HTTP 200 and stops dispatching', async () => {
    const fetch = vi.fn().mockResolvedValueOnce(reply(12, 1)).mockResolvedValueOnce(reply(140, 1))
      .mockResolvedValueOnce(new Response('data: {"error":{"message":"engine stopped"}}\n\n'))
    vi.stubGlobal('fetch', fetch)
    const stats = initialLoadStats()
    await runLoad({ ...plan, parallel: 1 }, gateway, 'probe', new AbortController(), stats)
    expect(fetch).toHaveBeenCalledTimes(3)
    expect(stats.error).toContain('engine stopped')
    expect(stats).toMatchObject({ phase: 'Failed', inFlight: 0, failed: 1, completed: 0 })
  })
})
