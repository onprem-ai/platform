import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'
import BetaFeaturesCard from '@/components/BetaFeaturesCard.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))

const canSwitch = { value: true }
vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ can: (permission: string) => permission === 'settings:write' && canSwitch.value }),
}))
const reload = vi.fn().mockResolvedValue(undefined)
vi.mock('@/composables/useControlPlaneFacts', () => ({
  useControlPlaneFacts: () => ({ reload }),
}))

const PATH = '/api/config/beta-features'

function answer(devopsAgent: boolean, locations: boolean) {
  return {
    data: {
      beta_features: [
        { name: 'devops_agent', title: 'DevOps agent', description: 'An assistant.', enabled: devopsAgent },
        { name: 'locations', title: 'Locations page', description: 'The Locations page.', enabled: locations },
      ],
    },
  }
}

beforeEach(() => {
  canSwitch.value = true
  reload.mockClear()
  vi.mocked(axios.get).mockReset().mockResolvedValue(answer(false, false))
  vi.mocked(axios.put).mockReset().mockResolvedValue(answer(false, true))
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('BetaFeaturesCard', () => {
  it('shows a spinner until the control plane answered, then one switch per feature', async () => {
    const wrapper = mount(BetaFeaturesCard)
    expect(wrapper.find('[data-testid="beta-features-loading"]').exists()).toBe(true)
    await flushPromises()
    expect(axios.get).toHaveBeenCalledWith(PATH)
    expect(wrapper.find('[data-testid="beta-features-loading"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="beta-feature-switch-devops_agent"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="beta-feature-switch-locations"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('DevOps agent')
    expect(wrapper.text()).toContain('Locations page')
  })

  it('switches only the feature whose switch was used, then refreshes the features', async () => {
    const wrapper = mount(BetaFeaturesCard)
    await flushPromises()
    await wrapper.get('[data-testid="beta-feature-switch-locations"]').trigger('click')
    await flushPromises()
    expect(axios.put).toHaveBeenCalledTimes(1)
    expect(axios.put).toHaveBeenCalledWith(PATH, { name: 'locations', enabled: true })
    expect(reload).toHaveBeenCalledTimes(1)
  })

  it('disables every switch with the reason for an account that cannot change settings', async () => {
    canSwitch.value = false
    const wrapper = mount(BetaFeaturesCard)
    await flushPromises()
    const toggle = wrapper.get('[data-testid="beta-feature-switch-devops_agent"]')
    expect(toggle.attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="beta-feature-why-devops_agent"]').exists()).toBe(true)
  })

  it('shows the reason when the features cannot be read', async () => {
    vi.mocked(axios.get).mockReset().mockRejectedValue({
      isAxiosError: true,
      response: { status: 500, data: { detail: 'The database is not reachable.' } },
    })
    const wrapper = mount(BetaFeaturesCard)
    await flushPromises()
    expect(wrapper.get('[data-testid="beta-features-error"]').text()).toContain('The database is not reachable.')
  })
})
