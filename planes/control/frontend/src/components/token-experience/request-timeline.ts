import { inFocus, type DeploymentFocus, type LaneItem } from './measurements'

export const ROW_HEIGHT = 16
export const BAR_TOP = 4
export const BAR_HEIGHT = 12
const LEFT = 36
const RIGHT = 12

export function timelineAxis(width: number, from: number, now: number) {
  const plot = Math.max(1, width - LEFT - RIGHT)
  const scale = plot / (now - from)
  const x = (time: number) => LEFT + Math.max(0, Math.min(plot, (time - from) * scale))
  const count = Math.max(2, Math.min(10, Math.floor(plot / 88)))
  const ticks = Array.from({ length: count + 1 }, (_, i) => from + i / count * (now - from))
  return { width, from, now, x, ticks, plot }
}
type Axis = ReturnType<typeof timelineAxis>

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
  const lane = byLane[Math.floor(y / ROW_HEIGHT)]
  if (!lane || y % ROW_HEIGHT < BAR_TOP || x < LEFT || x > LEFT + axis.plot + 2) return null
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
  ctx: CanvasRenderingContext2D, { row, end, lane }: LaneItem, first: number, axis: Axis, opacity: number,
) {
  const { x, from, now } = axis
  const y = lane * ROW_HEIGHT + BAR_TOP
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
    ctx.fillRect(x(cursor), y, Math.max(1, x(until) - x(cursor)), BAR_HEIGHT)
    cursor = until
    count = 0
    if (cursor >= end) break
  }
  if ((cursor < end || first === end) && cursor <= now) {
    ctx.globalAlpha = opacity * 0.55
    ctx.fillRect(x(cursor), y, Math.max(1, x(end) - x(cursor)), BAR_HEIGHT)
  }
}

function drawRequest(
  ctx: CanvasRenderingContext2D, item: LaneItem, axis: Axis, colors: Colors, opacity: number,
) {
  const { row, start, first, end } = item
  const { x, from, now } = axis
  const y = item.lane * ROW_HEIGHT + BAR_TOP
  const left = x(start)
  const right = x(end)
  ctx.globalAlpha = opacity
  if (first === null) {
    const unknown = row.outcome === 'served' && row.output_tokens !== 0
    ctx.fillStyle = row.outcome === 'running' ? colors.waiting : unknown ? colors.unmeasured : colors.unanswered
    ctx.fillRect(left, y, Math.max(1.5, right - left), BAR_HEIGHT)
  } else {
    ctx.fillStyle = colors.generating
    drawGeneration(ctx, item, first, axis, opacity)
    if (first > start && first >= from) {
      ctx.fillStyle = colors.waiting
      ctx.globalAlpha = opacity
      ctx.fillRect(left, y, Math.max(1, x(first) - left), BAR_HEIGHT)
    }
  }
  if (end <= now && (row.outcome === 'failed' || row.outcome === 'aborted')) {
    ctx.fillStyle = colors.unanswered
    ctx.globalAlpha = opacity
    ctx.fillRect(right - 1, y, 2, BAR_HEIGHT)
  }
}

export function drawTimeline(
  ctx: CanvasRenderingContext2D, byLane: LaneItem[][], axis: Axis, colors: Colors,
  { top, bottom, focus, highlight }: {
    top: number; bottom: number; focus?: DeploymentFocus | null; highlight?: LaneItem | null
  },
) {
  const style = getComputedStyle(ctx.canvas)
  const first = Math.max(0, Math.floor(top / ROW_HEIGHT))
  const after = Math.min(byLane.length, Math.ceil(bottom / ROW_HEIGHT))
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
    const y = (lane + 1) * ROW_HEIGHT
    ctx.globalAlpha = 0.7
    ctx.fillStyle = style.color
    ctx.fillText(String(lane + 1), 25, y - 3)
    ctx.globalAlpha = 1
    ctx.fillStyle = card
    ctx.fillRect(LEFT, y + 2, axis.plot, 1)
    for (const item of byLane[lane]) {
      drawRequest(ctx, item, axis, colors, item === highlight || inFocus(item.row, focus) ? 1 : 0.16)
    }
  }
  ctx.globalAlpha = 1
}
