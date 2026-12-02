import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import CertificatesCard from '@/components/CertificatesCard.vue'
import {
  getCertificates,
  getRootCertificatePem,
  rotateRootCertificate,
  setAdditionalCertificateNames,
  setCertificateSource,
  setMinimumTlsVersion,
  uploadCertificate,
  type CertificatesView,
  type PortMinimumTlsVersion,
  type IssuedCertificateView,
  type PublicCertificateView,
  type TrustedCertificateAuthoritiesView,
  type TrustedCertificateAuthorityView,
  type UnusableTrustedFileView,
} from '@/utils/certificateCommands'
import { downloadTextFile } from '@/utils/downloadTextFile'
import { copyToClipboard } from '@/utils/clipboard'
import { showFailureToast } from '@/utils/error'

vi.mock('@/utils/certificateCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/certificateCommands')>()),
  getCertificates: vi.fn(),
  getRootCertificatePem: vi.fn(),
  rotateRootCertificate: vi.fn(),
  uploadCertificate: vi.fn(),
  setCertificateSource: vi.fn(),
  setAdditionalCertificateNames: vi.fn(),
  setMinimumTlsVersion: vi.fn(),
}))
vi.mock('@/utils/downloadTextFile', () => ({ downloadTextFile: vi.fn() }))
vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn() }))
vi.mock('@/utils/error', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/error')>()),
  showFailureToast: vi.fn(() => '___probe___'),
}))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
// The permissions the control plane computes for the Administrator role, as far as
// this component asks; an operator without them gets an empty list.
const ADMINISTRATOR_PERMISSIONS: string[] = ['certificates:write']
const authState = {
  permissions: [...ADMINISTRATOR_PERMISSIONS],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
}
vi.mock('@/stores/auth', () => ({ useAuthStore: () => authState }))

// Not a sentence the card could compose: the card must show the control plane's words.
const ROTATION_SUMMARY = '___probe___ 1 of 2 inference nodes use the new root.'
const REFUSAL = '___probe___ the certificate does not cover 192.0.2.80'

function surface(endpoint: 'edge-control-plane' | 'edge-inference-api', overrides: Partial<PublicCertificateView> = {}): PublicCertificateView {
  return {
    endpoint,
    surface: endpoint,
    certificate_source: 'issued',
    subject_alternative_names: ['192.0.2.80', 'localhost'],
    not_valid_after: '2031-01-01T00:00:00Z',
    sha256_fingerprint: 'ab'.repeat(32),
    uploaded_available: false,
    provisioned_available: false,
    provisioned_files_read_at: null,
    provisioned_files_not_in_use: false,
    uncovered_machine_addresses: [],
    ...overrides,
  }
}

function minimumTls(
  port: PortMinimumTlsVersion['port'],
  overrides: Partial<PortMinimumTlsVersion> = {},
): PortMinimumTlsVersion {
  return {
    port,
    minimum_tls_version: '1.2',
    source: 'default',
    stored_minimum_tls_version: null,
    deployment_variable:
      port === 'inference_port' ? 'MINIMUM_TLS_VERSION_INFERENCE_PORT' : 'MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT',
    ...overrides,
  }
}

function trustedCertificateAuthorities(
  overrides: Partial<TrustedCertificateAuthoritiesView> = {},
): TrustedCertificateAuthoritiesView {
  return {
    cp_backend_instance_id: '00000000-0000-4000-8000-000000000000',
    folder_present: true,
    loaded_at: '2026-01-01T00:00:00Z',
    certificate_authorities: [],
    unusable_files: [],
    restart_required: false,
    ...overrides,
  }
}

function trustedAuthority(overrides: Partial<TrustedCertificateAuthorityView> = {}): TrustedCertificateAuthorityView {
  return {
    file_name: '___probe___-ca.pem',
    position_in_file: 1,
    subject: 'CN=___probe___ certificate authority',
    sha256_fingerprint: 'ef'.repeat(32),
    not_valid_after: '2031-01-01T00:00:00Z',
    expired: false,
    is_certificate_authority: true,
    state: 'loaded',
    ...overrides,
  }
}

function unusableTrustedFile(overrides: Partial<UnusableTrustedFileView> = {}): UnusableTrustedFileView {
  return {
    file_name: '___probe___-ca.der',
    reason:
      '___probe___ /etc/onprem-ai/trusted-certificate-authorities/___probe___-ca.der holds no PEM certificate ' +
      '(-----BEGIN CERTIFICATE-----); convert it with: openssl x509 -inform der -in <file> -out <file>.pem',
    error_report_id: null,
    ...overrides,
  }
}

