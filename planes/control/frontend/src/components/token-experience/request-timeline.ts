import { inFocus, type DeploymentFocus, type LaneItem } from './measurements'

const MAX_LANE_HEIGHT = 16
const MIN_LANE_HEIGHT = 3
const TARGET_HEIGHT = 384
const LEFT = 36
const RIGHT = 12

// Fit the lanes into the usual chart height, then grow with the page once
// the minimum is reached. Round boundaries, not the pitch, so a single new
// lane never causes a whole pixel of shrinkage across every row at once.
export function timelineAxis(width: number, from: number, now: number, lanes: number) {
  const content = Math.max(lanes * MIN_LANE_HEIGHT, Math.min(TARGET_HEIGHT, lanes * MAX_LANE_HEIGHT))
  const height = Math.max(96, content, Math.min(TARGET_HEIGHT, content + 4))
  const pitch = lanes ? content / lanes : MAX_LANE_HEIGHT
  const labelEvery = pitch >= 12 ? 1 : pitch >= 6 ? 2 : 5
  const edge = (i: number) => Math.round(i * pitch)
  function bar(i: number) {
    const start = edge(i)
    const end = edge(i + 1)
    const gap = Math.floor((end - start) / 4)
    return { top: start + gap, height: end - start - gap, gap }
  }
  function laneAt(y: number) {
    const i = Math.floor(y / pitch)
    // Adjust for the same whole-pixel boundaries used by the canvas.
    if (y < edge(i)) return i - 1
    return y >= edge(i + 1) ? i + 1 : i
  }

  const plot = Math.max(1, width - LEFT - RIGHT)
  const scale = plot / (now - from)
  const x = (time: number) => LEFT + Math.max(0, Math.min(plot, (time - from) * scale))
  const count = Math.max(2, Math.min(10, Math.floor(plot / 88)))
  const ticks = Array.from({ length: count + 1 }, (_, i) => from + i / count * (now - from))
  return { width, from, now, x, ticks, plot, height, pitch, bar, laneAt, labelEvery }
}
type Axis = ReturnType<typeof timelineAxis>
type Bar = ReturnType<Axis['bar']>

export function timelineColors(dark: boolean) {
  return {
    waiting: dark ? '#ffd23f' : '#dda215',
    generating: '#7947d5',
    unanswered: dark ? '#ff5fa2' : '#de3978',
    unmeasured: dark ? '#8fa6bd' : '#728ba3',
  }
}
type Colors = ReturnType<typeof timelineColors>

// Requests in a lane do not overlap. Find the last start under the pointer,
// then reject the gaps between requests and the gutters between lanes.
export function requestAt(byLane: LaneItem[][], axis: Axis, x: number, y: number) {
  const index = axis.laneAt(y)
  const lane = byLane[index]
  if (!lane || y < axis.bar(index).top || x < LEFT || x > LEFT + axis.plot + 2) return null
  let lo = 0
  let hi = lane.length
  while (lo < hi) {
    const mid = (lo + hi) >>> 1
    if (axis.x(lane[mid].start) <= x) lo = mid + 1
    else hi = mid
  }
  const item = lane[lo - 1]
  return item && x <= Math.max(axis.x(item.start) + 2, axis.x(item.end)) ? item : null
}

