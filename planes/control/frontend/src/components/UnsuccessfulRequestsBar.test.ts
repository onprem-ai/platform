/**
 * The Usage page's lane of unsuccessful requests: three colours in the bar and the
 * legend, every reason in the tooltip, and no numbers before the control plane answered.
 */
import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import UnsuccessfulRequestsBar from '@/components/UnsuccessfulRequestsBar.vue'
import type { UnsuccessfulRequestsSeries } from '@/composables/useMonitoring'
import {
  formatUnsuccessfulPercent,
  unsuccessfulReasonGroup,
  unsuccessfulReasonLabel,
} from '@/utils/unsuccessfulRequests'

const series: UnsuccessfulRequestsSeries = {
  total_requests: 200,
  unsuccessful_requests: 20,
  unsuccessful_percent: 10,
  unsuccessful_requests_by_reason: [
    { reason: 'no_such_route', total: 12 },
    { reason: 'ttft_deadline', total: 5 },
    { reason: 'upstream_failure', total: 3 },
  ],
  days: [
    {
      date: '2026-12-23',
      start_segment: 0,
      segments: [
        {
          total_requests: 200,
          unsuccessful_requests: 20,
          unsuccessful_percent: 10,
          unsuccessful_requests_by_reason: { no_such_route: 12, ttft_deadline: 5, upstream_failure: 3 },
        },
        {
          total_requests: 0,
          unsuccessful_requests: 0,
          unsuccessful_percent: null,
          unsuccessful_requests_by_reason: {},
        },
      ],
    },
  ],
}

function mountBar(state: 'loading' | 'failed' | 'ready') {
  return mount(UnsuccessfulRequestsBar, {
    props: { series, segmentMinutes: 30, state },
    attachTo: document.body,
  })
}

describe('UnsuccessfulRequestsBar', () => {
  it('counts the three groups and the share of all requests', () => {
    const wrapper = mountBar('ready')
    expect(wrapper.get('[data-testid="unsuccessful-requests-engine"]').text()).toBe('3 engine failure')
    expect(wrapper.get('[data-testid="unsuccessful-requests-limit"]').text()).toBe('5 limit reached')
    expect(wrapper.get('[data-testid="unsuccessful-requests-other"]').text()).toBe('12 other')
    expect(wrapper.get('[data-testid="unsuccessful-requests-share"]').text()).toMatch(/20 \/ 200\s+\(10%\)/)
    wrapper.unmount()
  })

  it('lists every reason of a segment in the tooltip', async () => {
    const wrapper = mountBar('ready')
    await wrapper.findAll('[data-testid="unsuccessful-requests-segment"]')[0].trigger('mouseenter')
    const element = await vi.waitFor(() => {
      const found = document.querySelector('[data-testid="unsuccessful-requests-tooltip"]')
      expect(found).not.toBeNull()
      return found!
    })
    // Outside the chart, so neither the chart nor its card can cut it off.
    expect(wrapper.element.contains(element)).toBe(false)
    const tooltip = element.textContent!
    expect(tooltip).toContain('12Unknown model or path (404)')
    expect(tooltip).toContain('5First-token timeout')
    expect(tooltip).toContain('3Engine or connection failure')
    expect(tooltip).toMatch(/20\s+\/ 200\s+\(10%\) unsuccessful/)
    wrapper.unmount()
  })

  it('lists the reasons of the whole period without a mouse', async () => {
    const wrapper = mountBar('ready')
    await wrapper.get('[aria-label="Unsuccessful requests by reason"]').trigger('click')
    await vi.waitFor(() => expect(document.body.textContent).toContain('5 First-token timeout'))
    wrapper.unmount()
  })

  it.each(['loading', 'failed'] as const)('shows no numbers while %s', (state) => {
    const wrapper = mountBar(state)
    expect(wrapper.find(`[data-testid="unsuccessful-requests-${state}"]`).exists()).toBe(true)
    expect(wrapper.find('[data-testid="unsuccessful-requests-share"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('the reasons of unsuccessful requests', () => {
  it('colours engine failures red, limits orange and all others gray', () => {
    const groupOf = (reason: string) => unsuccessfulReasonGroup(reason).id
    expect(['upstream_failure', 'answer_broke_off', 'engine_answered_5xx'].map(groupOf)).toEqual(['engine', 'engine', 'engine'])
    expect(['concurrency_budget', 'ttft_deadline', 'request_too_large'].map(groupOf)).toEqual(['limit', 'limit', 'limit'])
    expect(['model_not_available', 'no_such_route', 'client_disconnected'].map(groupOf)).toEqual(['other', 'other', 'other'])
  })

  it('shows a reason it does not know as the backend spells it', () => {
    expect(unsuccessfulReasonLabel('___probe___new_reason')).toBe('___probe___new_reason')
    expect(unsuccessfulReasonGroup('___probe___new_reason').id).toBe('other')
  })

  it('never rounds a failure to 0% and has no percentage without requests', () => {
    expect([null, 0, 0.04, 0.32, 4, 75.4].map(formatUnsuccessfulPercent)).toEqual(['N/A', '0%', '<0.1%', '0.3%', '4%', '75%'])
  })
})
