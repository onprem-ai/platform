import { describe, expect, it } from 'vitest'
import { pack, type RequestTiming } from './measurements'
import { drawTimeline, requestAt, timelineAxis, timelineColors } from './request-timeline'

const axis = timelineAxis(1048, 0, 10000, 4)
const colors = timelineColors(true)
const row: RequestTiming = {
  request_id: 'a', routing_model_id: null, inference_service_id: 'service', inference_service_replica_id: 'first',
  started_at: new Date(1000).toISOString(), ended_at: new Date(4000).toISOString(),
  time_to_first_token_seconds: 1, output_tokens: 80, decode_tokens_per_second: 40,
  outcome: 'served', http_status: 200, failure: null, progress: [[4000, 80]],
}

function recorder(barHeight = 12) {
  const bars: { x: number; y: number; width: number; color: string; opacity: number }[] = []
  const labels: string[] = []
  const ctx = {
    canvas: document.createElement('canvas'),
    fillStyle: '', globalAlpha: 1,
    clearRect() {}, fillText(label: string) { labels.push(label) },
    fillRect(x: number, y: number, width: number, height: number) {
      if (height === barHeight) bars.push({ x, y, width, color: this.fillStyle, opacity: this.globalAlpha })
    },
  }
  return { ctx: ctx as unknown as CanvasRenderingContext2D, bars, labels }
}

function request(id: string, start: number, end: number | null): RequestTiming {
  return {
    ...row, request_id: id, started_at: new Date(start).toISOString(),
    ended_at: end === null ? null : new Date(end).toISOString(), outcome: end === null ? 'running' : 'served',
  }
}

describe('Live lane assignments', () => {
  it('reserves survivors before reusing a gap, dropping expired IDs and empty trailing lanes', () => {
    const a = request('a', 0, 2000)
    const b = request('b', 1000, null)
    const c = request('c', 1500, 2000)
    const first = pack([a, b, c], 0, 4000)
    expect(first.items.map(i => i.lane)).toEqual([0, 1, 2])
    const next = pack([b, request('d', 4500, null)], 4000, 6000, first.laneById)
    expect(next.items.map(i => i.lane)).toEqual([1, 0])
    expect(next.laneById).toEqual(new Map([['b', 1], ['d', 0]]))
    expect(next.lanes).toBe(2)
    expect(next.items[0].end).toBe(6000)
    const empty = pack([], 6000, 8000, next.laneById)
    expect(empty.lanes).toBe(0)
    expect(empty.laneById.size).toBe(0)
  })

  it('fits delayed observations around pinned intervals and keeps pointer lookup in time order', () => {
    const a = request('a', 0, 2000)
    const b = request('b', 4000, 6000)
    const first = pack([a, b], 0, 6000)
    const next = pack([a, request('fits', 2000, 4000), request('overlaps', 3500, 5000), b], 0, 8000, first.laneById)
    expect(next.byLane[0].map(i => i.row.request_id)).toEqual(['a', 'fits', 'b'])
    expect(next.byLane[1].map(i => i.row.request_id)).toEqual(['overlaps'])
    expect(requestAt(next.byLane, axis, axis.x(4200), 9)?.row.request_id).toBe('b')
  })

  it('keeps simultaneous starts at the right edge separate until a completion frees the lane', () => {
    const a = request('a', 2000, null)
    const b = request('b', 2000, null)
    const first = pack([a, b], 0, 2000)
    expect(first.lanes).toBe(2)
    const next = pack([request('a', 2000, 4000), b, request('c', 4000, null)], 0, 4000, first.laneById)
    expect(next.items.map(i => i.lane)).toEqual([0, 1, 0])
  })

  it('resolves a corrected overlap without moving unrelated requests', () => {
    const a = request('a', 0, 2000)
    const b = request('b', 2000, 3000)
    const c = request('c', 3000, 4000)
    const first = pack([a, b, c], 0, 4000)
    const next = pack([request('a', 0, 2500), b, c], 0, 6000, first.laneById)
    expect(next.items.map(i => i.lane)).toEqual([0, 1, 0])
  })
})

