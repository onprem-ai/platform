import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import ApiGatewayStreamingSettingsCard from './ApiGatewayStreamingSettingsCard.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn() } }))

const path = '/api/config/api-gateway-streaming'
const setting = (value: boolean) => ({ api_gateway_stream_from_engine_return_json: value })
const render = () => mount(ApiGatewayStreamingSettingsCard, {
  global: { stubs: { DisabledReason: true } },
})

describe('Stream from engine, return JSON', () => {
  beforeEach(() => vi.resetAllMocks())

  it('explains the response format and which requests stay unchanged', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: setting(false) })
    const card = render()
    await flushPromises()
    expect(card.text()).toContain('Stream from engine, return JSON')
    const hint = card.get('input').attributes('aria-describedby')
    expect(card.get('#' + hint).text()).toBe('Existing streaming requests are unaffected.')
  })

  it.each([false, true])('reads %s and saves the opposite choice', async (enabled) => {
    vi.mocked(axios.get).mockResolvedValue({ data: setting(enabled) })
    vi.mocked(axios.put).mockResolvedValue({ data: setting(!enabled) })
    const card = render()
    expect(card.get('button').attributes('disabled')).toBeDefined()
    await flushPromises()
    expect(axios.get).toHaveBeenCalledWith(path)
    expect(card.get<HTMLInputElement>('input').element.checked).toBe(enabled)
    await card.get('input').setValue(!enabled)
    await card.get('button').trigger('click')
    await flushPromises()
    expect(axios.put).toHaveBeenCalledWith(path, setting(!enabled))
    expect(card.get<HTMLInputElement>('input').element.checked).toBe(!enabled)
  })

  it('keeps the switch unavailable if the saved setting is unknown', async () => {
    vi.mocked(axios.get).mockRejectedValue(new Error('Access denied'))
    const card = render()
    await flushPromises()
    expect(card.text()).toContain('Access denied')
    expect(card.find('input').exists()).toBe(false)
    expect(card.get('button').attributes('disabled')).toBeDefined()
  })

  it('keeps the unsaved value and reports a failed write', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: setting(false) })
    vi.mocked(axios.put).mockRejectedValue(new Error('Database unavailable'))
    const card = render()
    await flushPromises()
    await card.get('input').setValue(true)
    await card.get('button').trigger('click')
    await flushPromises()
    expect(card.text()).toContain('Database unavailable')
    expect(card.get<HTMLInputElement>('input').element.checked).toBe(true)
  })
})
