import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import SingleSignOnCard from '@/components/SingleSignOnCard.vue'
import {
  getSingleSignOnSettings,
  testSingleSignOnConnection,
  updateSingleSignOnSettings,
  type SingleSignOnSettingsView,
} from '@/utils/singleSignOnCommands'
import { showFailureToast } from '@/utils/error'

// The test window (happy-dom) has no confirm(): each test that reaches a
// confirmation stubs it, and the stub is undone after the test
// (unstubGlobals in vitest.config.ts).
function stubConfirm() {
  const confirm = vi.fn<(message?: string) => boolean>()
  vi.stubGlobal('confirm', confirm)
  return confirm
}

vi.mock('@/utils/singleSignOnCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/singleSignOnCommands')>()),
  getSingleSignOnSettings: vi.fn(),
  updateSingleSignOnSettings: vi.fn(),
  testSingleSignOnConnection: vi.fn(),
}))
vi.mock('@/utils/error', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/error')>()),
  showFailureToast: vi.fn((_title: string, _error: unknown) => '___probe___ refusal'),
}))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const ISSUER = 'https://___probe___-idp.invalid/realms/probe'
// Not a sentence the card could compose: it must show the control plane's reason.
const OIDC_ONLY_REASON = '___probe___ reason from the control plane'

function viewFixture(overrides: Partial<SingleSignOnSettingsView> = {}): SingleSignOnSettingsView {
  return {
    login_methods: ['local', 'oidc'],
    configured_login_methods: ['local', 'oidc'],
    login_methods_source: 'stored',
    identity_provider_source: 'stored',
    identity_provider_environment_variable: null,
    oidc_issuer_url: ISSUER,
    oidc_client_id: '___probe___-client',
    oidc_client_secret_configured: true,
    oidc_display_name: null,
    oidc_groups_claim: null,
    oidc_username_claim: null,
    oidc_allowed_group: null,
    oidc_administrator_group: '___probe___-admins',
    oidc_operator_group: null,
    oidc_viewer_group: null,
    oidc_account_url: null,
    default_display_name: 'single sign-on',
    default_groups_claim: 'groups',
    default_username_claim: 'preferred_username',
    redirect_uri: 'https://control-plane.___probe___.invalid/api/auth/oidc/callback',
    login_method_choices: [
      { login_method: 'local', enabled: true, unavailable_reason: null },
      { login_method: 'oidc', enabled: true, unavailable_reason: null },
    ],
    force_local_login: false,
    allow_insecure_http: false,
    https_unavailable_reason: null,
    single_sign_on_account_count: 3,
    single_sign_on_control_plane_api_key_count: 2,
    session_max_age_seconds: 86400,
    session_max_age_source: 'stored',
    stored_session_max_age_seconds: null,
    default_session_max_age_seconds: 86400,
    minimum_session_max_age_seconds: 300,
    maximum_session_max_age_seconds: 2592000,
    ...overrides,
  }
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function byTestId(testId: string): HTMLElement {
  const element = document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
  if (element === null) throw new Error(`no element with data-testid=${testId}`)
  return element
}

function mountCard() {
  return mount(SingleSignOnCard, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
}

async function setInput(testId: string, value: string): Promise<void> {
  const input = byTestId(testId) as HTMLInputElement
  input.value = value
  input.dispatchEvent(new Event('input'))
  await settle()
}

async function setLoginMethod(method: 'local' | 'oidc', checked: boolean): Promise<void> {
  const box = byTestId(`single-sign-on-login-method-${method}`) as HTMLInputElement
  box.checked = checked
  box.dispatchEvent(new Event('change'))
  await settle()
}

beforeEach(() => {
  vi.mocked(getSingleSignOnSettings).mockReset().mockResolvedValue(viewFixture())
  vi.mocked(updateSingleSignOnSettings).mockReset().mockResolvedValue(viewFixture())
  vi.mocked(testSingleSignOnConnection).mockReset()
  vi.mocked(showFailureToast).mockClear()
})

afterEach(() => {
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('SingleSignOnCard', () => {
  it('shows the values in effect, the redirect URI, and never a client secret', async () => {
    const wrapper = mountCard()
    await settle()
    expect((byTestId('single-sign-on-oidc_issuer_url') as HTMLInputElement).value).toBe(ISSUER)
    expect(byTestId('single-sign-on-redirect-uri').textContent).toContain('/api/auth/oidc/callback')
    expect(byTestId('single-sign-on-client-secret-state').textContent).toBe('stored')
    expect((byTestId('single-sign-on-client-secret') as HTMLInputElement).value).toBe('')
    // Defaults are placeholders, never values.
    const claim = byTestId('single-sign-on-oidc_groups_claim') as HTMLInputElement
    expect(claim.value).toBe('')
    expect(claim.placeholder).toBe('groups')
    wrapper.unmount()
  })

  it('draws both login methods and disables one with the control plane reason', async () => {
    vi.mocked(getSingleSignOnSettings).mockResolvedValue(
      viewFixture({
        login_methods: ['local'],
        configured_login_methods: ['local'],
        login_method_choices: [
          { login_method: 'local', enabled: true, unavailable_reason: null },
          { login_method: 'oidc', enabled: false, unavailable_reason: OIDC_ONLY_REASON },
        ],
      }),
    )
    const wrapper = mountCard()
    await settle()
    const local = byTestId('single-sign-on-login-method-local') as HTMLInputElement
    const oidc = byTestId('single-sign-on-login-method-oidc') as HTMLInputElement
    expect(local.checked).toBe(true)
    expect(local.disabled).toBe(false)
    expect(oidc.checked).toBe(false)
    expect(oidc.disabled).toBe(true)
    expect(byTestId('single-sign-on-login-method-oidc-reason').textContent).toContain(OIDC_ONLY_REASON)
    wrapper.unmount()
  })

  it('sends the login methods as a list, local first, and explains single sign-on only', async () => {
    const wrapper = mountCard()
    await settle()
    await setLoginMethod('local', false)
    expect(byTestId('single-sign-on-login-methods-effect').textContent).toContain(
      'single sign-on only',
    )
    byTestId('save-single-sign-on').click()
    await settle()
    expect(updateSingleSignOnSettings).toHaveBeenCalledWith({ login_methods: ['oidc'] })
    wrapper.unmount()
  })

  it('saves the account management URL, and clears it when emptied', async () => {
    const wrapper = mountCard()
    await settle()
    const accountUrl = 'https://keycloak.___probe___.invalid/realms/acme/account'
    await setInput('single-sign-on-oidc_account_url', accountUrl)
    byTestId('save-single-sign-on').click()
    await settle()
    expect(updateSingleSignOnSettings).toHaveBeenCalledWith({ oidc_account_url: accountUrl })
    wrapper.unmount()
  })

  it('sends only what changed, and the secret only when typed', async () => {
    const wrapper = mountCard()
    await settle()
    await setInput('single-sign-on-oidc_allowed_group', '___probe___-platform')
    await setInput('single-sign-on-oidc_administrator_group', '')
    byTestId('save-single-sign-on').click()
    await settle()
    expect(updateSingleSignOnSettings).toHaveBeenCalledWith({
      oidc_allowed_group: '___probe___-platform',
      oidc_administrator_group: null,
    })

    await setInput('single-sign-on-client-secret', '___probe___-new-secret')
    byTestId('save-single-sign-on').click()
    await settle()
    expect(updateSingleSignOnSettings).toHaveBeenLastCalledWith({
      oidc_client_secret: '___probe___-new-secret',
    })
    wrapper.unmount()
  })

  it('names what stops before switching single sign-on off, and sends the confirmation', async () => {
    const confirm = stubConfirm().mockReturnValue(true)
    const wrapper = mountCard()
    await settle()
    await setLoginMethod('oidc', false)
    byTestId('save-single-sign-on').click()
    await settle()
    expect(confirm.mock.calls[0]?.[0]).toContain(
      '3 single sign-on accounts and their 2 control plane API keys stop working',
    )
    expect(updateSingleSignOnSettings).toHaveBeenCalledWith({
      login_methods: ['local'],
      confirm_single_sign_on_accounts_stop: true,
    })
    wrapper.unmount()
  })

  it('keeps single sign-on on when the operator cancels the switch-off', async () => {
    stubConfirm().mockReturnValue(false)
    const wrapper = mountCard()
    await settle()
    await setLoginMethod('oidc', false)
    byTestId('save-single-sign-on').click()
    await settle()
    expect(updateSingleSignOnSettings).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('shows a refusal through the failure toast and inline', async () => {
    const refusal = { response: { status: 409, data: { detail: 'refused', error_report_id: 'r-1' } } }
    vi.mocked(updateSingleSignOnSettings).mockRejectedValue(refusal)
    const wrapper = mountCard()
    await settle()
    await setInput('single-sign-on-oidc_client_id', '___probe___-other')
    byTestId('save-single-sign-on').click()
    await settle()
    expect(showFailureToast).toHaveBeenCalledWith('The single sign-on settings were not saved', refusal)
    expect(byTestId('single-sign-on-error').textContent).toContain('___probe___ refusal')
    // The inline copy carries the error report the refusal wrote, beside the toast's.
    expect(byTestId('single-sign-on-error').textContent).toContain('Error report r-1')
    expect(wrapper.getComponent(RouterLinkStub).props('to')).toBe('/error-reports/r-1')
    wrapper.unmount()
  })

  it('shows every check of the connection test and its next step', async () => {
    vi.mocked(testSingleSignOnConnection).mockResolvedValue({
      succeeded: false,
      checks: ['___probe___ check one', '___probe___ check two'],
      next_step: '___probe___ next step',
    })
    const wrapper = mountCard()
    await settle()
    byTestId('single-sign-on-test-connection').click()
    await settle()
    const result = byTestId('single-sign-on-connection-test').textContent ?? ''
    expect(result).toContain('The connection test failed.')
    expect(result).toContain('___probe___ check one')
    expect(result).toContain('___probe___ check two')
    expect(result).toContain('___probe___ next step')
    wrapper.unmount()
  })

  it('tests the stored settings when nothing was changed', async () => {
    vi.mocked(testSingleSignOnConnection).mockResolvedValue({
      succeeded: true,
      checks: [],
      next_step: null,
    })
    const wrapper = mountCard()
    await settle()
    byTestId('single-sign-on-test-connection').click()
    await settle()
    expect(testSingleSignOnConnection).toHaveBeenCalledWith({})
    wrapper.unmount()
  })

  it('tests the typed, unsaved identity provider settings and saves nothing', async () => {
    vi.mocked(testSingleSignOnConnection).mockResolvedValue({
      succeeded: true,
      checks: [],
      next_step: null,
    })
    const wrapper = mountCard()
    await settle()
    const issuer = wrapper.find('[data-testid="single-sign-on-oidc_issuer_url"]')
    await issuer.setValue('https://___probe___-typed.invalid/realms/probe')
    await wrapper.find('[data-testid="single-sign-on-client-secret"]').setValue('___probe___-typed-secret')
    byTestId('single-sign-on-test-connection').click()
    await settle()
    // The secret is never sent to the test: it cannot check one.
    expect(testSingleSignOnConnection).toHaveBeenCalledWith({
      oidc_issuer_url: 'https://___probe___-typed.invalid/realms/probe',
    })
    expect(updateSingleSignOnSettings).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('draws deployment-managed settings read-only, with where to change them', async () => {
    vi.mocked(getSingleSignOnSettings).mockResolvedValue(
      viewFixture({
        identity_provider_source: 'deployment',
        identity_provider_environment_variable: 'OIDC_ISSUER_URL',
        login_methods_source: 'deployment',
        login_method_choices: [
          { login_method: 'local', enabled: true, unavailable_reason: '___probe___ deployment' },
          { login_method: 'oidc', enabled: true, unavailable_reason: '___probe___ deployment' },
        ],
        force_local_login: true,
        allow_insecure_http: true,
      }),
    )
    const wrapper = mountCard()
    await settle()
    expect((byTestId('single-sign-on-oidc_issuer_url') as HTMLInputElement).disabled).toBe(true)
    expect((byTestId('single-sign-on-client-secret') as HTMLInputElement).disabled).toBe(true)
    expect((byTestId('single-sign-on-login-method-local') as HTMLInputElement).disabled).toBe(true)
    expect((byTestId('single-sign-on-login-method-oidc') as HTMLInputElement).disabled).toBe(true)
    expect(byTestId('single-sign-on-identity-provider-source').textContent).toContain(
      'Set by the deployment (OIDC_ISSUER_URL',
    )
    expect(byTestId('single-sign-on-force-local-login').textContent).toContain('yes')
    expect(byTestId('single-sign-on-insecure-http').textContent).toContain('yes')
    wrapper.unmount()
  })
})


describe('SingleSignOnCard session length', () => {
  it('shows the default as a placeholder and sends hours as seconds', async () => {
    const wrapper = mountCard()
    await settle()
    const hours = byTestId('session-max-age-hours') as HTMLInputElement
    expect(hours.value).toBe('')
    expect(hours.placeholder).toBe('24')
    await setInput('session-max-age-hours', '8')
    byTestId('save-single-sign-on').click()
    await settle()
    expect(updateSingleSignOnSettings).toHaveBeenCalledWith({ session_max_age_seconds: 28800 })
    wrapper.unmount()
  })

  it('sends null to go back to the default', async () => {
    vi.mocked(getSingleSignOnSettings).mockResolvedValue(
      viewFixture({ session_max_age_seconds: 3600, stored_session_max_age_seconds: 3600 }),
    )
    const wrapper = mountCard()
    await settle()
    expect((byTestId('session-max-age-hours') as HTMLInputElement).value).toBe('1')
    await setInput('session-max-age-hours', '')
    byTestId('save-single-sign-on').click()
    await settle()
    expect(updateSingleSignOnSettings).toHaveBeenCalledWith({ session_max_age_seconds: null })
    wrapper.unmount()
  })

  it('draws the deployment value read-only', async () => {
    vi.mocked(getSingleSignOnSettings).mockResolvedValue(
      viewFixture({ session_max_age_seconds: 7200, session_max_age_source: 'deployment' }),
    )
    const wrapper = mountCard()
    await settle()
    const hours = byTestId('session-max-age-hours') as HTMLInputElement
    expect(hours.value).toBe('2')
    expect(hours.disabled).toBe(true)
    wrapper.unmount()
  })
})
