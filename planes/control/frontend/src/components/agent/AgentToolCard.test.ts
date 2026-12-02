import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import AgentToolCard from '@/components/agent/AgentToolCard.vue'

const STARTED = '2026-11-09T13:25:54.000Z'

function waitCard(props: Record<string, unknown> = {}) {
  return mount(AgentToolCard, {
    props: {
      toolName: 'wait_seconds',
      input: { seconds: 300, reason: 'benchmark run 1a304335 in progress (max-prefill workload)' },
      loading: true,
      startedAt: STARTED,
      ...props,
    },
  })
}

const countdown = (wrapper: ReturnType<typeof waitCard>) => wrapper.find('[data-testid="agent-wait-countdown"]')

beforeEach(() => {
  vi.useFakeTimers()
  vi.setSystemTime(new Date('2026-11-09T13:25:54.000Z'))
})

afterEach(() => {
  vi.useRealTimers()
})

describe('the agent tool card', () => {
  it('counts a wait down beside its total, so a waiting agent does not look stuck', async () => {
    const wrapper = waitCard()
    expect(countdown(wrapper).text()).toBe('5:00, countdown: 5:00')
    await vi.advanceTimersByTimeAsync(28_000)
    expect(countdown(wrapper).text()).toBe('5:00, countdown: 4:32')
  })

  it('says it checks again once the wait is over and the next step has not come', async () => {
    const wrapper = waitCard()
    await vi.advanceTimersByTimeAsync(301_000)
    expect(countdown(wrapper).text()).toBe('Checking again')
  })

  it('counts from when the wait began, also when the page opened in its middle', () => {
    vi.setSystemTime(new Date('2026-11-09T13:28:54.000Z'))
    const wrapper = waitCard()
    expect(countdown(wrapper).text()).toBe('5:00, countdown: 2:00')
  })

  it('fills the progress bar over the wait while the spinner turns endlessly', async () => {
    vi.setSystemTime(new Date('2026-11-09T13:28:24.000Z'))
    const wrapper = waitCard()
    expect(wrapper.find('svg').classes()).toContain('animate-spin')
    const progress = wrapper.find('[data-testid="agent-wait-progress"]')
    expect(progress.attributes('aria-valuenow')).toBe('50')
    // Once the time is up the bar stays full; only the circular spinner keeps turning.
    await vi.advanceTimersByTimeAsync(180_000)
    expect(wrapper.find('[data-testid="agent-wait-progress"]').attributes('aria-valuenow')).toBe('100')
    expect(wrapper.find('svg').classes()).toContain('animate-spin')
  })

  it('shows no countdown and no progress once the wait answered, nor for any other tool', () => {
    const answered = waitCard({ loading: false, output: 'Waited 300 seconds' })
    expect(countdown(answered).exists()).toBe(false)
    expect(answered.find('[data-testid="agent-wait-progress"]').exists()).toBe(false)
    // A call whose progress cannot be known shows the spinner only: no countdown, no bar.
    const other = waitCard({ toolName: 'inference_services_read' })
    expect(countdown(other).exists()).toBe(false)
    expect(other.find('[data-testid="agent-wait-progress"]').exists()).toBe(false)
    expect(other.find('svg').classes()).toContain('animate-spin')
  })
})
