import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'

import ModelWeightProvidersSettings from './ModelWeightProvidersSettings.vue'
import type { ModelWeightProviderView } from '@/utils/modelWeightProviders'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn(), isAxiosError: () => false } }))

const ONPREM: ModelWeightProviderView = {
  provider: 'onprem-ai',
  label: 'OnPrem AI model storage',
  access: 'license-key',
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
  access: 'none',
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

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
}

afterEach(() => {
  document.body.innerHTML = ''
  vi.mocked(axios.get).mockReset()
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
})