describe('Request Concurrency canvas', () => {
  it('finds the exact request in the lane and excludes gutters and gaps', () => {
    const { byLane } = pack([
      row, { ...row, request_id: 'b' },
      { ...row, request_id: 'c', started_at: new Date(4000).toISOString(), ended_at: new Date(5500).toISOString() },
    ], 0, 10000)
    expect(requestAt(byLane, axis, axis.x(1200), 4)?.row.request_id).toBe('a')
    expect(requestAt(byLane, axis, axis.x(1200), 21)?.row.request_id).toBe('b')
    expect(requestAt(byLane, axis, axis.x(4000), 9)?.row.request_id).toBe('c')
    expect(requestAt(byLane, axis, axis.x(6000), 9)).toBeNull()
    expect(requestAt(byLane, axis, axis.x(1200), 17)).toBeNull()
    expect(requestAt(byLane, axis, axis.x(1200), 90)).toBeNull()
    expect(requestAt(byLane, axis, axis.x(800), 8)).toBeNull()
  })

  it.each([
    [0, 16, 96], [15, 16, 244], [24, 16, 384], [32, 12, 384], [64, 6, 384],
    [128, 3, 384], [244, 3, 732], [5000, 3, 15000],
  ])('fits %i lanes into the page without shrinking below three pixels', (lanes, pitch, height) => {
    const scale = timelineAxis(1048, 0, 10000, lanes)
    expect(scale.pitch).toBe(pitch)
    expect(scale.height).toBe(height)
    if (lanes > 0) {
      const last = scale.bar(lanes - 1)
      expect(last.top + last.height).toBeLessThanOrEqual(height)
      expect(last.height).toBeGreaterThanOrEqual(3)
    }
  })

  it('uses the same pixel boundaries for hit testing, bars and gaps at fractional lane heights', () => {
    for (const lanes of [25, 41, 83, 101, 127, 128]) {
      const scale = timelineAxis(1048, 0, 10000, lanes)
      const { byLane } = pack(Array.from({ length: lanes }, (_, i) => request(String(i), 1000, 4000)), 0, 10000)
      let last = 0
      for (let i = 0; i < lanes; i++) {
        const bar = scale.bar(i)
        expect(bar.height).toBeGreaterThanOrEqual(3)
        expect(bar.top - bar.gap).toBe(last)
        last = bar.top + bar.height
        for (const y of [bar.top, last - 0.01]) {
          expect(requestAt(byLane, scale, scale.x(2000), y)?.lane).toBe(i)
        }
        if (bar.gap) expect(requestAt(byLane, scale, scale.x(2000), bar.top - 1)).toBeNull()
      }
      expect(last).toBe(scale.height)
    }
  })

  it('draws only the page viewport and keeps labels readable at minimum height', () => {
    const rows = Array.from({ length: 5000 }, (_, i) => ({ ...row, request_id: String(i) }))
    const { byLane } = pack(rows, 0, 10000)
    const scale = timelineAxis(1048, 0, 10000, byLane.length)
    const { ctx, bars, labels } = recorder(3)
    drawTimeline(ctx, byLane, scale, colors, { top: 14970, bottom: 15000 })
    expect(bars).toHaveLength(20)
    expect(bars.at(-1)?.y).toBe(14997)
    expect(labels).toEqual(['4995', '5000'])
    expect(requestAt(byLane, scale, scale.x(1200), 14999)?.row.request_id).toBe('4999')
  })

  it('fades other replicas, keeping a selected request at full contrast', () => {
    const { byLane } = pack([row, { ...row, request_id: 'b', inference_service_replica_id: 'other' }], 0, 10000)
    const { ctx, bars } = recorder()
    const focus = { service: 'service', replica: 'first', label: 'First' }
    drawTimeline(ctx, byLane, axis, colors, { top: 0, bottom: 32, focus })
    expect(bars.map(b => b.opacity)).toEqual([1, 1, 0.16, 0.16])
    bars.length = 0
    drawTimeline(ctx, byLane, axis, colors, { top: 0, bottom: 32, focus, highlight: byLane[1][0] })
    expect(bars.map(b => b.opacity)).toEqual([1, 1, 1, 1])
  })

  it('merges subpixel generation samples and retains first-token and failure marks', () => {
    const { byLane } = pack([{
      ...row, outcome: 'failed', progress: [[3001, 10], [3003, 10], [3005, 21], [4000, 40]],
    }], 0, 10000)
    const { ctx, bars } = recorder()
    drawTimeline(ctx, byLane, axis, colors, { top: 0, bottom: 32 })
    expect(bars).toEqual([
      { color: colors.generating, x: 236, width: 100.5, y: 4, opacity: 1 },
      { color: colors.generating, x: 336.5, width: 99.5, y: 4, opacity: 1 },
      { color: colors.waiting, x: 136, width: 100, y: 4, opacity: 1 },
      { color: colors.unanswered, x: 435, width: 2, y: 4, opacity: 1 },
    ])
  })

  it('distinguishes unknown timing, still waiting, no answer and cancellation in the light theme', () => {
    const noFirst = { ...row, time_to_first_token_seconds: null, progress: [] }
    const { byLane } = pack([noFirst, { ...noFirst, outcome: 'running', ended_at: null },
      { ...noFirst, output_tokens: 0 }, { ...noFirst, outcome: 'aborted' }], 0, 10000)
    const { ctx, bars } = recorder()
    const light = timelineColors(false)
    drawTimeline(ctx, byLane, axis, light, { top: 0, bottom: 64 })
    expect(bars.map(b => b.color)).toEqual([
      light.unmeasured, light.waiting, light.unanswered, light.unanswered, light.unanswered,
    ])
    expect(bars.at(-1)?.width).toBe(2)
  })
})
