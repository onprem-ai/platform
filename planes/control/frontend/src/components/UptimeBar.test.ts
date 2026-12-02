/**
 * A saturated segment on the Status page: the model was busy, not down, so it reads
 * as load, never with the success-rate wording of a failure.
 */
import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import UptimeBar from '@/components/UptimeBar.vue'

describe('UptimeBar', () => {
  it('draws a saturated segment amber and says the model was busy, not down', async () => {
    const wrapper = mount(UptimeBar, {
      props: {
        label: 'OpenAI API',
        available: true,
        segmentMinutes: 10,
        uptimePercent: 100,
        days: [
          {
            date: '2026-10-24',
            startSegment: 0,
            segments: [
              {
                status: 'saturated',
                message: 'the model was at its capacity: 3 test request(s) were turned away',
              },
            ],
          },
        ],
      },
    })
    const segment = wrapper.find('.flex-1')
    expect(segment.classes().join(' ')).toContain('bg-amber-500')
    await segment.trigger('mouseenter')
    expect(wrapper.text()).toContain('Saturated: busy, not down')
    expect(wrapper.text()).toContain('the model was at its capacity')
    expect(wrapper.text()).not.toContain('success rate')
    wrapper.unmount()
  })
})
