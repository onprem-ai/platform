import { afterEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'

import ModelWeightProvidersSettings from './ModelWeightProvidersSettings.vue'
import type { ModelWeightProviderView } from '@/utils/modelWeightProviders'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn(), isAxiosError: () => false } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const SET_ACCESS_TOKEN_PATH = '/api/v1/settings/model-weight-providers/set-access-token'
const CLEAR_ACCESS_TOKEN_PATH = '/api/v1/settings/model-weight-providers/clear-access-token'

const ONPREM: ModelWeightProviderView = {
  provider: 'onprem-ai',
  label: 'OnPrem AI model storage',
  access: 'license-key',
  access_token_configured: null,
  access_token_unavailable_reason:
    'OnPrem AI model storage takes no access token: its downloads use the license key. Set it under Configuration → General → License Key.',
  signs_model_weights: true,
  signing_unavailable_reason: null,
  verify_signatures: true,
  sigstore_identity: 'https://onprem.ai/signing/model-weights',
  sigstore_issuer: null,
  model_weight_count: 3,
  updated_at: '2026-11-07T10:00:00Z',
}
const HUGGINGFACE: ModelWeightProviderView = {
  ...ONPREM,
  provider: 'huggingface',
  label: 'Hugging Face',
  access: 'access-token',
  access_token_configured: false,
  access_token_unavailable_reason: null,
  signs_model_weights: false,
  signing_unavailable_reason: 'Hugging Face publishes no signatures for its model weights.',
  model_weight_count: 0,
}

function mountProviders() {
  return mount(ModelWeightProvidersSettings, {
    attachTo: document.body,
    global: {
      stubs: {
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span><slot /></span>' },
      },
    },
  })
}

/** The control plane's answers: the license key status and the provider list. */
function answerProviders(providers: ModelWeightProviderView[]): void {
  vi.mocked(axios.get).mockImplementation(async (path: string) =>
    path === '/api/config/license-key'
      ? { data: { configured: true } }
      : { data: { model_weight_providers: providers } },
  )
}

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
}

afterEach(() => {
  document.body.innerHTML = ''
  vi.mocked(axios.get).mockReset()
  vi.mocked(axios.post).mockReset()
})

