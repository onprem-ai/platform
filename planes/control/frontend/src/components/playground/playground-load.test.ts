import { afterEach, describe, expect, it, vi } from 'vitest'
import { drawTokens, initialLoadStats, invalidPlan, runLoad, type LoadPlan } from './playground-load'

const plan: LoadPlan = {
  parallel: 3, total: 7, ignoreEos: true,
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

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('Playground load generator', () => {
  it('validates finite runs, integer token ranges and the whole context', () => {
    expect(invalidPlan(plan, 160)).toBeNull()
    expect(invalidPlan(plan, 159)).toMatch(/context/)
    for (const parallel of [0, -1, 1.5, Infinity, 129]) {
      expect(invalidPlan({ ...plan, parallel }, null)).toMatch(/parallel/)
    }
    expect(invalidPlan({ ...plan, total: 2 }, null)).toMatch(/Total/)
    expect(invalidPlan({ ...plan, decode: { ...plan.decode, to: 31 } }, null)).toMatch(/Decode/)
    expect(invalidPlan({ ...plan, prefill: { ...plan.prefill, from: 0 } }, null)).toMatch(/Prefill/)
  })

  it('samples both endpoints, fixed lengths and the geometric midpoint independently', () => {
    const random = vi.spyOn(Math, 'random')
    const range = { from: 16, to: 256, distribution: 'uniform' as const }
    expect(drawTokens(plan.prefill)).toBe(128)
    random.mockReturnValue(0)
    expect(drawTokens(range)).toBe(16)
    random.mockReturnValue(1 - Number.EPSILON)
    expect(drawTokens(range)).toBe(256)
    random.mockReturnValue(0.5)
    expect(drawTokens(range)).toBe(136)
    expect(drawTokens({ ...range, distribution: 'log-uniform' })).toBe(64)
  })

  it('calibrates two probes, fills the concurrency slots and reports actual usage', async () => {
    const stats = initialLoadStats()
    let peak = 0
    const prompts = new Set<string>()
    const fetch = vi.fn(async (url: string, init: RequestInit) => {
      const body = JSON.parse(String(init.body))
      expect(url).toBe('https://test.example/v1/chat/completions')
      expect(init.headers).toMatchObject({ Authorization: 'Bearer ___probe___' })
      expect(body).toMatchObject({
        model: 'probe', stream: true, ignore_eos: true, stream_options: { include_usage: true },
      })
      const prompt = body.messages[0].content
      const words = prompt.split(' ').length
      if (body.max_tokens === 1) return reply(words + 12, 1)
      expect(words).toBe(116)
      expect(body.max_tokens).toBe(32)
      prompts.add(prompt)
      peak = Math.max(peak, stats.inFlight)
      return reply(129, 30)
    })
    vi.stubGlobal('fetch', fetch)
    await runLoad(plan, gateway, 'probe', new AbortController(), stats)
    expect(stats).toMatchObject({ phase: 'Finished', completed: 7, inFlight: 0, failed: 0, input: 903, output: 210 })
    expect(prompts.size).toBe(7)
    expect(peak).toBe(3)
    expect(fetch).toHaveBeenCalledTimes(9)
    expect(stats.recent[0]).toMatchObject({ prefill: 128, decode: 32, input: 129, output: 30 })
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
