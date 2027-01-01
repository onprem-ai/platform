import {
  bandFor, inFocus, position, scales, type DeploymentFocus, type ExperienceSeries, type Metric,
  type RequestTiming, type TokenExperience,
} from './measurements'

const MAX_RADIUS = 7
const HIT_PADDING = 2.5 // Extend the hit area around small dots, in CSS pixels.
const LEFT = 42
const TOP = 10
export const SCATTER_HEIGHT = 214
const BOTTOM = SCATTER_HEIGHT - 25

// Both charts share one chronological list per snapshot. Changing deployment
// changes only the contrast and median, never the positions or keyboard order.
export function scatterWindow(data: Pick<TokenExperience, 'requests' | 'as_of' | 'summary_seconds'>) {
  const samples: { row: RequestTiming; end: number; radius: number }[] = []
  for (const row of data.requests) {
    if (row.ended_at === null || row.decode_tokens_per_second === null || row.time_to_first_token_seconds === null) continue
    samples.push({
      row, end: Date.parse(row.ended_at),
      radius: Math.min(MAX_RADIUS, 2.5 + Math.sqrt(row.output_tokens ?? 0) / 7),
    })
  }
  samples.sort((a, b) => a.end - b.end)
  return { samples, now: Date.parse(data.as_of), seconds: data.summary_seconds }
}
export type ScatterWindow = ReturnType<typeof scatterWindow>

export function scatterLayout({ samples, now, seconds }: ScatterWindow, metric: Metric, width: number) {
  const scale = scales[metric]
  const right = Math.max(LEFT + 30, width - (width > 500 ? 136 : 13))
  const x = (ms: number) => LEFT + (right - LEFT) * (1 - (now - ms) / (seconds * 1000))
  let max = scale.max
  for (const { row } of samples) max = Math.max(max, row[metric]! * 1.1)
  const y = (value: number) => BOTTOM - (BOTTOM - TOP) * position(scale, value, max)
  const bands = scale.bands.map((band, i) => {
    const a = y(band.from)
    const b = y(scale.bands[i + 1]?.from ?? max)
    return { ...band, y: Math.min(a, b), height: Math.abs(a - b) }
  })
  const ticks = scale.ticks.map(value => ({ value, y: y(value) }))
  const times = Array.from({ length: 6 }, (_, i) => {
    const minutes = seconds / 60 * (5 - i) / 5
    return { x: x(now - minutes * 60000), minutes }
  })
  const points = samples.map(({ row, end, radius }) => ({
    row, radius, x: x(end), y: y(row[metric]!), tone: bandFor(scale, row[metric]!).tone,
  }))
  return { width, left: LEFT, right, x, y, metric, bands, ticks, times, points }
}
type Layout = ReturnType<typeof scatterLayout>
export type ScatterPoint = Layout['points'][number]

// Search only the strip under the pointer, in reverse paint order. A focused
// point is on top of a dimmed one, even if its request finished earlier.
export function pointAt(points: ScatterPoint[], x: number, y: number, focus?: DeploymentFocus | null) {
  const reach = MAX_RADIUS + HIT_PADDING
  let lo = 0
  let hi = points.length
  while (lo < hi) {
    const mid = (lo + hi) >>> 1
    if (points[mid].x <= x + reach) lo = mid + 1
    else hi = mid
  }
  let dimmed: ScatterPoint | null = null
  for (let i = lo - 1; i >= 0 && points[i].x >= x - reach; i--) {
    const p = points[i]
    if ((p.x - x) ** 2 + (p.y - y) ** 2 > (p.radius + HIT_PADDING) ** 2) continue
    if (inFocus(p.row, focus)) return p
    dimmed ??= p
  }
  return dimmed
}

export function drawScatter(
  ctx: CanvasRenderingContext2D, layout: Layout, medians: ExperienceSeries['medians'] = [],
  focus?: DeploymentFocus | null,
) {
  const { width, right, bands, ticks, times, points, x, y, metric } = layout
  const style = getComputedStyle(ctx.canvas)
  const colors: Record<string, string> = {}
  ctx.clearRect(0, 0, width, SCATTER_HEIGHT)
  for (const band of bands) {
    colors[band.tone] = style.getPropertyValue('--experience-' + band.tone)
    ctx.fillStyle = colors[band.tone]
    ctx.globalAlpha = 0.095
    ctx.fillRect(LEFT, band.y, right - LEFT, band.height)
    ctx.globalAlpha = 1
    ctx.fillRect(right + 5, band.y + 1, 3, Math.max(0, band.height - 2))
  }
  ctx.strokeStyle = style.color
  ctx.lineWidth = 1
  ctx.globalAlpha = 0.13
  ctx.beginPath()
  for (const tick of ticks) {
    ctx.moveTo(LEFT, tick.y)
    ctx.lineTo(right, tick.y)
  }
  ctx.stroke()
  ctx.globalAlpha = 0.18
  ctx.setLineDash([2, 3])
  ctx.beginPath()
  for (const time of times) {
    ctx.moveTo(time.x, TOP)
    ctx.lineTo(time.x, BOTTOM)
  }
  ctx.stroke()
  ctx.setLineDash([])

  // Fill individually so overlapping requests build up contrast.
  function drawPoints(focused: boolean) {
    ctx.globalAlpha = focused ? 0.76 : 0.12
    for (const p of points) {
      if (focus && inFocus(p.row, focus) !== focused) continue
      ctx.fillStyle = colors[p.tone]
      ctx.beginPath()
      ctx.arc(p.x, p.y, p.radius, 0, Math.PI * 2)
      ctx.fill()
    }
  }
  if (focus) drawPoints(false)
  drawPoints(true)
  ctx.globalAlpha = 1

  // The server samples every five seconds. Leave gaps in the rolling median.
  ctx.beginPath()
  let last: number | undefined
  for (const sample of medians) {
    const at = Date.parse(sample.at)
    if (last === undefined || at - last > 5000) ctx.moveTo(x(at), y(sample[metric]))
    else ctx.lineTo(x(at), y(sample[metric]))
    last = at
  }
  ctx.strokeStyle = style.getPropertyValue('--card')
  ctx.lineWidth = 4
  ctx.stroke()
  ctx.strokeStyle = style.color
  ctx.lineWidth = 1.8
  ctx.stroke()
}
