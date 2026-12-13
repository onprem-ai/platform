import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import { toast } from 'vue-sonner'
import ProviderAccessTokenDialog from '@/components/ProviderAccessTokenDialog.vue'
import type { ModelWeightProviderView } from '@/utils/modelWeightProviders'

vi.mock('axios', () => ({ default: { post: vi.fn(), get: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const SET_PATH = '/api/v1/settings/model-weight-providers/set-access-token'
const CLEAR_PATH = '/api/v1/settings/model-weight-providers/clear-access-token'
const REPORT_ID = '01a0e193-2643-794a-bdfc-eff89004127e'

function providerView(overrides: Partial<ModelWeightProviderView> = {}): ModelWeightProviderView {
  return {
    provider: 'huggingface',
    label: 'Hugging Face',
    access: 'access-token',
    access_token_configured: false,
    access_token_unavailable_reason: null,
    signs_model_weights: false,
    signing_unavailable_reason: 'Hugging Face publishes no signatures for its model weights.',
    verify_signatures: false,
    sigstore_identity: null,
    sigstore_issuer: null,
    model_weight_count: 2,
    updated_at: '2026-11-07T10:00:00Z',
    ...overrides,
  }
}

/** The dialog teleports its content to the body, like every dialog here. */
function element(testId: string): HTMLElement {
  const found = document.body.querySelector(`[data-testid="${testId}"]`)
  if (found === null) {
    throw new Error(`no element with data-testid="${testId}" in the open dialog`)
  }
  return found as HTMLElement
}

function input(): HTMLInputElement {
  return element('access-token-input') as HTMLInputElement
}

function button(testId: string): HTMLButtonElement {
  return element(testId) as HTMLButtonElement
}

async function typeToken(value: string): Promise<void> {
  await new DOMWrapper(input()).setValue(value)
}

function mountDialog(provider: ModelWeightProviderView): VueWrapper {
  return mount(ProviderAccessTokenDialog, {
    props: { open: true, provider },
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
}

async function opened(): Promise<void> {
  await vi.waitFor(() => {
    expect(document.body.querySelector('[data-testid="access-token-input"]')).not.toBeNull()
  })
}

beforeEach(() => {
  vi.mocked(axios.post).mockReset().mockResolvedValue({ data: { model_weight_providers: [] } })
  vi.mocked(toast.success).mockReset()
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('ProviderAccessTokenDialog', () => {
  it('takes the token in a labelled password field that is never prefilled', async () => {
    mountDialog(providerView({ access_token_configured: true }))
    await opened()
    expect(input().type).toBe('password')
    expect(input().getAttribute('autocomplete')).toBe('off')
    expect(input().value).toBe('')
    expect(input().placeholder).toBe('')
    const label = document.body.querySelector(`label[for="${input().id}"]`)
    expect(label?.textContent).toBe('Access token')
  })

  it('states whether a token is stored now', async () => {
    const wrapper = mountDialog(providerView({ access_token_configured: true }))
    await opened()
    expect(element('access-token-state').textContent).toContain('An access token is stored')
    await wrapper.setProps({ provider: providerView({ access_token_configured: false }) })
    expect(element('access-token-state').textContent).toContain('No access token is stored')
  })

  it('keeps Save disabled while the field is empty', async () => {
    mountDialog(providerView())
    await opened()
    expect(button('access-token-save').disabled).toBe(true)
    await typeToken('hf_probe_token')
    expect(button('access-token-save').disabled).toBe(false)
  })

  it('always draws Clear token, disabled with its reason when no token is stored', async () => {
    const wrapper = mountDialog(providerView({ access_token_configured: false }))
    await opened()
    expect(button('access-token-clear').disabled).toBe(true)
    expect(button('access-token-clear').title).toContain('No access token is stored for Hugging Face')
    await wrapper.setProps({ provider: providerView({ access_token_configured: true }) })
    expect(button('access-token-clear').disabled).toBe(false)
  })

  it('saves the typed token for the provider, emits the answered providers and closes', async () => {
    const answered = [providerView({ access_token_configured: true })]
    vi.mocked(axios.post).mockResolvedValue({ data: { model_weight_providers: answered } })
    const wrapper = mountDialog(providerView())
    await opened()
    await typeToken('hf_probe_token')
    button('access-token-save').click()
    await vi.waitFor(() => {
      expect(axios.post).toHaveBeenCalledWith(SET_PATH, {
        provider: 'huggingface',
        access_token: 'hf_probe_token',
      })
    })
    await vi.waitFor(() => {
      expect(wrapper.emitted('saved')).toEqual([[answered]])
    })
    expect(wrapper.emitted('update:open')?.at(-1)).toEqual([false])
    expect(toast.success).toHaveBeenCalledWith('Access token saved for Hugging Face.')
  })

  it('clears the stored token, emits the answered providers and closes', async () => {
    const answered = [providerView({ access_token_configured: false })]
    vi.mocked(axios.post).mockResolvedValue({ data: { model_weight_providers: answered } })
    const wrapper = mountDialog(providerView({ access_token_configured: true }))
    await opened()
    button('access-token-clear').click()
    await vi.waitFor(() => {
      expect(axios.post).toHaveBeenCalledWith(CLEAR_PATH, { provider: 'huggingface' })
    })
    await vi.waitFor(() => {
      expect(wrapper.emitted('saved')).toEqual([[answered]])
    })
    expect(wrapper.emitted('update:open')?.at(-1)).toEqual([false])
    expect(toast.success).toHaveBeenCalledWith('Access token cleared for Hugging Face.')
  })

  it('opens with an empty field again after it was closed with a typed token', async () => {
    const wrapper = mountDialog(providerView())
    await opened()
    await typeToken('hf_probe_token')
    await wrapper.setProps({ open: false })
    await wrapper.setProps({ open: true })
    await opened()
    expect(input().type).toBe('password')
    expect(input().value).toBe('')
    expect(button('access-token-save').disabled).toBe(true)
  })

  it('shows the reason of a refused save, keeps the dialog open and emits nothing', async () => {
    const detail = '___probe___ the access token is malformed: it must start with hf_'
    vi.mocked(axios.post).mockRejectedValue({ response: { status: 422, data: { detail } } })
    const wrapper = mountDialog(providerView())
    await opened()
    await typeToken('not-a-token')
    button('access-token-save').click()
    await vi.waitFor(() => {
      expect(element('access-token-error').textContent).toContain(detail)
    })
    expect(wrapper.emitted('saved')).toBeUndefined()
    expect(wrapper.emitted('update:open')).toBeUndefined()
    expect(document.body.querySelector('[data-testid="api-failure-error-report"]')).toBeNull()
    expect(input().value).toBe('not-a-token')
    expect(toast.success).not.toHaveBeenCalled()
  })

  it('carries the error report id of a failure that wrote one', async () => {
    vi.mocked(axios.post).mockRejectedValue({
      response: {
        status: 409,
        data: { detail: '___probe___ this provider takes no access token', error_report_id: REPORT_ID },
      },
    })
    mountDialog(providerView({ access_token_configured: true }))
    await opened()
    button('access-token-clear').click()
    await vi.waitFor(() => {
      expect(element('access-token-error').textContent).toContain('takes no access token')
    })
    expect(element('api-failure-error-report').textContent).toContain(REPORT_ID)
  })
})