function viewFixture(overrides: Partial<CertificatesView> = {}): CertificatesView {
  return {
    additional_certificate_names: [],
    minimum_tls_versions: [minimumTls('inference_port'), minimumTls('control_plane_port')],
    root: {
      common_name: '___probe___ root',
      download_filename: 'onprem-ai-root-ca.crt',
      sha256_fingerprint: 'cd'.repeat(32),
      subject: 'CN=___probe___ root',
      issuer: 'CN=___probe___ root',
      not_valid_before: '2026-01-01T00:00:00Z',
      not_valid_after: '2036-01-01T00:00:00Z',
    },
    public_certificates: [surface('edge-control-plane'), surface('edge-inference-api')],
    issued_certificates: [],
    rotation: {
      in_progress: false,
      previous_root_common_name: null,
      previous_root_sha256_fingerprint: null,
      inference_nodes_total: 0,
      inference_nodes_on_new_root: 0,
      waiting_inference_nodes: [],
      server_certificates_on_new_root: true,
      certificates_still_on_previous_root: 0,
      summary: 'No rotation in progress.',
    },
    trusted_certificate_authorities: trustedCertificateAuthorities(),
    ...overrides,
  }
}

function issuedCertificate(overrides: Partial<IssuedCertificateView> = {}): IssuedCertificateView {
  return {
    issued_certificate_id: '00000000-0000-4000-8000-000000000001',
    certificate_kind: 'inference-node',
    endpoint: null,
    inference_node_id: '___probe___-node',
    inference_node_display_name: null,
    source: 'issued',
    issued_by_root: '___probe___ root',
    serial_number: 'abc123',
    subject_alternative_names: [],
    issued_at: '2026-01-01T00:00:00Z',
    not_valid_before: '2026-01-01T00:00:00Z',
    not_valid_after: '2031-01-01T00:00:00Z',
    revoked_at: null,
    state: 'valid',
    state_detail: 'valid, renewed automatically',
    ...overrides,
  }
}

async function mountCard() {
  const wrapper = mount(CertificatesCard, {
    attachTo: document.body,
    // The real RouterLink needs a router instance; the docs link and the trusted
    // authorities' error report links are the ones this card renders, and the tests
    // read where the error report link goes.
    global: {
      stubs: {
        RouterLink: {
          props: ['to'],
          template: '<a :href="typeof to === \'string\' ? to : JSON.stringify(to)"><slot /></a>',
        },
      },
    },
  })
  await flushPromises()
  return wrapper
}

/** Choose a port's minimum TLS version in its dropdown, as a person does. */
function chooseTls(port: string, version: string): void {
  const select = byTestId(`certificates-minimum-tls-${port}-select`) as HTMLSelectElement
  select.value = version
  select.dispatchEvent(new Event('change'))
}

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector(`[data-testid="${testId}"]`)
}

beforeEach(() => {
  authState.permissions = [...ADMINISTRATOR_PERMISSIONS]
  vi.mocked(getCertificates).mockResolvedValue(viewFixture())
})

afterEach(() => {
  document.body.innerHTML = ''
  vi.clearAllMocks()
})

