/**
 * The figures in the tooltips of the Usage page's token, KV cache and energy charts.
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import GpuPowerBar from '@/components/GpuPowerBar.vue'
import KvCacheUsageBar from '@/components/KvCacheUsageBar.vue'
import PassthroughRequestBar from '@/components/PassthroughRequestBar.vue'
import TokenUsageBar from '@/components/TokenUsageBar.vue'
import type { GpuPowerSegment } from '@/composables/useMonitoring'

enableAutoUnmount(afterEach)

async function figures(testId: string): Promise<string[]> {
  const element = await vi.waitFor(() => {
    const found = document.querySelector(`[data-testid="${testId}"]`)
    expect(found).not.toBeNull()
    return found!
  })
  return [...element.children].map(cell => cell.textContent!.trim())
}

const day = <Segment>(segment: Segment) => [
  { date: '2026-12-23', start_segment: 0, segments: [segment] },
]

describe('TokenUsageBar', () => {
  it('shows the average and maximum speed beside the tokens', async () => {
    const wrapper = mount(TokenUsageBar, {
      props: {
        segmentMinutes: 30,
        days: day({
          total_requests: 698,
          median_requests_in_flight_while_busy: null,
          input_tokens: 720_000,
          output_tokens: 36,
          average_input_tokens_per_second: 400,
          maximum_input_tokens_per_second: 4_353,
          average_output_tokens_per_second: 0.02,
          maximum_output_tokens_per_second: 0.6,
        }),
      },
    })
    await wrapper.get('.cursor-default').trigger('mouseenter')

    expect(await figures('token-usage-figures')).toEqual([
      '', 'tokens', 'avg tok/s', 'max tok/s',
      'Prefill', '720K', '400', '4.4K',
      'Decode', '36', '<0.1', '0.6',
      'Total', '720K',
    ])
  })
})

describe('KvCacheUsageBar', () => {
  async function kvCache(utilization: number | null): Promise<{ average: string; tooltip: string[] }> {
    const wrapper = mount(KvCacheUsageBar, { props: { segmentMinutes: 30, days: day({ utilization }) } })
    const average = wrapper.get('[data-testid="kv-cache-average"]').text()
    await wrapper.get('.cursor-default').trigger('mouseenter')
    return { average, tooltip: await figures('segment-kv-cache') }
  }

  it('shows the use', async () => {
    expect(await kvCache(0.38)).toEqual({ average: '38%', tooltip: ['', 'KV cache:', '38%'] })
  })

  it('shows an empty cache as 0%', async () => {
    expect(await kvCache(0)).toEqual({ average: '0%', tooltip: ['', 'KV cache:', '0%'] })
  })

  it('never shows a time without a reading as an empty cache', async () => {
    expect(await kvCache(null)).toEqual({ average: 'N/A', tooltip: ['', 'KV cache:', 'N/A'] })
  })
})

describe('PassthroughRequestBar', () => {
  async function requests(medianInFlight: number | null, showInFlight: boolean): Promise<string[]> {
    const wrapper = mount(PassthroughRequestBar, {
      props: {
        segmentMinutes: 30,
        showInFlight,
        days: day({ answered_requests: 690, total_requests: 698, median_requests_in_flight_while_busy: medianInFlight }),
      },
    })
    await wrapper.get('.cursor-default').trigger('mouseenter')
    return figures('segment-request-figures')
  }

  it('shows every request and the median in flight', async () => {
    expect(await requests(123.5, true)).toEqual(['698', 'requests', '124', 'median in flight'])
  })

  it('says when no request in flight was measured', async () => {
    expect(await requests(null, true)).toEqual(['698', 'requests', 'N/A', 'median in flight'])
  })

  it('leaves it out for one model or key', async () => {
    expect(await requests(null, false)).toEqual(['698', 'requests'])
  })
})

describe('GpuPowerBar', () => {
  async function draw(segment: GpuPowerSegment): Promise<string[]> {
    const wrapper = mount(GpuPowerBar, { props: { segmentMinutes: 30, days: day(segment) } })
    expect(wrapper.text()).toContain('kWh')
    await wrapper.get('.cursor-default').trigger('mouseenter')
    return figures('gpu-power-draw')
  }

  it('shows the average and maximum draw in kW and as a percentage', async () => {
    expect(await draw({
      watt_hours: 140,
      average_watts: 276,
      maximum_watts: 1_200,
      average_percent_of_power_limit: 23,
      maximum_percent_of_power_limit: 100,
    })).toEqual(['avg', '0.28 kW', '23%', 'max', '1.2 kW', '100%'])
  })

  it('shows that nothing was measured, never 0 kW', async () => {
    expect(await draw({
      watt_hours: 0,
      average_watts: null,
      maximum_watts: null,
      average_percent_of_power_limit: null,
      maximum_percent_of_power_limit: null,
    })).toEqual(['avg', 'N/A', 'N/A', 'max', 'N/A', 'N/A'])
  })
})
