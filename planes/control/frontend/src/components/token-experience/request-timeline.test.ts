import { describe, expect, it } from 'vitest'
import { pack, type RequestTiming } from './measurements'
import { drawTimeline, requestAt, timelineAxis, timelineColors } from './request-timeline'

const axis = timelineAxis(1048, 0, 10000)
const colors = timelineColors(true)
const row: RequestTiming = {
  request_id: 'a', routing_model_id: null, inference_service_id: 'service', inference_service_replica_id: 'first',
  started_at: new Date(1000).toISOString(), ended_at: new Date(4000).toISOString(),
  time_to_first_token_seconds: 1, output_tokens: 80, decode_tokens_per_second: 40,
  outcome: 'served', http_status: 200, failure: null, progress: [[4000, 80]],
}

function recorder() {
  const bars: { x: number; y: number; width: number; color: string; opacity: number }[] = []
  const ctx = {
    canvas: document.createElement('canvas'),
    fillStyle: '', globalAlpha: 1,
    clearRect() {}, fillText() {},
    fillRect(x: number, y: number, width: number, height: number) {
      if (height === 12) bars.push({ x, y, width, color: this.fillStyle, opacity: this.globalAlpha })
    },
  }
  return { ctx: ctx as unknown as CanvasRenderingContext2D, bars }
}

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

  it('draws only the supplied viewport, at the actual scrolled lane coordinates', () => {
    const rows = Array.from({ length: 5000 }, (_, i) => ({ ...row, request_id: String(i) }))
    const { byLane } = pack(rows, 0, 10000)
    const { ctx, bars } = recorder()
    drawTimeline(ctx, byLane, axis, colors, { top: 3200, bottom: 3232 })
    expect(bars).toHaveLength(4)
    expect(bars.map(b => b.y)).toEqual([3204, 3204, 3220, 3220])
    expect(requestAt(byLane, axis, axis.x(1200), 3220)?.row.request_id).toBe('201')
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
