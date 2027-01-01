import { mount } from '@vue/test-utils'
import { nextTick, reactive } from 'vue'
import { describe, expect, it, vi } from 'vitest'
import { pack, position, scales, type RequestTiming, type TokenExperience } from '@/components/token-experience/measurements'
import DeploymentPicker from '@/components/token-experience/DeploymentPicker.vue'
import ExperienceGauge from '@/components/token-experience/ExperienceGauge.vue'
import ExperienceScatter from '@/components/token-experience/ExperienceScatter.vue'
import RequestTimeline from '@/components/token-experience/RequestTimeline.vue'
import TrafficPage from './TrafficPage.vue'

const store = reactive({
  connected: true,
  error: null,
  subscriptionRefusals: {},
  apiGatewaySparklines: null as {
    generated_at: string; token_experience: TokenExperience | null
    window_minutes: number; window_minutes_choices: number[]; default_window_minutes: number
  } | null,
  setChartWindowMinutes: vi.fn(),
  setTokenExperience: vi.fn(),
})
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ can: () => false }) }))
vi.mock('@/stores/liveStats', () => ({ useLiveStream: () => store, useLiveStatsStore: () => store }))
const replace = vi.fn()
vi.mock('vue-router', () => ({
  useRoute: () => ({ name: 'traffic', query: {} }),
  useRouter: () => ({ replace }),
}))
const defaults = { window_minutes_choices: [15, 10, 5], default_window_minutes: 5, window_minutes: 5 }

const date = (seconds: number) => new Date(seconds * 1000).toISOString()
const row: RequestTiming = {
  inference_service_id: null, inference_service_replica_id: null,
  request_id: 'a', started_at: date(390), ended_at: date(395), routing_model_id: '___probe___',
  time_to_first_token_seconds: 1, decode_tokens_per_second: 20, output_tokens: 80,
  http_status: 200, outcome: 'served', failure: null, progress: [[395000, 60]],
}
const data: TokenExperience = {
  as_of: date(400), summary_seconds: 300, measured_requests: 1, truncated: false,
  running_requests: 0, failed_requests: 1, aborted_requests: 0,
  decode_tokens_per_second: { p10: 20, p50: 20, p90: 20 },
  time_to_first_token_seconds: { p10: 1, p50: 1, p90: 1 },
  requests: [row, { ...row, request_id: 'b', outcome: 'failed', failure: 'stream_cut', decode_tokens_per_second: null }],
  medians: [], by_service: {}, by_replica: {}, request_count: 2,
}

