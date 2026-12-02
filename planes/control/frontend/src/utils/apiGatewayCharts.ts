/**
 * The live per-model chart on the /apis page, fed by the `api_gateway_sparklines`
 * channel -- the API gateway's own traffic, appended to Redis in 2-second buckets and
 * merged across gateway instances by the control plane over the window the page picked.
 *
 * This is the present, not the record: nothing here queries VictoriaMetrics, because a
 * chart that waits on an ingest interval is a chart an operator watches not move. The
 * durable series are in VictoriaMetrics; the window exists so the page moves in seconds.
 *
 * The metric choice persists per model in localStorage, as it did before: an operator
 * comparing tokens across deployments sets it once and it stays set.
 */

import { computed, ref, watch } from 'vue'
import { useLiveStatsStore, useLiveStream } from '@/stores/liveStats'
import type { ApiGatewayMultiSeriesResponse } from '@/stores/liveStats'

export type ModelChartMetric = 'tokens' | 'requests' | 'dataRate'

/** Everything the chart component renders. */
export interface ModelChartDescriptor {
  /** Value of the series' `model` label. */
  seriesKey: string
  metric: ModelChartMetric
  availableMetrics: ModelChartMetric[]
  points: { timestamp: number; value: number }[]
  windowMinutes: number
  /** The time axis: the whole window, not the span the points happen to cover. */
  xDomain: [number, number]
  /** One bar per bucket step, so a bar is the same width at any fill of the window. */
  bucketSeconds: number
}

const METRIC_STORAGE_KEY = 'deployed-model-chart-metric'

/** The snapshot fields that carry a per-model series bundle. */
type ModelSeriesBundle = 'model_tokens' | 'model_requests' | 'model_data_rate'

const METRIC_BUNDLES: Record<ModelChartMetric, ModelSeriesBundle> = {
  tokens: 'model_tokens',
  requests: 'model_requests',
  dataRate: 'model_data_rate',
}

const AVAILABLE_METRICS: ModelChartMetric[] = ['tokens', 'requests', 'dataRate']

function loadStoredChoices(): Record<string, ModelChartMetric> {
  try {
    const stored = localStorage.getItem(METRIC_STORAGE_KEY)
    if (stored) return JSON.parse(stored) as Record<string, ModelChartMetric>
  } catch {
    // Invalid browser state must not prevent live charts from rendering.
  }
  return {}
}

export function useApiGatewayCharts(store?: ReturnType<typeof useLiveStatsStore>) {
  // The store is injectable so a test can hand the composable a snapshot directly;
  // production always goes through the shared live-stream store.
  const liveStats = store ?? useLiveStream('api_gateway_sparklines')
  const metricChoices = ref<Record<string, ModelChartMetric>>(loadStoredChoices())

  watch(
    () => liveStats.apiGatewaySparklines,
    () => {
      // The snapshot replaces the window wholesale; the metric choices are the
      // operator's, not the data's, and survive.
    },
    { immediate: true },
  )

  function setModelChartMetric(seriesKey: string, metric: ModelChartMetric): void {
    metricChoices.value = { ...metricChoices.value, [seriesKey]: metric }
    localStorage.setItem(METRIC_STORAGE_KEY, JSON.stringify(metricChoices.value))
  }

  function seriesFor(
    bundle: ApiGatewayMultiSeriesResponse | undefined,
    seriesKey: string,
  ): { timestamp: number; value: number }[] {
    const series = bundle?.series.find(
      (candidate) => candidate.labels?.model === seriesKey,
    )
    return series?.points ?? []
  }

  function getModelChartDescriptor(routingModelId: string): ModelChartDescriptor | null {
    const snapshot = liveStats.apiGatewaySparklines
    if (snapshot === null) return null
    const stored = metricChoices.value[routingModelId]
    const metric =
      stored && AVAILABLE_METRICS.includes(stored) ? stored : AVAILABLE_METRICS[0]
    // A model the window does not cover gets no chart: an empty-points chart is a flat
    // line of zeroes the window never reported. The waiting state on the page says the
    // truth -- nothing has been counted for this model in the window.
    const hasAnySeries = AVAILABLE_METRICS.some((candidate) =>
      seriesFor(snapshot[METRIC_BUNDLES[candidate]], routingModelId).length > 0,
    )
    if (!hasAnySeries) return null
    return {
      seriesKey: routingModelId,
      metric,
      availableMetrics: AVAILABLE_METRICS,
      points: seriesFor(snapshot[METRIC_BUNDLES[metric]], routingModelId),
      windowMinutes: snapshot.window_minutes,
      xDomain: [snapshot.window_start_timestamp, snapshot.window_end_timestamp],
      bucketSeconds: snapshot.bucket_seconds,
    }
  }

  /** The aggregate gateway traffic series, for the endpoints section's sparkline. */
  const gatewayDataRate = computed(() => liveStats.apiGatewaySparklines?.gateway_data_rate ?? null)

  /** The window's time axis and bucket step, shared by every chart of the window. */
  const windowXDomain = computed<[number, number] | null>(() => {
    const snapshot = liveStats.apiGatewaySparklines
    return snapshot === null
      ? null
      : [snapshot.window_start_timestamp, snapshot.window_end_timestamp]
  })
  const windowBucketSeconds = computed(() => liveStats.apiGatewaySparklines?.bucket_seconds ?? null)

  return {
    getModelChartDescriptor,
    setModelChartMetric,
    gatewayDataRate,
    windowXDomain,
    windowBucketSeconds,
  }
}
