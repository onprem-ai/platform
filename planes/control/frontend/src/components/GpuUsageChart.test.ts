import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'

// The chart library measures and animates in the browser; under the test DOM it leaves
// timers running past the test. The chart's own drawing is not what these tests read.
vi.mock('@unovis/vue', () => ({
  VisXYContainer: { template: '<div><slot /></div>' },
  VisLine: { name: 'VisLine', props: ['y'], template: '<div />' },
  VisStackedBar: { template: '<div />' },
}))
import GpuUsageChart from './GpuUsageChart.vue'
import { useGpuChartMeasure } from '@/utils/gpuChartMeasure'
import type { GpuUsageHistory } from '@/stores/liveStats'

const gpus: GpuUsageHistory[] = [
  {
    gpu_uuid: 'GPU-a',
    gpu_label: 'GPU 0',
    temperature_celsius: [{ timestamp: 1895, value: 41 }],
    utilization_percent: [{ timestamp: 1895, value: 88 }],
    sm_utilization_percent: [{ timestamp: 1895, value: 63 }],
    memory_bandwidth_utilization_percent: [{ timestamp: 1895, value: 27 }],
  },
]

// The menu parts render their content in place, so the items are in the DOM; the
// charts themselves draw nothing a test reads.
const stubs = {
  DropdownMenu: { template: '<div><slot /></div>' },
  DropdownMenuTrigger: { template: '<div><slot /></div>' },
  DropdownMenuContent: { template: '<div><slot /></div>' },
  DropdownMenuLabel: { template: '<div><slot /></div>' },
  DropdownMenuSeparator: { template: '<hr />' },
  DropdownMenuCheckboxItem: {
    props: ['modelValue'],
    emits: ['update:modelValue'],
    template:
      '<button :data-checked="modelValue" @click="$emit(\'update:modelValue\', true)"><slot /></button>',
  },
  LiveChartWindowPicker: {
    props: ['windowMinutes', 'windowMinutesChoices'],
    emits: ['select'],
    template: '<button data-testid="window-picker-stub" @click="$emit(\'select\', 10)" />',
  },
}

function mountChart() {
  return mount(GpuUsageChart, {
    props: {
      powerData: [{ timestamp: 1895, value: 300 }],
      gpus,
      powerYMax: 400,
      windowMinutes: 5,
      windowMinutesChoices: [3, 5, 10, 15],
      testId: 'gpu-chart-node-1',
    },
    global: { stubs },
  })
}

describe('GpuUsageChart', () => {
  beforeEach(() => {
    localStorage.clear()
    useGpuChartMeasure().selectMeasure('temperature')
  })
  afterEach(() => localStorage.clear())

  it('draws temperature until another measure is picked', () => {
    const wrapper = mountChart()
    expect(wrapper.get('[data-testid="gpu-chart-node-1-value-GPU-a"]').text()).toBe('GPU 0 41 °C')
    expect(wrapper.text()).toContain('GPU 0 temperature')
  })

  it('keeps the same line accessors across snapshots and follows GPU order changes', async () => {
    const wrapper = mountChart()
    const accessors = () => wrapper.getComponent({ name: 'VisLine' }).props('y') as
      Array<(point: { valuesByGpu: Record<string, number> }) => number | undefined>
    const first = accessors()
    const updated = { ...gpus[0], temperature_celsius: [{ timestamp: 1900, value: 48 }] }
    await wrapper.setProps({ gpus: [updated] })
    expect(wrapper.text()).toContain('GPU 0 48 °C')
    expect(accessors()).toBe(first)

    const other = { ...updated, gpu_uuid: 'GPU-b', gpu_label: 'GPU 1' }
    const point = { valuesByGpu: { 'GPU-a': 48, 'GPU-b': 55 } }
    await wrapper.setProps({ gpus: [updated, other] })
    expect(accessors().map(read => read(point))).toEqual([48, 55])
    await wrapper.setProps({ gpus: [other, updated] })
    expect(accessors().map(read => read(point))).toEqual([55, 48])
  })

  it('offers every GPU measure and draws the one picked, for every chart on the page', async () => {
    const wrapper = mountChart()
    const other = mountChart()
    for (const option of ['temperature', 'utilization', 'sm', 'memoryBandwidth']) {
      expect(wrapper.find(`[data-testid="gpu-chart-node-1-measure-${option}"]`).exists()).toBe(true)
    }

    await wrapper.get('[data-testid="gpu-chart-node-1-measure-utilization"]').trigger('click')
    expect(wrapper.get('[data-testid="gpu-chart-node-1-value-GPU-a"]').text()).toBe('GPU 0 88 %')
    expect(other.get('[data-testid="gpu-chart-node-1-value-GPU-a"]').text()).toBe('GPU 0 88 %')
    expect(localStorage.getItem('servers-gpu-chart-measure')).toBe('utilization')

    await wrapper.get('[data-testid="gpu-chart-node-1-measure-sm"]').trigger('click')
    expect(wrapper.get('[data-testid="gpu-chart-node-1-value-GPU-a"]').text()).toBe('GPU 0 63 %')
    expect(wrapper.text()).toContain('GPU 0 compute')

    await wrapper.get('[data-testid="gpu-chart-node-1-measure-memoryBandwidth"]').trigger('click')
    expect(wrapper.get('[data-testid="gpu-chart-node-1-value-GPU-a"]').text()).toBe('GPU 0 27 %')
  })

  it('offers the page window in the same menu and asks for the one picked', async () => {
    const wrapper = mountChart()
    await wrapper.get('[data-testid="window-picker-stub"]').trigger('click')
    expect(wrapper.emitted('select-window')).toEqual([[10]])
  })
})