describe('Traffic', () => {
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
    expect(gauge.get('strong').text()).toBe('-')
    expect(gauge.text()).toContain('P10 -')
    expect(gauge.text()).toContain('P90 -')
    expect(gauge.text()).not.toContain('N/A')
    expect(gauge.find('.marker').exists()).toBe(false)
    expect(gauge.find('.spread').exists()).toBe(false)
    gauge.unmount()
  })

  it.each(['decode_tokens_per_second', 'time_to_first_token_seconds'] as const)(
    'formats the median and both percentiles on the %s gauge', async metric => {
      const gauge = mount(ExperienceGauge, {
        props: { metric, spread: { p10: 0.432, p50: 4.56, p90: 36.8 } },
      })
      expect(gauge.text()).toContain('P10 0.43')
      expect(gauge.get('strong').text()).toBe('4.6')
      expect(gauge.text()).toContain('P90 37')
      await gauge.setProps({ spread: { p10: 0, p50: 10.3, p90: 63.7 } })
      expect(gauge.text()).toContain('P10 0')
      expect(gauge.get('strong').text()).toBe('10')
      expect(gauge.text()).toContain('P90 64')
      gauge.unmount()
    },
  )

  it('packs overlapping calls in separate lanes until the first free instant', () => {
    const layout = pack([row, { ...row, ended_at: null, outcome: 'running' },
      { ...row, started_at: date(395), ended_at: date(396) }], 392000, 400000)
    expect(layout.lanes).toBe(2)
    expect(layout.items.map(item => item.lane)).toEqual([0, 1, 0])
    expect(layout.items[0].first).toBe(391000)
    expect(layout.items[1].end).toBe(400000)
  })

  it.each([1, 2, 5, 6])('packs %i simultaneous requests from the top down', count => {
    const requests = Array.from({ length: count }, (_, i) => ({ ...row, request_id: String(i) }))
    const layout = pack(requests, 380000, 400000)
    expect(layout.lanes).toBe(count)
    expect(layout.items.map(item => item.lane)).toEqual(requests.map((_, i) => i))
  })

  it('shows the request colors and contrast explanation only in the legend dialog', async () => {
    const timeline = mount(RequestTimeline, { props: { data }, attachTo: document.body })
    try {
      const trigger = timeline.get('button[aria-label="Show Request Concurrency legend"]')
      expect(timeline.text()).toContain('UTC')
      expect(timeline.text()).not.toContain('First token wait')
      expect(timeline.text()).not.toContain('Stronger contrast')
      await trigger.trigger('click')
      await vi.waitFor(() => expect(document.querySelector('[role="dialog"]')).not.toBeNull())
      const dialog = document.querySelector('[role="dialog"]')!
      expect(Array.from(dialog.querySelectorAll('li'), item => item.textContent?.trim())).toEqual([
        'First token wait', 'Generating', 'Timing unavailable', 'No answer',
      ])
      expect(dialog.textContent).toContain('Stronger contrast shows more output events')
      dialog.querySelector<HTMLButtonElement>('button[aria-label="Close legend"]')!.click()
      await vi.waitFor(() => expect(trigger.attributes('aria-expanded')).toBe('false'))
    } finally {
      timeline.unmount()
    }
  })

  it('compresses lanes before growing the chart and keeps selection aligned without an internal scroll area', async () => {
    const sample = (count: number): TokenExperience => ({
      ...data, requests: Array.from({ length: count }, (_, i) => ({ ...row, request_id: String(i) })),
    })
    const timeline = mount(RequestTimeline, { props: { data: sample(1) } })
    const host = timeline.get('[aria-label^="Requests by time"]')
    try {
      expect(host.findAll('canvas')).toHaveLength(1)
      await host.trigger('keydown.left')
      expect(host.get('.pointer-events-none').attributes('style')).toContain('top: 4px')
      await timeline.setProps({ data: sample(64) })
      expect(host.attributes('style')).toContain('height: 384px')
      expect(host.get('.pointer-events-none').attributes('style')).toContain('top: 1px')
      await timeline.setProps({ data: sample(244) })
      expect(host.attributes('style')).toContain('height: 732px')
      expect(host.classes()).not.toContain('overflow-y-auto')
      await host.trigger('keydown.esc')
      await host.trigger('keydown.left')
      const last = host.get('.pointer-events-none').attributes('style')
      expect(last).toContain('top: 729px')
      expect(last).toContain('height: 3px')
      expect(host.element.scrollTop).toBe(0)
      expect(host.findAll('canvas')).toHaveLength(1)
      expect(host.find('svg').exists()).toBe(false)
    } finally {
      timeline.unmount()
    }
  })

  it('keeps a selected request in its lane when the live window rolls forward', async () => {
    const expired = { ...row, started_at: date(99), ended_at: date(101) }
    const survivor = { ...row, request_id: 'survivor', started_at: date(100), ended_at: date(300) }
    const timeline = mount(RequestTimeline, { props: { data: { ...data, requests: [expired, survivor] } } })
    const host = timeline.get('[aria-label^="Requests by time"]')
    try {
      await host.trigger('keydown.left')
      expect(host.get('.pointer-events-none').attributes('style')).toContain('top: 20px')
      await timeline.setProps({ data: { ...data, as_of: date(402), requests: [{ ...survivor }, { ...row, request_id: 'new' }] } })
      expect(host.get('.pointer-events-none').attributes('style')).toContain('top: 20px')
      expect(timeline.get('[role="tooltip"]').text()).toContain('#survivo')
      await host.trigger('keydown.right')
      expect(host.get('.pointer-events-none').attributes('style')).toContain('top: 4px')
    } finally {
      timeline.unmount()
    }
  })

  it('previews hovered menu entries, then restores or commits the selection', async () => {
    const page = mount(TrafficPage, { attachTo: document.body })
    const series = (speed: number) => ({
      ...data, request_count: 1, decode_tokens_per_second: { p10: 10, p50: speed, p90: 60 },
      medians: [{ at: date(390), decode_tokens_per_second: speed, time_to_first_token_seconds: 1 }],
    })
    const sample = {
      ...data,
      by_service: { first: series(30) },
      by_replica: { a: series(40) },
      requests: [
        { ...row, inference_service_id: 'first', inference_service_replica_id: 'a' },
        { ...row, request_id: 'b', inference_service_id: 'second', inference_service_replica_id: 'b' },
      ],
    }
    const picker = page.getComponent(DeploymentPicker)
    const trigger = picker.get('button')
    const move = (item: HTMLElement) =>
      item.dispatchEvent(new PointerEvent('pointermove', { pointerType: 'mouse', bubbles: true }))
    const speed = () => page.get('strong').text()
    try {
      store.apiGatewaySparklines = { ...defaults, generated_at: sample.as_of, token_experience: sample }
      await nextTick()
      await trigger.trigger('click')
      await vi.waitFor(() => expect(document.querySelectorAll('[role="menuitem"]')).toHaveLength(5))
      const [, service, replica] = document.querySelectorAll<HTMLElement>('[role="menuitem"]')
      move(service)
      await vi.waitFor(() => expect(speed()).toBe('30'))
      expect(page.getComponent(RequestTimeline).props('focus')).toMatchObject({ service: 'first', replica: null })
      for (const plot of page.findAllComponents(ExperienceScatter)) {
        expect(plot.props('focus')).toMatchObject({ service: 'first', replica: null })
        expect(plot.props('medians')).toEqual(sample.by_service.first.medians)
      }
      service.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }))
      await nextTick()
      move(replica)
      await vi.waitFor(() => expect(speed()).toBe('40'))
      expect(picker.emitted('preview')?.slice(-2)).toMatchObject([
        [{ service: 'first', replica: null }], [{ service: 'first', replica: 'a' }],
      ])
      expect(trigger.text()).toBe('All deployments')
      expect(picker.emitted('update:modelValue')).toBeUndefined()
      replica.dispatchEvent(new PointerEvent('pointerleave', { pointerType: 'mouse' }))
      await vi.waitFor(() => expect(speed()).toBe('20'))
      expect(page.findAllComponents(ExperienceScatter).map(plot => plot.props('focus'))).toEqual([null, null])

      move(replica)
      replica.click()
      await vi.waitFor(() => expect(trigger.attributes('aria-expanded')).toBe('false'))
      expect(trigger.text()).toContain('Replica')
      expect(speed()).toBe('40')
      await trigger.trigger('click')
      await vi.waitFor(() => expect(document.querySelector('[role="menuitem"]')).not.toBeNull())
      const all = document.querySelector<HTMLElement>('[role="menuitem"]')!
      move(all)
      await vi.waitFor(() => expect(speed()).toBe('20'))
      expect(trigger.text()).toContain('Replica')
      await trigger.trigger('click')
      await vi.waitFor(() => expect(speed()).toBe('40'))
    } finally {
      page.unmount()
      store.apiGatewaySparklines = null
    }
  })

  it('focuses a replica without dropping other lanes or scatter points, then restores the fleet', async () => {
    const page = mount(TrafficPage)
    const replica = { ...data, request_count: 1, failed_requests: 0,
      decode_tokens_per_second: { p10: 40, p50: 40, p90: 40 } }
    const sample = {
      ...data,
      by_replica: { a: replica },
      requests: [
        { ...row, inference_service_id: 'first', inference_service_replica_id: 'a', decode_tokens_per_second: 40 },
        { ...row, request_id: 'b', inference_service_id: 'second', inference_service_replica_id: 'b' },
      ],
    }
    try {
      store.apiGatewaySparklines = { ...defaults, generated_at: sample.as_of, token_experience: sample }
      await nextTick()
      const picker = page.getComponent(DeploymentPicker)
      picker.vm.$emit('update:modelValue', { service: 'first', replica: 'a', label: 'Node A' })
      await nextTick()
      expect(page.text()).toContain('1 of 2 requests')
      expect(page.getComponent(RequestTimeline).props('focus')).toMatchObject({ service: 'first', replica: 'a' })
      for (const plot of page.findAllComponents(ExperienceScatter)) {
        expect(plot.props('focus')).toMatchObject({ service: 'first', replica: 'a' })
        expect(plot.attributes('aria-label')).toContain('2 calls')
      }
      expect(page.get('strong').text()).toBe('40')
      picker.vm.$emit('update:modelValue', { service: 'idle', replica: null, label: 'Idle' })
      await nextTick()
      expect(page.get('strong').text()).toBe('-')
      expect(page.text()).toContain('0 of 2 requests')
      picker.vm.$emit('update:modelValue', null)
      await nextTick()
      expect(page.get('strong').text()).toBe('20')
      expect(page.findAllComponents(ExperienceScatter).map(plot => plot.props('focus'))).toEqual([null, null])
    } finally {
      page.unmount()
      store.apiGatewaySparklines = null
    }
  })

  it('shows live traffic, inspects errors and switches the entire page to the selected window', async () => {
    const page = mount(TrafficPage)
    try {
      expect(page.get('h1').text()).toBe('Traffic')
      expect(store.setTokenExperience).toHaveBeenCalledWith(true)
      expect(page.find('[role="status"]').exists()).toBe(true)
      store.apiGatewaySparklines = { ...defaults, generated_at: data.as_of, token_experience: null }
      await nextTick()
      expect(page.get('[role="alert"]').text()).toContain('No recent')
      store.apiGatewaySparklines = { ...defaults, generated_at: data.as_of, token_experience: data }
      await nextTick()
      expect(page.findAll('section').map(section => section.get('h2').text())).toEqual([
        'Request Concurrency', 'User experience',
      ])
      const gauges = page.findAll('[role="group"][aria-labelledby]')
      expect(gauges).toHaveLength(2)
      expect(gauges.map(gauge => gauge.get('strong').text())).toEqual(['20', '1'])
      expect(gauges.map(gauge => gauge.get('h2').text())).toEqual(['Decode speed', 'Time to first token'])
      const plots = page.findAllComponents(ExperienceScatter)
      expect(plots).toHaveLength(2)
      expect(plots[0].props('window')).toBe(plots[1].props('window'))
      for (const plot of plots) {
        expect(plot.attributes('aria-label')).toContain('1 call in 5 minutes')
        expect(plot.findAll('canvas')).toHaveLength(1)
        expect(plot.find('svg').exists()).toBe(false)
      }
      expect(gauges.every(gauge => gauge.find('svg').exists())).toBe(true)
      expect(page.text()).toContain('1 failed')
      await page.get('[aria-label^="Requests by time"]').trigger('keydown.left')
      expect(page.get('[role="tooltip"]').text()).toContain('stream_cut')
      expect(page.get('[role="tooltip"]').text()).toContain('HTTP 200')
      expect(page.find('[aria-label="Timeline zoom and position"]').exists()).toBe(false)
      expect(page.text()).not.toContain('Pause')
      const tabs = page.findAll('[role="tab"]')
      expect(tabs.map(tab => tab.text())).toEqual(['15 min', '10 min', '5 min'])
      expect(page.get('[role="tab"][aria-selected="true"]').text()).toBe('5 min')
      await tabs[0]!.trigger('mousedown', { button: 0 })
      expect(replace).toHaveBeenCalledWith({ query: { window: '15' } })
      store.apiGatewaySparklines = {
        ...defaults, window_minutes: 15, generated_at: date(800), token_experience: {
          ...data, summary_seconds: 900, request_count: 0, requests: [], as_of: date(800), measured_requests: 0,
          failed_requests: 0, decode_tokens_per_second: null, time_to_first_token_seconds: null,
        },
      }
      await nextTick()
      expect(page.get('[role="tab"][aria-selected="true"]').text()).toBe('15 min')
      expect(page.text()).toContain('0 requests · 15 min')
      expect(page.text()).toContain('Gauges · 15 min median')
      expect(page.text()).toContain('−15m')
      expect(page.text()).not.toContain('1 failed')
      expect(page.text()).toContain('No requests in this interval')
      expect(page.text()).toContain('No measured calls in 15 minutes')
      await tabs[2]!.trigger('mousedown', { button: 0 })
      expect(replace).toHaveBeenLastCalledWith({ query: {} })
    } finally {
      page.unmount()
    }
    expect(store.setTokenExperience).toHaveBeenLastCalledWith(false)
  })
})