describe('ModelWeightProvidersSettings', () => {
  it('shows a spinner row until the providers are answered', async () => {
    vi.mocked(axios.get).mockReturnValue(new Promise(() => {}))
    const wrapper = mountProviders()
    await flushPromises()
    expect(byTestId('providers-loading')).not.toBeNull()
    wrapper.unmount()
  })

  it('lists each provider with its access, its signing policy and why one is not verified', async () => {
    vi.mocked(axios.get).mockImplementation(async (path: string) =>
      path === '/api/config/license-key'
        ? { data: { configured: true } }
        : { data: { model_weight_providers: [ONPREM, HUGGINGFACE] } },
    )
    const wrapper = mountProviders()
    await flushPromises()
    expect(byTestId('provider-access-onprem-ai')!.textContent).toContain('License key: configured')
    expect(byTestId('provider-signing-onprem-ai')!.textContent).toContain(
      'On, signed by https://onprem.ai/signing/model-weights',
    )
    expect(byTestId('provider-signing-huggingface')!.textContent).toContain('Not offered')
    // The action stays drawn, disabled with the reason.
    const huggingfacePolicy = byTestId('provider-signing-policy-huggingface') as HTMLButtonElement
    expect(huggingfacePolicy.disabled).toBe(true)
    expect(huggingfacePolicy.title).toContain('publishes no signatures')
    expect((byTestId('provider-signing-policy-onprem-ai') as HTMLButtonElement).disabled).toBe(false)
    wrapper.unmount()
  })

  it('names a verification without a signer as downloads on hold', async () => {
    vi.mocked(axios.get).mockImplementation(async (path: string) =>
      path === '/api/config/license-key'
        ? { data: { configured: false } }
        : { data: { model_weight_providers: [{ ...ONPREM, sigstore_identity: null }] } },
    )
    const wrapper = mountProviders()
    await flushPromises()
    expect(byTestId('provider-signing-onprem-ai')!.textContent).toContain('On, signer not set')
    expect(byTestId('provider-access-onprem-ai')!.textContent).toContain('License key: not set')
    wrapper.unmount()
  })

  it('starts each row with the provider\'s logo', async () => {
    vi.mocked(axios.get).mockImplementation(async (path: string) =>
      path === '/api/config/license-key'
        ? { data: { configured: true } }
        : { data: { model_weight_providers: [ONPREM, HUGGINGFACE] } },
    )
    const wrapper = mountProviders()
    await flushPromises()
    expect(wrapper.get('[data-testid="provider-logo-onprem-ai"]').attributes('src')).toMatch(/onprem_logo_(black|white)\.svg$/)
    // Hugging Face's logo is drawn in the text color, so it follows the theme.
    expect(wrapper.get('[data-testid="provider-logo-huggingface"] path').attributes('fill')).toBe('currentColor')
    wrapper.unmount()
  })

  it('shows whether an access token is stored for a provider that takes one', async () => {
    answerProviders([ONPREM, HUGGINGFACE])
    const wrapper = mountProviders()
    await flushPromises()
    expect(byTestId('provider-access-huggingface')!.textContent).toContain('Access token: not set')
    expect(byTestId('provider-access-huggingface')!.textContent).not.toContain('None needed')
    wrapper.unmount()

    answerProviders([ONPREM, { ...HUGGINGFACE, access_token_configured: true }])
    const configured = mountProviders()
    await flushPromises()
    expect(byTestId('provider-access-huggingface')!.textContent).toContain('Access token: configured')
    configured.unmount()
  })

  it('keeps "None needed" for a provider that takes nothing', async () => {
    answerProviders([
      {
        ...HUGGINGFACE,
        access: 'none',
        access_token_configured: null,
        access_token_unavailable_reason: '___probe___ takes no access token: its model weights download without one.',
      },
    ])
    const wrapper = mountProviders()
    await flushPromises()
    expect(byTestId('provider-access-huggingface')!.textContent).toContain('None needed')
    const action = byTestId('provider-access-token-huggingface') as HTMLButtonElement
    expect(action.disabled).toBe(true)
    expect(action.title).toContain('takes no access token')
    wrapper.unmount()
  })

  it('draws the access token action on every row, disabled with its reason where none is taken', async () => {
    answerProviders([ONPREM, HUGGINGFACE])
    const wrapper = mountProviders()
    await flushPromises()
    const huggingface = byTestId('provider-access-token-huggingface') as HTMLButtonElement
    expect(huggingface.disabled).toBe(false)
    expect(huggingface.title).toBe('Access token of Hugging Face')
    const onprem = byTestId('provider-access-token-onprem-ai') as HTMLButtonElement
    expect(onprem.disabled).toBe(true)
    expect(onprem.title).toContain('its downloads use the license key')
    expect(onprem.title).toContain('Configuration → General → License Key')
    wrapper.unmount()
  })

  it('stores an access token and shows the providers the control plane answered', async () => {
    answerProviders([ONPREM, HUGGINGFACE])
    vi.mocked(axios.post).mockResolvedValue({
      data: { model_weight_providers: [ONPREM, { ...HUGGINGFACE, access_token_configured: true }] },
    })
    const wrapper = mountProviders()
    await flushPromises()
    byTestId('provider-access-token-huggingface')!.click()
    await vi.waitFor(() => {
      expect(byTestId('access-token-input')).not.toBeNull()
    })
    expect(byTestId('access-token-state')!.textContent).toContain('No access token is stored')
    await new DOMWrapper(byTestId('access-token-input')!).setValue('hf_probe_token')
    byTestId('access-token-save')!.click()
    await vi.waitFor(() => {
      expect(axios.post).toHaveBeenCalledWith(SET_ACCESS_TOKEN_PATH, {
        provider: 'huggingface',
        access_token: 'hf_probe_token',
      })
    })
    await vi.waitFor(() => {
      expect(byTestId('provider-access-huggingface')!.textContent).toContain('Access token: configured')
    })
    wrapper.unmount()
  })

  it('clears a stored access token and shows the providers the control plane answered', async () => {
    answerProviders([ONPREM, { ...HUGGINGFACE, access_token_configured: true }])
    vi.mocked(axios.post).mockResolvedValue({
      data: { model_weight_providers: [ONPREM, HUGGINGFACE] },
    })
    const wrapper = mountProviders()
    await flushPromises()
    byTestId('provider-access-token-huggingface')!.click()
    await vi.waitFor(() => {
      expect(byTestId('access-token-clear')).not.toBeNull()
    })
    expect(byTestId('access-token-state')!.textContent).toContain('An access token is stored')
    byTestId('access-token-clear')!.click()
    await vi.waitFor(() => {
      expect(axios.post).toHaveBeenCalledWith(CLEAR_ACCESS_TOKEN_PATH, { provider: 'huggingface' })
    })
    await vi.waitFor(() => {
      expect(byTestId('provider-access-huggingface')!.textContent).toContain('Access token: not set')
    })
    wrapper.unmount()
  })
})
