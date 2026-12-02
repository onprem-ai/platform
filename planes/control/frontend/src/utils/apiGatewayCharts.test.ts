/**
 * The live per-model chart: which series the window offers, and which metric an
 * operator's choice selects.
 *
 * The descriptor is derived from the store's snapshot -- the same one the channel
 * pushes -- so the chart can never disagree with the endpoints sparkline about what the
 * gateway is doing. A model with no points in the window gets no chart, not a flat line
 * of invented zeroes.
 */

import { describe, expect, it } from 'vitest'
import { reactive } from 'vue'
import { useLiveStatsStore } from '@/stores/liveStats'
import type { ApiGatewaySparklinesSnapshot } from '@/stores/liveStats'
import { useApiGatewayCharts } from '@/utils/apiGatewayCharts'

const window: ApiGatewaySparklinesSnapshot = {
  generated_at: '2026-09-09T12:00:00Z',
  window_minutes: 15,
  window_minutes_choices: [3, 5, 10, 15],
  default_window_minutes: 5,
  window_start_timestamp: 0,
  window_end_timestamp: 900,
  bucket_seconds: 5,
  model_tokens: {
    series: [{ metric_name: 'model', labels: { model: 'qwen3.8-27b' }, points: [{ timestamp: 100, value: 2.5 }] }],
  },
  model_requests: {
    series: [{ metric_name: 'model', labels: { model: 'qwen3.8-27b' }, points: [{ timestamp: 100, value: 4 }] }],
  },
  model_data_rate: {
    series: [{ metric_name: 'model', labels: { model: 'qwen3.8-27b' }, points: [{ timestamp: 100, value: 10 }] }],
  },
  gateway_data_rate: {
    series: [{ metric_name: 'gateway', labels: {}, points: [{ timestamp: 100, value: 10 }] }],
  },
}

type Store = ReturnType<typeof useLiveStatsStore>

function storeWith(snapshot: ApiGatewaySparklinesSnapshot | null): Store {
  return { apiGatewaySparklines: snapshot } as unknown as Store
}

describe('the live per-model chart', () => {
  it('offers the tokens bundle for a model the window covers, with the window length', () => {
    const fakeStore = reactive(storeWith(window))
    const charts = useApiGatewayCharts(fakeStore)

    const descriptor = charts.getModelChartDescriptor('qwen3.8-27b')

    expect(descriptor).not.toBeNull()
    expect(descriptor!.metric).toBe('tokens')
    expect(descriptor!.points).toEqual([{ timestamp: 100, value: 2.5 }])
    expect(descriptor!.availableMetrics).toEqual(['tokens', 'requests', 'dataRate'])
    expect(descriptor!.windowMinutes).toBe(15)
  })

  it('spans the whole window with one-bucket bars, however little of it the points cover', () => {
    // One point at t=100 of a 0..900 window: the axis is the window, not the point.
    const charts = useApiGatewayCharts(reactive(storeWith(window)))

    const descriptor = charts.getModelChartDescriptor('qwen3.8-27b')

    expect(descriptor!.xDomain).toEqual([0, 900])
    expect(descriptor!.bucketSeconds).toBe(5)
    expect(charts.windowXDomain.value).toEqual([0, 900])
    expect(charts.windowBucketSeconds.value).toBe(5)
  })

  it('a model the window does not cover gets no chart, not a flat line of zeroes', () => {
    const charts = useApiGatewayCharts(reactive(storeWith(window)))

    expect(charts.getModelChartDescriptor('a-quiet-model')).toBeNull()
  })

  it('no window yet is no chart, and no exception', () => {
    const charts = useApiGatewayCharts(reactive(storeWith(null)))

    expect(charts.getModelChartDescriptor('qwen3.8-27b')).toBeNull()
  })

  it('the metric choice selects the bundle, and survives a new snapshot', () => {
    const store = reactive(storeWith(window))
    const charts = useApiGatewayCharts(store)

    charts.setModelChartMetric('qwen3.8-27b', 'dataRate')
    expect(charts.getModelChartDescriptor('qwen3.8-27b')!.points).toEqual([
      { timestamp: 100, value: 10 },
    ])

    // The next push of the window keeps the operator's choice.
    store.apiGatewaySparklines = { ...window, generated_at: '2026-09-09T12:00:05Z' }
    expect(charts.getModelChartDescriptor('qwen3.8-27b')!.metric).toBe('dataRate')
  })

  it('exposes the aggregate gateway traffic for the endpoints sparkline', () => {
    const charts = useApiGatewayCharts(reactive(storeWith(window)))

    expect(charts.gatewayDataRate.value?.series[0]?.points).toEqual([{ timestamp: 100, value: 10 }])
  })
})