describe('CertificatesCard', () => {
  it('explains each certificate source in its own part, from the info icon', async () => {
    const wrapper = await mountCard()
    byTestId('certificates-source-edge-control-plane-why')!.click()
    await flushPromises()
    const explained = byTestId('certificates-source-edge-control-plane-explained')!
    expect([...explained.querySelectorAll('h4')].map((heading) => heading.textContent)).toEqual([
      'Built-in',
      'Uploaded',
      'Installer files',
    ])
    expect(byTestId('certificates-source-edge-control-plane-issued-state')?.textContent?.trim()).toBe('In use.')
    expect(byTestId('certificates-source-edge-control-plane-uploaded-state')?.textContent).toContain(
      'Not available: No uploaded certificate is stored',
    )
    expect(byTestId('certificates-source-edge-control-plane-provisioned-state')?.textContent).toContain(
      'installed without certificate files',
    )
    // Where the installer keeps the files lives in the guide alone, linked here.
    expect(explained.querySelector('a')?.getAttribute('href')).toContain('provisioned-certificates')
    wrapper.unmount()
  })

  it('names no path, setting or command of the installer: the guide holds them', async () => {
    const wrapper = await mountCard()
    for (const hint of document.body.querySelectorAll('[aria-label]')) {
      expect(hint.getAttribute('aria-label')).not.toMatch(/\/etc\/onprem-ai\/control-plane|TLS_CERTIFICATE_FILE|install directory/)
    }
    expect(document.body.textContent).not.toMatch(/\/etc\/onprem-ai\/control-plane|TLS_CERTIFICATE_FILE|install directory/)
    wrapper.unmount()
  })

  it('copies the root CA as the PEM text the control plane serves', async () => {
    const pem = '-----BEGIN CERTIFICATE-----\n___probe___\n-----END CERTIFICATE-----\n'
    vi.mocked(getRootCertificatePem).mockResolvedValue(pem)
    const wrapper = await mountCard()
    byTestId('certificates-root-copy')!.click()
    await flushPromises()
    expect(copyToClipboard).toHaveBeenCalledWith(pem, 'Root CA copied')
    wrapper.unmount()
  })

  it('says why the root CA could not be copied', async () => {
    const failure = new Error('___probe___ unreachable')
    vi.mocked(getRootCertificatePem).mockRejectedValue(failure)
    const wrapper = await mountCard()
    byTestId('certificates-root-copy')!.click()
    await flushPromises()
    expect(copyToClipboard).not.toHaveBeenCalled()
    expect(showFailureToast).toHaveBeenCalledWith(
      'The root CA could not be copied',
      failure,
      'The root CA could not be copied',
    )
    wrapper.unmount()
  })

  it('draws every part with absence markers when there is nothing to show', async () => {
    const wrapper = await mountCard()
    expect(byTestId('certificates-root-name')?.textContent).toBe('___probe___ root')
    for (const endpoint of ['edge-control-plane', 'edge-inference-api']) {
      expect(byTestId(`certificates-installer-files-${endpoint}`)?.textContent?.trim()).toBe('N/A')
      expect(byTestId(`certificates-installer-read-${endpoint}`)?.textContent).toBe('N/A')
      expect(byTestId(`certificates-uncovered-${endpoint}`)?.textContent).toBe('N/A')
      expect(byTestId(`certificates-provisioned-changed-${endpoint}`)?.textContent).toBe('N/A')
      // Every source option is drawn; the unavailable ones are disabled with the reason.
      const installerFiles = byTestId(`certificates-source-${endpoint}-provisioned`) as HTMLOptionElement
      expect(installerFiles.disabled).toBe(true)
      expect(installerFiles.textContent).toBe('Installer files (not set at install)')
      const uploaded = byTestId(`certificates-source-${endpoint}-uploaded`) as HTMLOptionElement
      expect(uploaded.disabled).toBe(true)
      expect(uploaded.textContent).toBe('Uploaded (none stored)')
    }
    expect(byTestId('certificates-issued-empty')?.textContent?.trim()).toBe('No certificate is in use yet.')
    expect(byTestId('certificates-rotation-summary')?.textContent?.trim()).toBe('No rotation in progress.')
    wrapper.unmount()
  })

  it('draws the parts and disables the actions when the view cannot be read', async () => {
    vi.mocked(getCertificates).mockRejectedValue(new Error('___probe___ unreachable'))
    const wrapper = await mountCard()
    expect(byTestId('certificates-load-error')?.textContent).toContain('___probe___ unreachable')
    expect(byTestId('certificates-root-name')?.textContent).toBe('N/A')
    expect(byTestId('certificates-rotation-summary')?.textContent?.trim()).toBe('N/A')
    expect((byTestId('certificates-rotate') as HTMLButtonElement).disabled).toBe(true)
    wrapper.unmount()
  })

  it('shows the control plane\'s rotation progress and disables a second rotation', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({ rotation: { ...viewFixture().rotation, in_progress: true, summary: ROTATION_SUMMARY } }),
    )
    const wrapper = await mountCard()
    expect(byTestId('certificates-rotation-summary')?.textContent?.trim()).toBe(ROTATION_SUMMARY)
    expect((byTestId('certificates-rotate') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('certificates-rotate-why')?.getAttribute('aria-label')).toContain('rotation is in progress')
    wrapper.unmount()
  })

  it('rotates with the password and downloads the new root', async () => {
    vi.mocked(rotateRootCertificate).mockResolvedValue({
      root: viewFixture().root,
      certificate_pem: '___probe___ pem',
    })
    const wrapper = await mountCard()
    ;(byTestId('certificates-rotate') as HTMLButtonElement).click()
    await flushPromises()
    const passwordInput = byTestId('certificates-password') as HTMLInputElement
    passwordInput.value = '___probe___-password'
    passwordInput.dispatchEvent(new Event('input'))
    await flushPromises()
    ;(byTestId('certificates-rotate-confirm') as HTMLButtonElement).click()
    await flushPromises()
    expect(rotateRootCertificate).toHaveBeenCalledWith('___probe___-password')
    expect(downloadTextFile).toHaveBeenCalledWith('___probe___ pem', 'onprem-ai-root-ca.crt', 'application/x-pem-file')
    wrapper.unmount()
  })

  it('keeps an upload refusal in the dialog with the control plane\'s words', async () => {
    vi.mocked(uploadCertificate).mockRejectedValue({ isAxiosError: true, response: { status: 422, data: { detail: REFUSAL } } })
    const wrapper = await mountCard()
    ;(byTestId('certificates-upload-edge-control-plane') as HTMLButtonElement).click()
    await flushPromises()
    for (const [testId, value] of [['certificates-upload-chain', 'chain'], ['certificates-upload-key', 'key']]) {
      const area = byTestId(testId) as HTMLTextAreaElement
      area.value = value
      area.dispatchEvent(new Event('input'))
    }
    await flushPromises()
    ;(byTestId('certificates-upload-confirm') as HTMLButtonElement).click()
    await flushPromises()
    expect(uploadCertificate).toHaveBeenCalledWith({
      endpoint: 'edge-control-plane',
      certificate_chain_pem: 'chain',
      private_key_pem: 'key',
      password: null,
    })
    expect(byTestId('certificates-upload-error')?.textContent).toContain(REFUSAL)
    wrapper.unmount()
  })

  it('warns that taking over stops following the installer files', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        public_certificates: [
          surface('edge-control-plane', {
            certificate_source: 'provisioned',
            provisioned_available: true,
            provisioned_files_read_at: '2026-10-01T10:00:00Z',
          }),
          surface('edge-inference-api'),
        ],
      }),
    )
    vi.mocked(setCertificateSource).mockResolvedValue({
      public_certificate: surface('edge-control-plane'),
      message: '___probe___ done',
    })
    const wrapper = await mountCard()
    expect(byTestId('certificates-source-text-edge-control-plane')?.textContent).toContain('Managed by the installer')
    const source = byTestId('certificates-source-edge-control-plane-select') as HTMLSelectElement
    source.value = 'issued'
    source.dispatchEvent(new Event('change'))
    await flushPromises()
    // Until the change is confirmed, the dropdown shows the source in use.
    expect(source.value).toBe('provisioned')
    expect(byTestId('certificates-source-takeover')?.textContent).toContain('will be ignored until you switch back')
    ;(byTestId('certificates-source-confirm') as HTMLButtonElement).click()
    await flushPromises()
    expect(setCertificateSource).toHaveBeenCalledWith({
      endpoint: 'edge-control-plane',
      certificate_source: 'issued',
      password: null,
    })
    wrapper.unmount()
  })

  it('draws every action for an operator, disabled with the reason', async () => {
    authState.permissions = []
    const wrapper = await mountCard()
    expect((byTestId('certificates-rotate') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('certificates-rotate-why')?.getAttribute('aria-label')).toBe(
      'Changing certificates needs the permission certificates:write (the Administrator role).',
    )
    expect((byTestId('certificates-upload-edge-inference-api') as HTMLButtonElement).disabled).toBe(true)
    wrapper.unmount()
  })

  it('draws the additional names with an absence marker and edits them in a dialog', async () => {
    vi.mocked(setAdditionalCertificateNames).mockRejectedValue({
      isAxiosError: true,
      response: { status: 422, data: { detail: REFUSAL } },
    })
    const wrapper = await mountCard()
    expect(byTestId('certificates-additional-names-list')?.textContent).toBe('N/A')
    ;(byTestId('certificates-edit-names') as HTMLButtonElement).click()
    await flushPromises()
    const area = byTestId('certificates-names-input') as HTMLTextAreaElement
    area.value = 'cp.example.test\n192.0.2.80'
    area.dispatchEvent(new Event('input'))
    await flushPromises()
    ;(byTestId('certificates-names-confirm') as HTMLButtonElement).click()
    await flushPromises()
    expect(setAdditionalCertificateNames).toHaveBeenCalledWith(['cp.example.test', '192.0.2.80'])
    // The refusal is the control plane's own sentence, in the dialog.
    expect(byTestId('certificates-names-error')?.textContent).toContain(REFUSAL)
    wrapper.unmount()
  })

  it('lists the stored additional names compactly', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({ additional_certificate_names: ['cp.example.test', '192.0.2.80'] }),
    )
    const wrapper = await mountCard()
    expect(byTestId('certificates-additional-names-list')?.textContent).toBe('cp.example.test, 192.0.2.80')
    wrapper.unmount()
  })

  it('shows the control plane\'s words for a certificate\'s state', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        issued_certificates: [
          issuedCertificate({ state_detail: '___probe___ valid, renewed automatically' }),
        ],
      }),
    )
    const wrapper = await mountCard()
    expect(byTestId('certificates-issued-state')?.textContent?.trim()).toBe('___probe___ valid, renewed automatically')
    wrapper.unmount()
  })

  it('draws Edit names for an operator, disabled with the reason', async () => {
    authState.permissions = []
    const wrapper = await mountCard()
    expect((byTestId('certificates-edit-names') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('certificates-edit-names-why')?.getAttribute('aria-label')).toBe(
      'Changing certificates needs the permission certificates:write (the Administrator role).',
    )
    wrapper.unmount()
  })

  it('draws History for everyone and opens every certificate, revoked ones too, from the API', async () => {
    authState.permissions = []
    const current = viewFixture({ issued_certificates: [issuedCertificate()] })
    const history = viewFixture({
      issued_certificates: [
        issuedCertificate(),
        issuedCertificate({
          issued_certificate_id: '00000000-0000-4000-8000-000000000002',
          serial_number: '___probe___-serial',
          revoked_at: '2026-02-01T00:00:00Z',
          state: 'revoked',
          state_detail: '___probe___ revoked',
        }),
      ],
    })
    vi.mocked(getCertificates).mockImplementation(async (includeRevoked = false) => (includeRevoked ? history : current))
    const wrapper = await mountCard()
    expect(document.body.querySelectorAll('[data-testid="certificates-issued-row"]').length).toBe(1)
    const open = byTestId('certificates-history-open') as HTMLButtonElement
    expect(open.disabled).toBe(false)
    open.click()
    await flushPromises()
    expect(getCertificates).toHaveBeenCalledWith(true)
    const rows = document.body.querySelectorAll('[data-testid="certificates-history-row"]')
    expect(rows.length).toBe(2)
    const states = [...document.body.querySelectorAll('[data-testid="certificates-history-state"]')].map((cell) => cell.textContent?.trim())
    expect(states).toEqual(['valid, renewed automatically', '___probe___ revoked'])
    const revokedAt = [...document.body.querySelectorAll('[data-testid="certificates-history-revoked-at"]')].map((cell) => cell.textContent?.trim())
    expect(revokedAt[0]).toBe('N/A')
    expect(revokedAt[1]).not.toBe('N/A')
    expect(document.body.textContent).toContain('___probe___-serial')
    // The card itself still lists only the certificates presented now.
    expect(document.body.querySelectorAll('[data-testid="certificates-issued-row"]').length).toBe(1)
    wrapper.unmount()
  })

  it('shows why the history could not be read', async () => {
    const wrapper = await mountCard()
    vi.mocked(getCertificates).mockRejectedValue(new Error('___probe___ history unreachable'))
    ;(byTestId('certificates-history-open') as HTMLButtonElement).click()
    await flushPromises()
    expect(byTestId('certificates-history-error')?.textContent).toContain('___probe___ history unreachable')
    expect(byTestId('certificates-history-empty')?.textContent?.trim()).toBe('N/A')
    wrapper.unmount()
  })

  it('shows a spinner, never a value, until the control plane answered', async () => {
    let answer: (value: CertificatesView) => void = () => {}
    vi.mocked(getCertificates).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mount(CertificatesCard, {
      attachTo: document.body,
      global: { stubs: { RouterLink: { props: ['to'], template: '<a :href="to"><slot /></a>' } } },
    })
    await flushPromises()
    for (const port of ['inference_port', 'control_plane_port']) {
      expect(byTestId(`certificates-minimum-tls-${port}-loading`)).not.toBeNull()
      expect(byTestId(`certificates-minimum-tls-${port}-select`)).toBeNull()
    }
    answer(viewFixture())
    await flushPromises()
    for (const port of ['inference_port', 'control_plane_port']) {
      expect(byTestId(`certificates-minimum-tls-${port}-loading`)).toBeNull()
      expect((byTestId(`certificates-minimum-tls-${port}-select`) as HTMLSelectElement).value).toBe('1.2')
    }
    wrapper.unmount()
  })

  it('sets one port\'s minimum TLS version and shows the control plane\'s message', async () => {
    vi.mocked(setMinimumTlsVersion).mockResolvedValue({
      minimum_tls_versions: [minimumTls('inference_port'), minimumTls('control_plane_port', { minimum_tls_version: '1.3', source: 'stored' })],
      message: '___probe___ TLS 1.3 only on the control plane port',
    })
    const wrapper = await mountCard()
    chooseTls('control_plane_port', '1.3')
    await flushPromises()
    expect(setMinimumTlsVersion).toHaveBeenCalledWith('control_plane_port', '1.3')
    const { toast } = await import('vue-sonner')
    expect(toast.success).toHaveBeenCalledWith('___probe___ TLS 1.3 only on the control plane port')
    wrapper.unmount()
  })

  it('keeps the control plane\'s refusal next to the setting', async () => {
    vi.mocked(setMinimumTlsVersion).mockRejectedValue({
      isAxiosError: true,
      response: { status: 409, data: { detail: REFUSAL } },
    })
    const wrapper = await mountCard()
    chooseTls('inference_port', '1.3')
    await flushPromises()
    expect(byTestId('certificates-minimum-tls-error')?.textContent).toContain(REFUSAL)
    wrapper.unmount()
  })

  it('draws a deployment-managed port read-only with the variable to change', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        minimum_tls_versions: [
          minimumTls('inference_port', { minimum_tls_version: '1.3', source: 'deployment' }),
          minimumTls('control_plane_port'),
        ],
      }),
    )
    const wrapper = await mountCard()
    const inference = byTestId('certificates-minimum-tls-inference_port-select') as HTMLSelectElement
    expect(inference.disabled).toBe(true)
    expect(inference.value).toBe('1.3')
    expect(byTestId('certificates-minimum-tls-inference_port-why')?.getAttribute('aria-label')).toContain(
      'MINIMUM_TLS_VERSION_INFERENCE_PORT=1.3',
    )
    // The other port stays the page's.
    expect((byTestId('certificates-minimum-tls-control_plane_port-select') as HTMLSelectElement).disabled).toBe(false)
    wrapper.unmount()
  })

  it('draws the minimum TLS version for an operator, disabled with the reason', async () => {
    authState.permissions = []
    const wrapper = await mountCard()
    expect((byTestId('certificates-minimum-tls-inference_port-select') as HTMLSelectElement).disabled).toBe(true)
    expect(byTestId('certificates-minimum-tls-inference_port-why')?.getAttribute('aria-label')).toBe(
      'Changing certificates needs the permission certificates:write (the Administrator role).',
    )
    wrapper.unmount()
  })

  it('shows each trusted certificate authority with its state in the control plane\'s words', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        trusted_certificate_authorities: trustedCertificateAuthorities({
          certificate_authorities: [
            trustedAuthority({ file_name: '___probe___-proxy.pem', subject: 'CN=___probe___ Proxy CA', state: 'loaded' }),
            trustedAuthority({ file_name: '___probe___-idp.pem', subject: 'CN=___probe___ Sign-in CA', state: 'added_since_start' }),
            trustedAuthority({ file_name: '___probe___-old.pem', subject: 'CN=___probe___ Retired CA', state: 'removed_since_start' }),
          ],
        }),
      }),
    )
    const wrapper = await mountCard()
    const states = [...document.body.querySelectorAll('[data-testid="certificates-trusted-authority-state"]')].map(
      (cell) => cell.textContent?.trim(),
    )
    expect(states).toEqual(['Trusted', 'Added, restart to apply', 'Removed, restart to apply'])
    const files = [...document.body.querySelectorAll('[data-testid="certificates-trusted-authority-file"]')].map(
      (cell) => cell.textContent?.trim(),
    )
    expect(files).toEqual(['___probe___-proxy.pem', '___probe___-idp.pem', '___probe___-old.pem'])
    const subjects = [...document.body.querySelectorAll('[data-testid="certificates-trusted-authority-subject"]')].map(
      (cell) => cell.textContent?.trim(),
    )
    expect(subjects).toEqual(['CN=___probe___ Proxy CA', 'CN=___probe___ Sign-in CA', 'CN=___probe___ Retired CA'])
    wrapper.unmount()
  })

  it('shows each certificate\'s place in a file that holds several', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        trusted_certificate_authorities: trustedCertificateAuthorities({
          certificate_authorities: [
            trustedAuthority({ file_name: '___probe___-bundle.pem', subject: 'CN=___probe___ First', position_in_file: 1 }),
            trustedAuthority({
              file_name: '___probe___-bundle.pem',
              subject: 'CN=___probe___ Second',
              position_in_file: 2,
              state: 'added_since_start',
            }),
            trustedAuthority({ file_name: '___probe___-single.pem', subject: 'CN=___probe___ Single' }),
          ],
        }),
      }),
    )
    const wrapper = await mountCard()
    const files = [...document.body.querySelectorAll('[data-testid="certificates-trusted-authority-file"]')].map(
      (cell) => cell.textContent?.trim(),
    )
    expect(files).toEqual(['___probe___-bundle.pem (1)', '___probe___-bundle.pem (2)', '___probe___-single.pem'])
    wrapper.unmount()
  })

  it('marks an expired certificate in words, not only by color', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        trusted_certificate_authorities: trustedCertificateAuthorities({
          certificate_authorities: [
            trustedAuthority({
              file_name: '___probe___-expired.pem',
              subject: 'CN=___probe___ Expired CA',
              expired: true,
              not_valid_after: '2026-01-01T00:00:00Z',
            }),
            trustedAuthority({ file_name: '___probe___-valid.pem', subject: 'CN=___probe___ Valid CA' }),
          ],
        }),
      }),
    )
    const wrapper = await mountCard()
    const expiries = [...document.body.querySelectorAll('[data-testid="certificates-trusted-authority-expiry"]')].map(
      (cell) => cell.textContent?.trim(),
    )
    expect(expiries[0]).toContain('Expired')
    expect(expiries[1]).not.toContain('Expired')
    wrapper.unmount()
  })

  it('marks a certificate that is not a certificate authority', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        trusted_certificate_authorities: trustedCertificateAuthorities({
          certificate_authorities: [
            trustedAuthority({ file_name: '___probe___-leaf.pem', subject: 'CN=___probe___ Leaf', is_certificate_authority: false }),
          ],
        }),
      }),
    )
    const wrapper = await mountCard()
    expect(byTestId('certificates-trusted-authority-not-ca')?.textContent?.trim()).toBe('not a certificate authority')
    expect(byTestId('certificates-trusted-authority-not-ca')?.getAttribute('title')).toContain('leaf certificate')
    wrapper.unmount()
  })

  it('shows the restart line only when the control plane asks for a restart', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        trusted_certificate_authorities: trustedCertificateAuthorities({
          certificate_authorities: [trustedAuthority({ state: 'added_since_start' })],
          restart_required: true,
        }),
      }),
    )
    const wrapper = await mountCard()
    expect(byTestId('certificates-trusted-authorities-restart')?.textContent?.replace(/\s+/g, ' ').trim()).toBe(
      "The folder changed since this control plane started. Run sudo onprem-ai-ctl restart on the control plane's machine to apply it.",
    )
    wrapper.unmount()
    vi.mocked(getCertificates).mockResolvedValue(viewFixture())
    const quiet = await mountCard()
    expect(byTestId('certificates-trusted-authorities-restart')).toBeNull()
    quiet.unmount()
  })

  it('links an unusable file to its error report, and shows one without a report as N/A', async () => {
    const withReport = '11111111-2222-4333-8444-555555555555'
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        trusted_certificate_authorities: trustedCertificateAuthorities({
          unusable_files: [
            unusableTrustedFile({ error_report_id: withReport }),
            unusableTrustedFile({
              file_name: '___probe___-late.der',
              reason: '___probe___ /etc/onprem-ai/trusted-certificate-authorities/___probe___-late.der is ignored: only files ending in .pem or .crt are read.',
            }),
          ],
        }),
      }),
    )
    const wrapper = await mountCard()
    const rows = [...document.body.querySelectorAll('[data-testid="certificates-trusted-authority-unusable-row"]')]
    expect(rows.length).toBe(2)
    // The control plane's own words for why each file cannot be used.
    expect(rows[0].textContent).toContain('___probe___-ca.der')
    expect(rows[0].textContent).toContain('openssl x509 -inform der')
    // The report the start wrote: a link that opens it, and the complete id to copy.
    const link = rows[0].querySelector<HTMLElement>('[data-testid="short-uuid-link"]')!
    expect(link.getAttribute('href')).toBe(`/error-reports/${withReport}`)
    expect(link.getAttribute('title')).toContain(withReport)
    expect(link.getAttribute('title')).toContain('send it to support')
    expect(rows[0].querySelector('[data-testid="short-uuid-copy"]')?.getAttribute('aria-label')).toBe(`Copy ${withReport}`)
    // A problem that appeared after the start carries no report yet: N/A, with the reason.
    expect(rows[1].querySelector('[data-testid="short-uuid-link"]')).toBeNull()
    const withoutReport = rows[1].querySelector<HTMLElement>('[data-testid="certificates-trusted-authority-unusable-report"] span')!
    expect(withoutReport.textContent?.trim()).toBe('N/A')
    expect(withoutReport.getAttribute('title')).toContain('next start')
    wrapper.unmount()
  })

  it('shows the absence marker when the folder holds nothing', async () => {
    const wrapper = await mountCard()
    const empty = byTestId('certificates-trusted-authorities-empty')
    expect(empty?.textContent?.trim()).toBe('The folder holds no certificate authority.')
    expect(empty?.getAttribute('title')).toContain("system's certificate authorities")
    expect(document.body.querySelectorAll('[data-testid="certificates-trusted-authority-row"]').length).toBe(0)
    expect(document.body.querySelectorAll('[data-testid="certificates-trusted-authorities-unusable"]').length).toBe(0)
    wrapper.unmount()
  })

  it('shows that the folder is not mounted as a fact, never as an empty folder', async () => {
    vi.mocked(getCertificates).mockResolvedValue(
      viewFixture({
        trusted_certificate_authorities: trustedCertificateAuthorities({ folder_present: false }),
      }),
    )
    const wrapper = await mountCard()
    expect(byTestId('certificates-trusted-authorities-not-mounted')?.textContent?.trim()).toBe(
      'The folder is not mounted into the control plane.',
    )
    expect(byTestId('certificates-trusted-authorities-empty')?.textContent?.trim()).toBe('N/A')
    wrapper.unmount()
  })

  it('keeps the absence marker when the certificates could not be read', async () => {
    vi.mocked(getCertificates).mockRejectedValue(new Error('___probe___ unreachable'))
    const wrapper = await mountCard()
    expect(byTestId('certificates-trusted-authorities-absent')?.textContent?.trim()).toBe('N/A')
    wrapper.unmount()
  })

  it('shows a spinner, never a value or an absence marker, until the control plane answered', async () => {
    let answer: (value: CertificatesView) => void = () => {}
    vi.mocked(getCertificates).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mount(CertificatesCard, {
      attachTo: document.body,
      global: { stubs: { RouterLink: { props: ['to'], template: '<a :href="to"><slot /></a>' } } },
    })
    await flushPromises()
    expect(byTestId('certificates-trusted-authorities-loading')).not.toBeNull()
    expect(byTestId('certificates-trusted-authorities-empty')).toBeNull()
    expect(byTestId('certificates-trusted-authority-row')).toBeNull()
    answer(viewFixture())
    await flushPromises()
    expect(byTestId('certificates-trusted-authorities-loading')).toBeNull()
    expect(byTestId('certificates-trusted-authorities-empty')?.textContent?.trim()).toBe(
      'The folder holds no certificate authority.',
    )
    wrapper.unmount()
  })

  it('opens the folder\'s explanation from the info icon', async () => {
    const wrapper = await mountCard()
    ;(byTestId('certificates-trusted-authorities-info') as HTMLButtonElement).click()
    await flushPromises()
    const dialog = document.body.querySelector<HTMLElement>('[role="dialog"]')
    expect(dialog).not.toBeNull()
    expect(dialog?.textContent).toContain('/etc/onprem-ai/trusted-certificate-authorities/')
    expect(dialog?.textContent).toContain('Each machine has its own folder.')
    expect(dialog?.textContent).toContain('for its own outbound connections')
    expect(dialog?.textContent).toContain('The image downloads on this machine use the folder too.')
    expect(dialog?.textContent).toContain('An inference node machine reads its own folder')
    expect(dialog?.textContent).toContain("A browser trusts its own computer's store.")
    expect(dialog?.textContent).toContain('sudo onprem-ai-ctl restart')
    wrapper.unmount()
  })
})
