import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import AgentThinkingBox from '@/components/agent/AgentThinkingBox.vue'

const THINKING = 'line 1\nline 2\nline 3\nline 4\nline 5'

beforeEach(() => {
  vi.useFakeTimers()
  vi.setSystemTime(new Date('2026-11-09T15:20:10.000Z'))
})

afterEach(() => {
  vi.useRealTimers()
})

describe('the thinking box', () => {
  it('shows a three-line preview while the model thinks', () => {
    const wrapper = mount(AgentThinkingBox, {
      props: { content: THINKING, active: true, startedAt: '2026-11-09T15:20:00.000Z' },
    })
    const text = wrapper.find('[data-testid="agent-thinking-text"]')
    // All the text, clipped to three drawn lines by the box's height.
    expect(text.text()).toBe(THINKING)
    expect(text.classes()).toContain('max-h-12')
    expect(wrapper.find('[data-testid="agent-thinking-title"]').text()).toBe('Thinking 10 s')
  })

  it('says a thinking shorter than a second in milliseconds', () => {
    const wrapper = mount(AgentThinkingBox, {
      props: { content: THINKING, active: false, startedAt: '2026-11-09T15:20:00.000Z', endedAt: '2026-11-09T15:20:00.420Z' },
    })
    expect(wrapper.find('[data-testid="agent-thinking-title"]').text()).toBe('Thought for 420 ms')
    const live = mount(AgentThinkingBox, {
      props: { content: THINKING, active: true, startedAt: '2026-11-09T15:20:09.600Z' },
    })
    expect(live.find('[data-testid="agent-thinking-title"]').text()).toBe('Thinking')
  })

  it('collapses when the thinking ends, and opens as preview or in full', async () => {
    const wrapper = mount(AgentThinkingBox, {
      props: { content: THINKING, active: true, startedAt: '2026-11-09T15:20:00.000Z' },
    })
    await wrapper.setProps({ active: false, endedAt: '2026-11-09T15:20:42.000Z' })
    expect(wrapper.find('[data-testid="agent-thinking-text"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="agent-thinking-title"]').text()).toBe('Thought for 42 s')

    await wrapper.find('button').trigger('click')
    expect(wrapper.find('[data-testid="agent-thinking-text"]').classes()).toContain('max-h-12')

    await wrapper.find('[data-testid="agent-thinking-toggle-full"]').trigger('click')
    expect(wrapper.find('[data-testid="agent-thinking-text"]').classes()).not.toContain('max-h-12')
    expect(wrapper.find('[data-testid="agent-thinking-toggle-full"]').text()).toBe('Show less')
  })

  it('keeps the view the reader chose when the thinking ends', async () => {
    const wrapper = mount(AgentThinkingBox, {
      props: { content: THINKING, active: true, startedAt: '2026-11-09T15:20:00.000Z' },
    })
    await wrapper.find('[data-testid="agent-thinking-toggle-full"]').trigger('click')
    await wrapper.setProps({ active: false, endedAt: '2026-11-09T15:20:42.000Z' })
    expect(wrapper.find('[data-testid="agent-thinking-text"]').classes()).not.toContain('max-h-12')
  })
})