// Only combine progress samples that end in the same pixel of one request.
// Waiting and error marks are separate, even when a call is very short.
function drawGeneration(
  ctx: CanvasRenderingContext2D, { row, end }: LaneItem, first: number, axis: Axis, bar: Bar, opacity: number,
) {
  const { x, from, now } = axis
  let cursor = first
  let count = 0
  for (let i = 0; i < row.progress.length; i++) {
    const [observed, events] = row.progress[i]
    if (observed <= cursor) continue
    const until = Math.min(end, observed)
    if (until <= from) {
      cursor = until
      continue
    }
    count += events
    const next = row.progress[i + 1]
    if (until < end && next && Math.floor(x(until)) === Math.floor(x(Math.min(next[0], end)))) continue
    const rate = count * 1000 / Math.max(200, until - cursor)
    ctx.globalAlpha = opacity * (0.32 + 0.68 * Math.min(1, rate / 40))
    ctx.fillRect(x(cursor), bar.top, Math.max(1, x(until) - x(cursor)), bar.height)
    cursor = until
    count = 0
    if (cursor >= end) break
  }
  if ((cursor < end || first === end) && cursor <= now) {
    ctx.globalAlpha = opacity * 0.55
    ctx.fillRect(x(cursor), bar.top, Math.max(1, x(end) - x(cursor)), bar.height)
  }
}

function drawRequest(
  ctx: CanvasRenderingContext2D, item: LaneItem, axis: Axis, bar: Bar, colors: Colors, opacity: number,
) {
  const { row, start, first, end } = item
  const { x, from, now } = axis
  const left = x(start)
  const right = x(end)
  ctx.globalAlpha = opacity
  if (first === null) {
    const unknown = row.outcome === 'served' && row.output_tokens !== 0
    ctx.fillStyle = row.outcome === 'running' ? colors.waiting : unknown ? colors.unmeasured : colors.unanswered
    ctx.fillRect(left, bar.top, Math.max(1.5, right - left), bar.height)
  } else {
    ctx.fillStyle = colors.generating
    drawGeneration(ctx, item, first, axis, bar, opacity)
    if (first > start && first >= from) {
      ctx.fillStyle = colors.waiting
      ctx.globalAlpha = opacity
      ctx.fillRect(left, bar.top, Math.max(1, x(first) - left), bar.height)
    }
  }
  if (end <= now && (row.outcome === 'failed' || row.outcome === 'aborted')) {
    ctx.fillStyle = colors.unanswered
    ctx.globalAlpha = opacity
    ctx.fillRect(right - 1, bar.top, 2, bar.height)
  }
}

export function drawTimeline(
  ctx: CanvasRenderingContext2D, byLane: LaneItem[][], axis: Axis, colors: Colors,
  { top, bottom, focus, highlight }: {
    top: number; bottom: number; focus?: DeploymentFocus | null; highlight?: LaneItem | null
  },
) {
  const style = getComputedStyle(ctx.canvas)
  const first = Math.max(0, axis.laneAt(top))
  const after = Math.min(byLane.length, axis.laneAt(bottom - 1) + 1)
  ctx.clearRect(0, top, axis.width, bottom - top)
  ctx.fillStyle = style.getPropertyValue('--muted')
  ctx.fillRect(LEFT, top, axis.plot, bottom - top)
  ctx.fillStyle = style.color
  ctx.globalAlpha = 0.12
  for (const tick of axis.ticks) ctx.fillRect(axis.x(tick), top, 1, bottom - top)
  ctx.font = '10px ' + style.fontFamily
  ctx.textAlign = 'right'
  const card = style.getPropertyValue('--card')
  for (let lane = first; lane < after; lane++) {
    const bar = axis.bar(lane)
    if ((lane + 1) % axis.labelEvery === 0) {
      ctx.globalAlpha = 0.7
      ctx.fillStyle = style.color
      const baseline = Math.min(axis.height - 2, Math.round(bar.top + bar.height / 2) + 3)
      ctx.fillText(String(lane + 1), 25, baseline)
    }
    for (const item of byLane[lane]) {
      const opacity = item === highlight || inFocus(item.row, focus) ? 1 : 0.16
      drawRequest(ctx, item, axis, bar, colors, opacity)
    }
    // At the minimum height, tint the boundary instead of losing a pixel of the bar.
    ctx.globalAlpha = bar.gap ? 1 : 0.25
    ctx.fillStyle = card
    ctx.fillRect(LEFT, bar.top - Math.ceil(bar.gap / 2), axis.plot, 1)
  }
  ctx.globalAlpha = 1
}
