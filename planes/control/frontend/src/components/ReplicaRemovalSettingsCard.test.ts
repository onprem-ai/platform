import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import axios from 'axios'
import ReplicaRemovalSettingsCard from '@/components/ReplicaRemovalSettingsCard.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const PATH = '/api/config/replica-removal'

// Deliberately not the control plane's real numbers: the card must show what the
// answer says, never a number of its own.
const UNSET = {
  replica_removal_request_grace_seconds: null,
  default_replica_removal_request_grace_seconds: 31,
  maximum_replica_removal_request_grace_seconds: 601,
  replica_removal_request_grace_seconds_sent_to_inference_nodes: 31,
}

const FIELD = '[data-testid="replica-removal-request-grace-seconds"]'
const IN_USE = '[data-testid="replica-removal-in-use"]'
const SAVE = '[data-testid="save-replica-removal-settings"]'
const ERROR = '[data-testid="replica-removal-settings-error"]'

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountCard() {
  return mount(ReplicaRemovalSettingsCard, {
    attachTo: document.body,
    global: {
      stubs: {
        // The app's TooltipProvider lives in App.vue, outside this card.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
      },
    },
  })
}

beforeEach(() => {
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: UNSET })
  vi.mocked(axios.put).mockReset().mockResolvedValue({ data: UNSET })
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('ReplicaRemovalSettingsCard', () => {
  it('shows a spinner and no value until the control plane answered', async () => {
    let answer: (value: { data: typeof UNSET }) => void = () => {}
    vi.mocked(axios.get).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mountCard()
    expect(wrapper.find('[data-testid="replica-removal-loading"]').exists()).toBe(true)
    expect(wrapper.get(FIELD).attributes('placeholder')).toBe('')
    expect(wrapper.get(FIELD).attributes('disabled')).toBeDefined()
    expect(wrapper.get(SAVE).attributes('disabled')).toBeDefined()
    expect(wrapper.get(IN_USE).text()).not.toContain('N/A')
    expect(wrapper.text()).not.toContain('Loading')
    answer({ data: UNSET })
    await settle()
    expect(wrapper.find('[data-testid="replica-removal-loading"]').exists()).toBe(false)
  })

  it('shows the default as a placeholder and the value in use from the answer', async () => {
    const wrapper = mountCard()
    await settle()
    expect(axios.get).toHaveBeenCalledWith(PATH)
    expect(wrapper.get(FIELD).attributes('placeholder')).toBe('31')
    expect((wrapper.get(FIELD).element as HTMLInputElement).value).toBe('')
    expect(wrapper.get(IN_USE).text()).toContain('Sent to every inference node: 31 seconds')
    expect(wrapper.get(IN_USE).text()).toContain('at most 601')
  })

  it('saves a value, and empty as null for the default', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get(FIELD).setValue('120')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalledWith(PATH, { replica_removal_request_grace_seconds: 120 })
    await wrapper.get(FIELD).setValue('')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(axios.put).toHaveBeenLastCalledWith(PATH, { replica_removal_request_grace_seconds: null })
  })

  it("shows the control plane's refusal as it came", async () => {
    vi.mocked(axios.put).mockRejectedValue({
      isAxiosError: true,
      response: {
        status: 422,
        data: { detail: 'must be from 0 to 600 seconds, not 9999. Enter a value under Configuration → Network → Replica removal' },
      },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get(FIELD).setValue('9999')
    await wrapper.get(SAVE).trigger('click')
    await settle()
    expect(wrapper.get(ERROR).text()).toContain('from 0 to 600 seconds')
  })

  it('keeps saving disabled with its reason when the setting could not be read', async () => {
    vi.mocked(axios.get).mockRejectedValue(new Error('network down'))
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get(SAVE).attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="replica-removal-save-disabled-reason"]').exists()).toBe(true)
    expect(wrapper.find(ERROR).exists()).toBe(true)
  })
})
