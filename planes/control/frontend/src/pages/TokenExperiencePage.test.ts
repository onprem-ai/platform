import { mount } from '@vue/test-utils'
import { nextTick, reactive } from 'vue'
import { describe, expect, it, vi } from 'vitest'
import { pack, position, scales, type RequestTiming, type TokenExperience } from '@/components/token-experience/measurements'
import ExperienceGauge from '@/components/token-experience/ExperienceGauge.vue'
import RequestTimeline from '@/components/token-experience/RequestTimeline.vue'
import TokenExperiencePage from './TokenExperiencePage.vue'

const store = reactive({
  connected: true,
  error: null,
  subscriptionRefusals: {},
  apiGatewaySparklines: null as { generated_at: string; token_experience: TokenExperience | null } | null,
  setTokenExperience: vi.fn(),
})
vi.mock('@/stores/liveStats', () => ({ useLiveStream: () => store }))

const date = (seconds: number) => new Date(seconds * 1000).toISOString()
const row: RequestTiming = {
  request_id: 'a', started_at: date(390), ended_at: date(395), routing_model_id: '___probe___',
  time_to_first_token_seconds: 1, decode_tokens_per_second: 20, output_tokens: 80,
  http_status: 200, outcome: 'served', failure: null, progress: [[395000, 60]],
}
const data: TokenExperience = {
  as_of: date(400), summary_seconds: 60, measured_requests: 1, truncated: false,
  running_requests: 0, failed_requests: 1, aborted_requests: 0,
  decode_tokens_per_second: { p10: 20, p50: 20, p90: 20 },
  time_to_first_token_seconds: { p10: 1, p50: 1, p90: 1 },
  requests: [row, { ...row, request_id: 'b', outcome: 'failed', failure: 'stream_cut', decode_tokens_per_second: null }],
  medians: [],
}

describe('Token experience', () => {
  it('aligns faster speed with shorter first token wait', () => {
    expect(position(scales.decode_tokens_per_second, 200)).toBe(1)
    expect(position(scales.time_to_first_token_seconds, 0.1)).toBe(1)
    expect(position(scales.time_to_first_token_seconds, 60)).toBe(0)
  })

  it('keeps the median inside the percentile arc when the first-token scale is reversed', async () => {
    const gauge = mount(ExperienceGauge, {
      props: { metric: 'time_to_first_token_seconds', spread: { p10: 0.1, p50: 0.5, p90: 60 } },
    })
    expect(gauge.get('.spread').attributes('stroke-dasharray')).toBe('100 100')
    expect(gauge.get('.spread').attributes('stroke-dashoffset')).toBe('0')
    expect(gauge.get('strong').text()).toBe('0.5')
    expect(gauge.get('.marker').attributes('style')).toMatch(/rotate\(\d/)
    await gauge.setProps({ spread: { p10: 10, p50: 10, p90: 10 } })
    expect(gauge.get('.marker').attributes('style')).toMatch(/rotate\(-/)
    expect(gauge.get('.spread').attributes('stroke-dasharray')).toBe('0 100')
    await gauge.setProps({ spread: null })
    expect(gauge.get('strong').text()).toBe('N/A')
    expect(gauge.find('.marker').exists()).toBe(false)
    expect(gauge.find('.spread').exists()).toBe(false)
    gauge.unmount()
  })

  it('packs overlapping calls in separate lanes until the first free instant', () => {
    const layout = pack([row, { ...row, ended_at: null, outcome: 'running' },
      { ...row, started_at: date(395), ended_at: date(396) }], 392000, 400000, 400000)
    expect(layout.lanes).toBe(2)
    expect(layout.items.map(item => item.lane)).toEqual([1, 0, 1])
    expect(layout.items[0].first).toBe(391000)
    expect(layout.items[1].end).toBe(400000)
  })

  it.each([
    [1, [0]],
    [2, [1, 0]],
    [5, [2, 1, 3, 0, 4]],
    [6, [3, 2, 4, 1, 5, 0]],
  ] as const)('places %i simultaneous requests from the middle outward', (count, expected) => {
    const requests = Array.from({ length: count }, (_, i) => ({ ...row, request_id: String(i) }))
    const layout = pack(requests, 380000, 400000, 400000)
    expect(layout.lanes).toBe(count)
    expect(layout.items.map(item => item.lane)).toEqual(expected)
    expect(layout.items[0].lane).toBe(layout.middle)
  })

  it('centers a lone request and preserves manual scrolling as concurrency changes', async () => {
    const sample = (count: number): TokenExperience => ({
      ...data, requests: Array.from({ length: count }, (_, i) => ({ ...row, request_id: String(i) })),
    })
    const timeline = mount(RequestTimeline, { props: { data: sample(1) } })
    const host = timeline.get('[aria-label^="Requests by time"]')
    const chartHeight = () => Number(host.get('svg').attributes('height'))
    // jsdom does not lay out the scrolling container.
    Object.defineProperties(host.element, {
      clientHeight: { get: () => Math.min(384, chartHeight()) },
      scrollHeight: { get: chartHeight },
    })
    try {
      expect(host.get('g[transform]').attributes('transform')).toBe('translate(0,42)')
      await timeline.setProps({ data: sample(36) })
      expect(host.element.scrollTop).toBe((chartHeight() - 384) / 2)
      host.element.scrollTop += 32
      await host.trigger('scroll')
      await timeline.setProps({ data: sample(44) })
      expect(host.element.scrollTop).toBe((chartHeight() - 384) / 2 + 32)
    } finally {
      timeline.unmount()
    }
  })

  it('distinguishes missing data, keeps errors in the timeline and resumes at the latest sample', async () => {
    const page = mount(TokenExperiencePage)
    try {
      expect(store.setTokenExperience).toHaveBeenCalledWith(true)
      expect(page.find('[role="status"]').exists()).toBe(true)
      store.apiGatewaySparklines = { generated_at: data.as_of, token_experience: null }
      await nextTick()
      expect(page.get('[role="alert"]').text()).toContain('No recent')
      store.apiGatewaySparklines = { generated_at: data.as_of, token_experience: data }
      await nextTick()
      const gauges = page.findAll('[role="group"][aria-labelledby]')
      expect(gauges).toHaveLength(2)
      expect(gauges.map(gauge => gauge.get('strong').text())).toEqual(['20', '1'])
      expect(gauges.map(gauge => gauge.get('h2').text())).toEqual(['Decode speed', 'Time to first token'])
      expect(page.findAll('circle.fast, circle.mid, circle.high')).toHaveLength(2)
      expect(page.text()).toContain('1 failed')
      await page.get('[aria-label^="Requests by time"]').trigger('keydown.left')
      expect(page.get('[role="tooltip"]').text()).toContain('stream_cut')
      expect(page.get('[role="tooltip"]').text()).toContain('HTTP 200')
      await page.get('[aria-label="Zoom in"]').trigger('click')
      expect(page.get('[aria-label="Reset timeline"]').text()).toBe('150s')
      const pause = page.get('header button.control')
      await pause.trigger('click')
      store.apiGatewaySparklines = { generated_at: date(800), token_experience: {
        ...data, requests: [], as_of: date(800), measured_requests: 0, failed_requests: 0,
        decode_tokens_per_second: null, time_to_first_token_seconds: null,
      } }
      await nextTick()
      expect(page.text()).toContain('1 failed')
      await pause.trigger('click')
      expect(page.text()).toContain('No requests in this interval')
      expect(page.text()).toContain('No measured calls in five minutes')
    } finally {
      page.unmount()
    }
    expect(store.setTokenExperience).toHaveBeenLastCalledWith(false)
  })
})
