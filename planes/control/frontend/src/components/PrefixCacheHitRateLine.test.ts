/** A hit rate nobody measured never reads as 0 %, and a pending one never as N/A. */
import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import PrefixCacheHitRateLine from '@/components/PrefixCacheHitRateLine.vue'

function replica(id: string, hitRate: number | null) {
  return {
    inference_service_replica_id: id,
    prompt_tokens: 1000,
    cached_prompt_tokens: 0,
    hit_rate: hitRate,
  }
}

const figures = {
  routing_model_id: 'model-a',
  prompt_tokens: 2000,
  cached_prompt_tokens: 900,
  hit_rate: 0.45,
  by_replica: [
    replica('aaaaaaaa-0000-7000-8000-000000000000', 0.9),
    replica('bbbbbbbb-0000-7000-8000-000000000000', 0),
  ],
}

describe('PrefixCacheHitRateLine', () => {
  it('shows the rate of the model and of each replica', () => {
    const text = mount(PrefixCacheHitRateLine, {
      props: { figures, answered: true, error: null },
    }).text()
    expect(text).toContain('45.0%')
    expect(text).toContain('900 of 2,000 prompt tokens')
    expect(text).toContain('aaaaaaaa 90.0%')
    expect(text).toContain('bbbbbbbb 0.0%')
  })

  it('shows a spinner, not N/A, until the control plane answered', () => {
    const wrapper = mount(PrefixCacheHitRateLine, {
      props: { figures: undefined, answered: false, error: null },
    })
    expect(wrapper.find('[role="status"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('N/A')
  })

  it('shows N/A for an engine that states no counts, never 0 %', () => {
    const text = mount(PrefixCacheHitRateLine, {
      props: { figures: undefined, answered: true, error: null },
    }).text()
    expect(text).toContain('N/A')
    expect(text).not.toContain('%')
  })

  it('shows why the read failed', () => {
    const text = mount(PrefixCacheHitRateLine, {
      props: { figures: undefined, answered: false, error: 'HTTP 502: store down' },
    }).text()
    expect(text).toContain('HTTP 502: store down')
    expect(text).not.toContain('N/A')
  })
})
