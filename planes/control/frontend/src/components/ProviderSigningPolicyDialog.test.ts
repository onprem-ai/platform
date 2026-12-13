import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, mount, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import ProviderSigningPolicyDialog from '@/components/ProviderSigningPolicyDialog.vue'
import type { ModelWeightProviderView } from '@/utils/modelWeightProviders'

vi.mock('axios', () => ({ default: { post: vi.fn(), get: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const UPDATE_PATH = '/api/v1/settings/model-weight-providers/update-signing-policy'
const TRUST_PATH = '/api/v1/settings/model-weight-providers/model-signing-trust'
const TRUST = {
  certificate_authorities: [
    {
      common_name: 'OnPrem AI Signing Root CA',
      organization: 'OnPrem AI',
      valid_from: '2026-11-01T20:24:16Z',
      valid_until: '2046-11-01T20:24:16Z',
      sha256_fingerprint: '36:52:E4',
    },
  ],
}

function providerView(overrides: Partial<ModelWeightProviderView> = {}): ModelWeightProviderView {
  return {
    provider: 'onprem-ai',
    label: 'OnPrem AI model storage',
    access: 'license-key',
    access_token_configured: null,
    access_token_unavailable_reason:
      'OnPrem AI model storage takes no access token: its downloads use the license key. Set it under Configuration → General → License Key.',
    signs_model_weights: true,
    signing_unavailable_reason: null,
    verify_signatures: true,
    sigstore_identity: null,
    sigstore_issuer: null,
    model_weight_count: 4,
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

/** The teleported input is found in the document and wrapped for setValue. */
async function setInputValue(testId: string, value: string): Promise<void> {
  await new DOMWrapper(element(testId)).setValue(value)
}

function click(testId: string): void {
  element(testId).click()
}

function switchChecked(): boolean {
  return element('signing-policy-verify').getAttribute('data-state') === 'checked'
}

function mountDialog(provider: ModelWeightProviderView | null): VueWrapper {
  return mount(ProviderSigningPolicyDialog, {
    props: { open: provider !== null, provider },
    attachTo: document.body,
  })
}

beforeEach(() => {
  vi.mocked(axios.post).mockReset().mockResolvedValue({ data: { model_weight_providers: [] } })
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: TRUST })
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('ProviderSigningPolicyDialog', () => {
  it('shows the provider\'s current policy in the form', async () => {
    mountDialog(
      providerView({
        sigstore_identity: 'signer@acme.example',
        sigstore_issuer: 'https://accounts.acme.example',
      }),
    )
    await vi.waitFor(() => {
      expect(element('signing-policy-identity')).not.toBeNull()
    })
    expect((element('signing-policy-identity') as HTMLInputElement).value).toBe(
      'signer@acme.example',
    )
    expect((element('signing-policy-issuer') as HTMLInputElement).value).toBe(
      'https://accounts.acme.example',
    )
    expect(
      document.body.querySelector('[data-testid="signing-policy-hold-note"]'),
    ).toBeNull()
  })

  it('treats an identity without an issuer as a complete policy', async () => {
    mountDialog(
      providerView({ sigstore_identity: 'https://onprem.ai/signing/model-weights' }),
    )
    await vi.waitFor(() => {
      expect(element('signing-policy-identity')).not.toBeNull()
    })
    expect(
      document.body.querySelector('[data-testid="signing-policy-hold-note"]'),
    ).toBeNull()
    // No issuer stored: the issuer stays folded away under Advanced, and its field
    // shows no example value that could be read as a stored one.
    expect((element('signing-policy-advanced') as HTMLDetailsElement).open).toBe(false)
    expect((element('signing-policy-issuer') as HTMLInputElement).placeholder).toBe('')
  })

  it('opens the advanced section when an issuer is stored', async () => {
    mountDialog(providerView({
      sigstore_identity: 'signer@acme.example',
      sigstore_issuer: 'https://accounts.acme.example',
    }))
    await vi.waitFor(() => {
      expect(element('signing-policy-advanced')).not.toBeNull()
    })
    expect((element('signing-policy-advanced') as HTMLDetailsElement).open).toBe(true)
  })

  it('names the certificate authority the check trusts, as the control plane answered', async () => {
    mountDialog(providerView({ sigstore_identity: 'https://onprem.ai/signing/model-weights' }))
    await vi.waitFor(() => {
      expect(element('signing-policy-trust-authority')).not.toBeNull()
    })
    expect(axios.get).toHaveBeenCalledWith(TRUST_PATH)
    const authority = element('signing-policy-trust-authority').textContent ?? ''
    expect(authority).toContain('OnPrem AI Signing Root CA')
    expect(authority).toContain('built into the inference node')
    expect(authority).toContain('Nov 1, 2046')
  })

  it('shows the reason when what the check trusts cannot be read', async () => {
    vi.mocked(axios.get).mockReset().mockRejectedValue({
      isAxiosError: true,
      response: { status: 500, data: { detail: 'The trusted root does not parse.' } },
    })
    mountDialog(providerView())
    await vi.waitFor(() => {
      expect(element('signing-policy-trust-error').textContent).toContain('The trusted root does not parse.')
    })
  })

  it('says what an on-policy without a signer holds up', async () => {
    mountDialog(providerView())
    await vi.waitFor(() => {
      expect(element('signing-policy-hold-note')).not.toBeNull()
    })
    expect(element('signing-policy-hold-note').textContent).toContain(
      'downloads from this provider are on hold',
    )
  })

  it('presents the choice as the operator\'s, without judging either option', async () => {
    mountDialog(providerView())
    await vi.waitFor(() => {
      expect(element('signing-policy-identity')).not.toBeNull()
    })
    const description = document.body.textContent ?? ''
    expect(description).toContain('Your choice')
    expect(description).toContain('downloaded without signature verification')
    expect(description).not.toContain('development')
  })

  it('saves a completed on-policy: verification, identity, and issuer together', async () => {
    const wrapper = mountDialog(providerView())
    await vi.waitFor(() => {
      expect(element('signing-policy-identity')).not.toBeNull()
    })
    await setInputValue('signing-policy-identity', 'signer@acme.example')
    await setInputValue('signing-policy-issuer', 'https://accounts.acme.example')
    click('signing-policy-save')
    await vi.waitFor(() => {
      expect(axios.post).toHaveBeenCalledWith(UPDATE_PATH, {
        provider: 'onprem-ai',
        verify_signatures: true,
        sigstore_identity: 'signer@acme.example',
        sigstore_issuer: 'https://accounts.acme.example',
      })
    })
    await vi.waitFor(() => {
      expect(wrapper.emitted('saved')).toHaveLength(1)
    })
    expect(wrapper.emitted('update:open')?.at(-1)).toEqual([false])
  })

  it('lets the operator turn verification off: their decision, saved as such', async () => {
    mountDialog(
      providerView({
        sigstore_identity: 'signer@acme.example',
        sigstore_issuer: 'https://accounts.acme.example',
      }),
    )
    await vi.waitFor(() => {
      expect(element('signing-policy-verify')).not.toBeNull()
    })
    expect(switchChecked()).toBe(true)
    click('signing-policy-verify')
    await vi.waitFor(() => {
      expect(switchChecked()).toBe(false)
    })
    click('signing-policy-save')
    await vi.waitFor(() => {
      expect(axios.post).toHaveBeenCalledWith(UPDATE_PATH, {
        provider: 'onprem-ai',
        verify_signatures: false,
        sigstore_identity: 'signer@acme.example',
        sigstore_issuer: 'https://accounts.acme.example',
      })
    })
  })

  it('saves an intentionally incomplete on-policy rather than blocking it', async () => {
    mountDialog(providerView())
    await vi.waitFor(() => {
      expect(element('signing-policy-save')).not.toBeNull()
    })
    click('signing-policy-save')
    await vi.waitFor(() => {
      expect(axios.post).toHaveBeenCalledWith(UPDATE_PATH, {
        provider: 'onprem-ai',
        verify_signatures: true,
        sigstore_identity: null,
        sigstore_issuer: null,
      })
    })
  })

  it('renders a refused save inline, complete and selectable', async () => {
    const detail = '___probe___ the control plane could not store the policy'
    vi.mocked(axios.post).mockRejectedValue({
      response: { status: 422, data: { detail } },
    })
    mountDialog(providerView())
    await vi.waitFor(() => {
      expect(element('signing-policy-save')).not.toBeNull()
    })
    click('signing-policy-save')
    await vi.waitFor(() => {
      expect(element('signing-policy-error').textContent).toContain('could not store the policy')
    })
  })
})
