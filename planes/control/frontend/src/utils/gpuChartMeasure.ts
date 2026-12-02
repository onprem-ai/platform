/**
 * Which GPU measure the Servers page's GPU charts draw beside the power bars: one choice
 * for the whole page, picked from any server's chart menu and kept in this browser, the
 * way the API gateway charts keep their unit.
 */

import { ref } from 'vue'

export type GpuChartMeasure = 'temperature' | 'utilization' | 'sm' | 'memoryBandwidth'

/** Each measure's field in the control plane's `GpuUsageHistory`, and how it is shown. */
export const GPU_CHART_MEASURES: Record<
  GpuChartMeasure,
  {
    field:
      | 'temperature_celsius'
      | 'utilization_percent'
      | 'sm_utilization_percent'
      | 'memory_bandwidth_utilization_percent'
    menuLabel: string
    seriesLabel: string
    unit: string
    yDomain: [number, number]
  }
> = {
  temperature: {
    field: 'temperature_celsius',
    menuLabel: 'Temperature',
    seriesLabel: 'temperature',
    unit: ' °C',
    yDomain: [10, 90],
  },
  utilization: {
    field: 'utilization_percent',
    menuLabel: 'Utilization',
    seriesLabel: 'utilization',
    unit: ' %',
    yDomain: [0, 100],
  },
  sm: {
    field: 'sm_utilization_percent',
    menuLabel: 'Compute (SM)',
    seriesLabel: 'compute',
    unit: ' %',
    yDomain: [0, 100],
  },
  memoryBandwidth: {
    field: 'memory_bandwidth_utilization_percent',
    menuLabel: 'Memory bandwidth',
    seriesLabel: 'memory bandwidth',
    unit: ' %',
    yDomain: [0, 100],
  },
}

export const GPU_CHART_MEASURE_ORDER: GpuChartMeasure[] = [
  'temperature',
  'utilization',
  'sm',
  'memoryBandwidth',
]

const STORAGE_KEY = 'servers-gpu-chart-measure'

function storedMeasure(): GpuChartMeasure {
  try {
    const stored = localStorage.getItem(STORAGE_KEY)
    if (stored && (GPU_CHART_MEASURE_ORDER as string[]).includes(stored)) {
      return stored as GpuChartMeasure
    }
  } catch {
    // Invalid browser state must not prevent the charts from rendering.
  }
  return 'temperature'
}

/** One choice for every GPU chart on the page: a module-level ref, so every chart reads
 * and changes the same one. */
const measure = ref<GpuChartMeasure>(storedMeasure())

export function useGpuChartMeasure() {
  function selectMeasure(next: GpuChartMeasure): void {
    measure.value = next
    try {
      localStorage.setItem(STORAGE_KEY, next)
    } catch {
      // A browser that refuses storage keeps the choice for this visit.
    }
  }
  return { measure, selectMeasure }
}
