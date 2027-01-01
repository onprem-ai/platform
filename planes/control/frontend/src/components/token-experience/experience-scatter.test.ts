import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import ExperienceScatter from './ExperienceScatter.vue'
import { drawScatter, pointAt, scatterLayout, scatterWindow } from './experience-scatter'
import type { RequestTiming } from './measurements'

const date = (seconds: number) => new Date(seconds * 1000).toISOString()
const row: RequestTiming = {
  request_id: 'first', routing_model_id: 'model', inference_service_id: 'service', inference_service_replica_id: 'a',
  started_at: date(110), ended_at: date(130), time_to_first_token_seconds: 0.5,
  output_tokens: 49, decode_tokens_per_second: 20, outcome: 'served', http_status: 200, failure: null, progress: [],
}
const later = {
  ...row, request_id: 'later', inference_service_replica_id: 'b', ended_at: date(250),
  time_to_first_token_seconds: 20, output_tokens: 1600, decode_tokens_per_second: 500,
}
const focus = { service: 'service', replica: 'a', label: 'Node A' }
const snapshot = (requests: RequestTiming[], now = 400) =>
  scatterWindow({ requests, as_of: date(now), summary_seconds: 300 })

describe('User experience scatter plots', () => {
  it('shares measured requests in completion order and keeps the best values at the top on both scales', () => {
    const samples = snapshot([
      later, { ...row, ended_at: null }, { ...row, time_to_first_token_seconds: null },
      { ...row, decode_tokens_per_second: null }, row,
    ])
    expect(samples.samples.map(s => s.row)).toEqual([row, later])
    const speed = scatterLayout(samples, 'decode_tokens_per_second', 778)
    const wait = scatterLayout(samples, 'time_to_first_token_seconds', 778)
    expect(speed.points.map(p => p.x)).toEqual([expect.closeTo(102), expect.closeTo(342)])
    expect(wait.points.map(p => p.x)).toEqual([expect.closeTo(102), expect.closeTo(342)])
    expect(speed.points.map(p => p.radius)).toEqual([3.5, 7])
    expect(speed.points[1].y).toBeLessThan(speed.points[0].y)
    expect(speed.points[1].y).toBeGreaterThan(10)
    expect(wait.points[1].y).toBeGreaterThan(wait.points[0].y)
    expect(wait.points.map(p => p.tone)).toEqual(['fast', 'slow'])
    expect(speed.times.map(t => t.minutes)).toEqual([5, 4, 3, 2, 1, 0])
  })

  it('picks the topmost visible point under the pointer, including dimmed requests', () => {
    const overlap = { ...row, request_id: 'overlap', inference_service_replica_id: 'b' }
    const { points } = scatterLayout(snapshot([row, overlap, later]), 'decode_tokens_per_second', 778)
    const [first, second, third] = points
    expect(pointAt(points, first.x, first.y)).toBe(second)
    expect(pointAt(points, first.x, first.y, focus)).toBe(first)
    expect(pointAt(points, third.x - 9, third.y, focus)).toBe(third)
    expect(pointAt(points, third.x + 9, third.y, focus)).toBe(third)
    expect(pointAt(points, third.x + 8, third.y + 8, focus)).toBeNull()
    expect(pointAt(points, first.x, first.y + 7)).toBeNull()
    expect(pointAt([], 50, 20)).toBeNull()
  })

  it('paints the chosen replica on top and breaks the median where samples are missing', () => {
    const layout = scatterLayout(snapshot([row, later]), 'decode_tokens_per_second', 778)
    const dots: number[][] = []
    const paths: string[] = []
    let path = ''
    const ctx = {
      canvas: document.createElement('canvas'), globalAlpha: 1,
      clearRect() {}, fillRect() {}, setLineDash() {}, fill() {},
      arc(x: number, y: number, radius: number) { dots.push([x, y, radius, this.globalAlpha]) },
      beginPath() { path = '' },
      moveTo() { path += 'M' },
      lineTo() { path += 'L' },
      stroke() { paths.push(path) },
    }
    const medians = [120, 125, 135, 140].map(t => ({
      at: date(t), decode_tokens_per_second: 15, time_to_first_token_seconds: 2,
    }))
    drawScatter(ctx as unknown as CanvasRenderingContext2D, layout, medians, focus)
    expect(dots).toEqual([[342, layout.y(500), 7, 0.12], [expect.closeTo(102), layout.y(20), 3.5, 0.76]])
    expect(paths.slice(-2)).toEqual(['MLML', 'MLML'])
    expect(ctx.globalAlpha).toBe(1)
  })

  it.each(['decode_tokens_per_second', 'time_to_first_token_seconds'] as const)(
    'keeps keyboard inspection on the same %s request across snapshots until it expires', async metric => {
      const plot = mount(ExperienceScatter, { props: { metric, window: snapshot([later, row]), focus } })
      try {
        const tooltip = () => plot.get('[role="tooltip"]').text()
        await plot.trigger('keydown.left')
        expect(tooltip()).toContain('#later')
        await plot.trigger('keydown.left')
        expect(tooltip()).toContain('#first')
        await plot.setProps({ window: snapshot([{ ...row, output_tokens: 77 }, later], 405) })
        expect(tooltip()).toContain('#first')
        expect(tooltip()).toContain('77')
        await plot.setProps({ window: snapshot([later], 440) })
        expect(plot.find('[role="tooltip"]').exists()).toBe(false)
        await plot.trigger('keydown.right')
        expect(tooltip()).toContain('#later')
        await plot.trigger('keydown.esc')
        expect(plot.find('[role="tooltip"]').exists()).toBe(false)
      } finally {
        plot.unmount()
      }
    },
  )
})
