import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'
import SoftwareUpdateChannelDialog from '@/components/SoftwareUpdateChannelDialog.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))

const SYSTEM_CONFIG = { timezone: 'Europe/Zurich', software_update_channel: 'stable' }

function byTestId<T extends HTMLElement = HTMLElement>(testId: string): T | null {
  return document.body.querySelector<T>(`[data-testid="${testId}"]`)
}

beforeEach(() => {
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: { ...SYSTEM_CONFIG } })
  vi.mocked(axios.put).mockReset()
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('SoftwareUpdateChannelDialog', () => {
  it('reads the stored channel when it opens, and saves a new one with the timezone as read', async () => {
    vi.mocked(axios.put).mockResolvedValue({
      data: { ...SYSTEM_CONFIG, software_update_channel: 'rc' },
    })
    const wrapper = mount(SoftwareUpdateChannelDialog, { props: { open: true }, attachTo: document.body })
    await flushPromises()
    expect(axios.get).toHaveBeenCalledWith('/api/config/system')
    const select = byTestId<HTMLSelectElement>('software-update-channel-select')!
    expect(select.value).toBe('stable')
    const save = byTestId<HTMLButtonElement>('software-update-channel-save')!
    expect(save.disabled).toBe(true)

    select.value = 'rc'
    select.dispatchEvent(new Event('change'))
    await flushPromises()
    expect(save.disabled).toBe(false)
    save.click()
    await flushPromises()

    expect(axios.put).toHaveBeenCalledWith('/api/config/system', {
      timezone: 'Europe/Zurich',
      software_update_channel: 'rc',
    })
    expect(wrapper.emitted('saved')).toHaveLength(1)
    expect(wrapper.emitted('update:open')).toEqual([[false]])
    wrapper.unmount()
  })

  it('says why when the stored channel cannot be read', async () => {
    vi.mocked(axios.get).mockRejectedValue({ response: { status: 503, data: { detail: '___probe___ starting' } } })
    const wrapper = mount(SoftwareUpdateChannelDialog, { props: { open: true }, attachTo: document.body })
    await flushPromises()
    expect(byTestId('software-update-channel-error')!.textContent).toContain('___probe___ starting')
    expect(byTestId<HTMLButtonElement>('software-update-channel-save')!.disabled).toBe(true)
    wrapper.unmount()
  })
})
