import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import EventsDots from '@/components/EventsDots.vue'
import type { TimelineDay } from '@/composables/useStatus'

// A lane segment opens the detail dialog only when there is something in it: an empty
// segment has no events to list.
const days: TimelineDay[] = [
  {
    date: '2026-09-27',
    start_segment: 0,
    segments: [
      { count: 0, entries: [] },
      { count: 2, entries: [{ title: 'GPU temperature critical', severity: 'critical', count: 2 }] },
      { count: 0, entries: [] },
    ],
  },
]

describe('EventsDots', () => {
  it('emits segment-click only for segments with events', async () => {
    const wrapper = mount(EventsDots, { props: { label: 'GPU', days, segmentMinutes: 10 } })
    const segments = wrapper.findAll('[data-testid="events-segment"]')
    expect(segments).toHaveLength(3)

    await segments[0].trigger('click')
    await segments[2].trigger('click')
    expect(wrapper.emitted('segment-click')).toBeUndefined()

    await segments[1].trigger('click')
    expect(wrapper.emitted('segment-click')).toEqual([[{ date: '2026-09-27', segIdx: 1 }]])
  })

  it('draws one dot per entry, coloured by severity', () => {
    const wrapper = mount(EventsDots, { props: { label: 'GPU', days, segmentMinutes: 10 } })
    const segments = wrapper.findAll('[data-testid="events-segment"]')
    expect(segments[1].findAll('.bg-red-500')).toHaveLength(1)
    expect(segments[0].findAll('span')).toHaveLength(0)
  })

  it('shows the unavailable reason in the info title', () => {
    const reason = 'No metrics store is configured for this control plane.'
    const wrapper = mount(EventsDots, {
      props: { label: 'GPU', days, segmentMinutes: 10, unavailableReason: reason },
    })
    expect(wrapper.get('[data-testid="events-lane-unavailable"]').attributes('title')).toBe(reason)
  })
})
