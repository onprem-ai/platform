export interface RequestTiming {
  request_id: string
  routing_model_id: string | null
  inference_service_id: string | null
  inference_service_replica_id: string | null
  started_at: string
  ended_at: string | null
  time_to_first_token_seconds: number | null
  output_tokens: number | null
  decode_tokens_per_second: number | null
  http_status: number | null
  outcome: 'served' | 'running' | 'failed' | 'aborted'
  failure: string | null
  progress: [number, number][]
}

export interface Spread { p10: number; p50: number; p90: number }
export interface ExperienceSeries {
  as_of: string
  summary_seconds: number
  measured_requests: number
  decode_tokens_per_second: Spread | null
  time_to_first_token_seconds: Spread | null
  running_requests: number
  failed_requests: number
  aborted_requests: number
  truncated: boolean
  request_count: number
  medians: { at: string; decode_tokens_per_second: number; time_to_first_token_seconds: number }[]
}

export interface TokenExperience extends ExperienceSeries {
  requests: RequestTiming[]
  by_service: Record<string, ExperienceSeries>
  by_replica: Record<string, ExperienceSeries>
}

export interface DeploymentFocus {
  service: string
  replica: string | null
  label: string
}

export function inFocus(row: RequestTiming, focus?: DeploymentFocus | null): boolean {
  return !focus || (row.inference_service_id === focus.service &&
    (focus.replica === null || focus.replica === row.inference_service_replica_id))
}

export function focusedSeries(data: TokenExperience, focus?: DeploymentFocus | null): ExperienceSeries | null {
  if (!focus) return data
  return (focus.replica ? data.by_replica?.[focus.replica] : data.by_service?.[focus.service]) ?? null
}

export type Metric = 'decode_tokens_per_second' | 'time_to_first_token_seconds'
export type Band = { from: number; label: string; tone: string }
interface Scale {
  heading: string
  unit: string
  min: number
  max: number
  ticks: number[]
  reversed: boolean
  bands: Band[]
}

export const scales: Record<Metric, Scale> = {
  decode_tokens_per_second: {
    heading: 'Decode speed', unit: 'tokens/sec', min: 1, max: 200, reversed: false,
    ticks: [1, 5, 10, 20, 40, 100, 200],
    bands: [
      { from: 0, label: 'Slower than reading', tone: 'slow' },
      { from: 5, label: 'Reading pace', tone: 'low' },
      { from: 10, label: 'Comfortable to read', tone: 'mid' },
      { from: 20, label: 'Faster than reading', tone: 'high' },
      { from: 40, label: 'Interactive target', tone: 'fast' },
    ],
  },
  time_to_first_token_seconds: {
    heading: 'Time to first token', unit: 'sec', min: 0.1, max: 60, reversed: true,
    ticks: [0.1, 1, 10, 60],
    bands: [
      { from: 0, label: 'Flow holds', tone: 'fast' },
      { from: 1, label: 'Noticeable wait', tone: 'mid' },
      { from: 10, label: 'Attention lost', tone: 'slow' },
    ],
  },
}

export function bandFor(scale: Scale, value: number) {
  return scale.bands.filter(band => value >= band.from).at(-1) ?? scale.bands[0]
}

// Both logarithmic scales put the better result at the top or on the right.
export function position(scale: Scale, value: number, max = scale.max): number {
  const ratio = Math.log(Math.max(scale.min, value) / scale.min) / Math.log(max / scale.min)
  return scale.reversed ? 1 - Math.min(1, ratio) : Math.min(1, ratio)
}

export function format(value: number | null): string {
  return value === null ? 'N/A' : Number(value.toFixed(value < 1 ? 2 : 1)).toString()
}

export function clock(ms: number): string {
  return new Date(ms).toISOString().slice(11, 19)
}

export interface LaneItem {
  row: RequestTiming
  start: number
  end: number
  first: number | null
  lane: number
}

// Each bar reuses the first available lane. Two requests touching at an end
// share a lane. A request that spans the left edge keeps its real start.
export function pack(rows: RequestTiming[], from: number, now: number) {
  const ends: number[] = []
  const byLane: LaneItem[][] = []
  const items: LaneItem[] = []
  for (const row of rows) {
    const start = Date.parse(row.started_at)
    const end = row.ended_at === null ? now : Date.parse(row.ended_at)
    if (end < from || start > now) continue
    let lane = ends.findIndex(last => last <= start)
    if (lane < 0) {
      lane = ends.length
      byLane.push([])
    }
    ends[lane] = end
    const wait = row.time_to_first_token_seconds
    const item = { row, start, end, first: wait === null ? null : start + wait * 1000, lane }
    items.push(item)
    byLane[lane].push(item)
  }
  return { items, lanes: ends.length, byLane }
}
