/**
 * Metric-stat builders for the playground metrics bar.
 *
 * PlaygroundMetricsBar is purely presentational (renders MetricStat[]);
 * each panel builds the stats that make sense for its request type here,
 * so the formatting rules live in ONE place:
 * - chat/LLM:       elapsed, TTFT, tokens in/out, prompt tok/s, out tok/s
 * - passthrough-json: elapsed only (passthrough APIs expose no token usage)
 * - transcription:  elapsed + realtime factor (audio seconds / elapsed seconds)
 */
import type { PlaygroundStreamMetrics } from '@/composables/usePlaygroundChat'

export interface MetricStat {
  label: string
  value: string
  title: string
}

function formatSeconds(ms: number | null): string {
  if (ms === null) return '--'
  return `${(ms / 1000).toFixed(2)}s`
}

// The ~ prefix marks char-based estimates; it disappears once the real
// usage numbers from the API replace them at stream completion.
function formatTokenValue(tokens: number | null, estimated: boolean): string {
  if (tokens === null) return '--'
  return `${estimated ? '~' : ''}${Math.round(tokens)}`
}

function formatRate(rate: number | null, estimated: boolean): string {
  if (rate === null) return '--'
  return `${estimated ? '~' : ''}${rate.toFixed(1)}/s`
}

export function chatMetricsHaveMeasurement(metrics: PlaygroundStreamMetrics): boolean {
  return metrics.isStreaming || metrics.elapsedMs > 0
}

export function buildChatMetricStats(metrics: PlaygroundStreamMetrics): MetricStat[] {
  const estimated = metrics.tokenCountsAreEstimated
  return [
    {
      label: 'elapsed',
      value: chatMetricsHaveMeasurement(metrics) ? formatSeconds(metrics.elapsedMs) : '--',
      title: 'Total elapsed time',
    },
    {
      label: 'ttft',
      value: formatSeconds(metrics.ttftMs),
      title: 'Time to first token (first streamed chunk)',
    },
    {
      label: 'in tok',
      value: formatTokenValue(metrics.inputTokens, estimated),
      title: 'Prompt tokens (~ while estimated from characters)',
    },
    {
      label: 'out tok',
      value: formatTokenValue(metrics.outputTokens, estimated),
      title: 'Completion tokens (~ while estimated from characters)',
    },
    {
      label: 'prompt tok/s',
      value: formatRate(metrics.promptTokensPerSecond, estimated),
      title: 'Prompt tokens / TTFT seconds -- prefill throughput',
    },
    {
      label: 'out tok/s',
      value: formatRate(metrics.outputTokensPerSecond, estimated),
      title: 'Completion tokens / elapsed seconds -- decode throughput',
    },
  ]
}

export function buildElapsedStat(elapsedMs: number, hasMeasurement: boolean): MetricStat {
  return {
    label: 'elapsed',
    value: hasMeasurement ? formatSeconds(elapsedMs) : '--',
    title: 'Total elapsed time',
  }
}

/**
 * Realtime factor for transcription: audio seconds / processing seconds
 * (2.0x = transcribed twice as fast as the audio plays). When the browser
 * could not read the audio duration the stat honestly shows "-", never a
 * fake number.
 */
export function buildRealtimeFactorStat(
  audioDurationSeconds: number | null,
  elapsedMs: number,
): MetricStat {
  const title =
    'Realtime factor: audio duration / processing time (2.0x = twice as fast as playback)'
  if (audioDurationSeconds === null || elapsedMs <= 0) {
    return { label: 'realtime factor', value: '-', title }
  }
  return {
    label: 'realtime factor',
    value: `${(audioDurationSeconds / (elapsedMs / 1000)).toFixed(2)}x`,
    title,
  }
}
