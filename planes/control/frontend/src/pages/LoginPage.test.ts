import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import { reactive } from 'vue'
import LoginPage from '@/pages/LoginPage.vue'
import type { AccountRecovery, SingleSignOnStatus } from '@/stores/auth'
import { buildLoginPathWithRedirect, takeKeptFragment } from '@/utils/authRedirect'

const route = reactive<{ query: Record<string, string> }>({ query: {} })
const replace = vi.fn()
const auth = reactive<{
  singleSignOn: SingleSignOnStatus | null
  accountRecovery: AccountRecovery | null
  ensureInitialized: () => Promise<void>
  login: ReturnType<typeof vi.fn>
}>({
  singleSignOn: null,
  accountRecovery: null,
  ensureInitialized: async () => undefined,
  login: vi.fn(),
})

vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => route,
  useRouter: () => ({ replace }),
}))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

const CANCELLED_MESSAGE = '___probe___ the control plane sentence for sso-cancelled'

function statusFixture(overrides: Partial<SingleSignOnStatus> = {}): SingleSignOnStatus {
  return {
    login_methods: ['local', 'oidc'],
    display_name: '___probe___ Keycloak',
    available: true,
    unavailable_reason: null,
    redirect_to_identity_provider: false,
    error_messages: { 'sso-cancelled': CANCELLED_MESSAGE },
    ...overrides,
  }
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountPage() {
  return mount(LoginPage, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
}

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
}

const RECOVERY: AccountRecovery = {
  status_command: '___probe___ recovery show-sign-in',
  sign_in_link_command: '___probe___ recovery sign-in-link --username NAME',
  create_administrator_command: '___probe___ recovery sign-in-link --create-administrator NAME',
}

beforeEach(() => {
  route.query = {}
  auth.singleSignOn = statusFixture()
  auth.accountRecovery = RECOVERY
})

afterEach(() => {
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('LoginPage single sign-on', () => {
  it('offers single sign-on by the provider name and starts it by navigation', async () => {
    const assign = vi.fn()
    vi.spyOn(globalThis, 'location', 'get').mockReturnValue({ assign } as unknown as Location)
    const wrapper = mountPage()
    await settle()
    const button = byTestId('single-sign-on-button') as HTMLButtonElement
    expect(button.textContent).toContain('Sign in with ___probe___ Keycloak')
    expect(button.disabled).toBe(false)
    button.click()
    expect(assign).toHaveBeenCalledWith('/api/auth/oidc/login')
    wrapper.unmount()
  })

  it('shows the password sign-in alone when single sign-on is switched off', async () => {
    auth.singleSignOn = statusFixture({
      login_methods: ['local'],
      available: false,
      unavailable_reason: '___probe___ not switched on',
    })
    const wrapper = mountPage()
    await settle()
    expect(byTestId('single-sign-on-button')).toBeNull()
    expect(byTestId('single-sign-on-unavailable')).toBeNull()
    expect(document.body.querySelector('form')).not.toBeNull()
    wrapper.unmount()
  })

  it('places single sign-on below the password sign-in', async () => {
    const wrapper = mountPage()
    await settle()
    const form = document.body.querySelector('form')!
    const button = byTestId('single-sign-on-button')!
    expect(form.compareDocumentPosition(button) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    wrapper.unmount()
  })

  it('keeps the button drawn and disabled with the reason when it is switched on but unusable', async () => {
    auth.singleSignOn = statusFixture({
      available: false,
      unavailable_reason: '___probe___ why not',
    })
    const wrapper = mountPage()
    await settle()
    expect((byTestId('single-sign-on-button') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('single-sign-on-unavailable')!.getAttribute('title')).toBe('___probe___ why not')
    wrapper.unmount()
  })

  it('shows the control plane sentence for an error code, never text from the URL', async () => {
    route.query = { sso_error: 'sso-cancelled', error_description: '<b>injected</b>' }
    const wrapper = mountPage()
    await settle()
    const shown = byTestId('single-sign-on-error')!.textContent ?? ''
    expect(shown).toContain(CANCELLED_MESSAGE)
    expect(shown).not.toContain('injected')
    wrapper.unmount()
  })

  it('carries the error report id and a link to it when one was written', async () => {
    route.query = { sso_error: 'sso-internal-error', error_report_id: '___probe___-report' }
    auth.singleSignOn = statusFixture({
      error_messages: { 'sso-internal-error': '___probe___ defect sentence' },
    })
    const wrapper = mountPage()
    await settle()
    expect(byTestId('single-sign-on-error')!.textContent).toContain('___probe___ defect sentence')
    const link = wrapper.findComponent(RouterLinkStub)
    expect(link.props('to')).toContain('___probe___-report')
    wrapper.unmount()
  })

  it('names an unknown code instead of hiding it', async () => {
    route.query = { sso_error: 'sso-___probe___' }
    const wrapper = mountPage()
    await settle()
    expect(byTestId('single-sign-on-error')!.textContent).toContain('sso-___probe___')
    wrapper.unmount()
  })
})


describe('LoginPage with single sign-on only', () => {
  function onlyStatus(overrides: Partial<SingleSignOnStatus> = {}): SingleSignOnStatus {
    return statusFixture({
      login_methods: ['oidc'],
      redirect_to_identity_provider: true,
      ...overrides,
    })
  }

  it('goes straight to the identity provider with the page to come back to', async () => {
    const assign = vi.fn()
    vi.spyOn(globalThis, 'location', 'get').mockReturnValue({ assign } as unknown as Location)
    route.query = { redirect: '/servers?node=a' }
    auth.singleSignOn = onlyStatus()
    const wrapper = mountPage()
    await settle()
    expect(assign).toHaveBeenCalledWith('/api/auth/oidc/login?return_to=%2Fservers%3Fnode%3Da')
    expect(byTestId('single-sign-on-redirecting')!.textContent).toContain('___probe___ Keycloak')
    // No password form, no username field.
    expect(document.body.querySelector('input[type="password"]')).toBeNull()
    wrapper.unmount()
  })

  it('hands single sign-on the page to come back to without the fragment of an AI agent\'s link', async () => {
    const assign = vi.fn()
    vi.spyOn(globalThis, 'location', 'get').mockReturnValue({ assign } as unknown as Location)
    // The login address as the guard builds it for the agent's link.
    const login = buildLoginPathWithRedirect(
      '/mcp-access/confirm#agent-key-half-digest=abc&ticket=t.1&name=agent-a',
    )
    route.query = { redirect: new URLSearchParams(login.split('?')[1]).get('redirect')! }
    auth.singleSignOn = onlyStatus()
    const wrapper = mountPage()
    await settle()
    expect(assign).toHaveBeenCalledWith('/api/auth/oidc/login?return_to=%2Fmcp-access%2Fconfirm')
    // The fragment waits in the browser for the page it belongs to.
    expect(takeKeptFragment('/mcp-access/confirm')).toBe(
      '#agent-key-half-digest=abc&ticket=t.1&name=agent-a',
    )
    wrapper.unmount()
  })

  it('shows the error and does not redirect again after a failed sign-in', async () => {
    const assign = vi.fn()
    vi.spyOn(globalThis, 'location', 'get').mockReturnValue({ assign } as unknown as Location)
    route.query = { sso_error: 'sso-cancelled' }
    auth.singleSignOn = onlyStatus()
    const wrapper = mountPage()
    await settle()
    expect(assign).not.toHaveBeenCalled()
    expect(byTestId('single-sign-on-error')!.textContent).toContain(CANCELLED_MESSAGE)
    expect(document.body.querySelector('input[type="password"]')).toBeNull()
    byTestId('single-sign-on-try-again')!.click()
    expect(assign).toHaveBeenCalledWith('/api/auth/oidc/login')
    wrapper.unmount()
  })

  it('says why when single sign-on cannot run, instead of a blank page', async () => {
    const assign = vi.fn()
    vi.spyOn(globalThis, 'location', 'get').mockReturnValue({ assign } as unknown as Location)
    auth.singleSignOn = onlyStatus({
      available: false,
      redirect_to_identity_provider: false,
      unavailable_reason: '___probe___ needs HTTPS',
    })
    const wrapper = mountPage()
    await settle()
    expect(assign).not.toHaveBeenCalled()
    expect(byTestId('single-sign-on-error')!.textContent).toContain('___probe___ needs HTTPS')
    wrapper.unmount()
  })
})

describe('LoginPage forgotten password', () => {
  it('opens the way back in from the login form, with the control plane\'s commands', async () => {
    const wrapper = mountPage()
    await settle()
    expect(byTestId('forgot-password-dialog')).toBeNull()

    byTestId('forgot-password')!.click()
    await settle()

    const dialog = byTestId('forgot-password-dialog')!
    // Both ways name a control that exists: Set password, and Change my password.
    expect(dialog.textContent).toContain('Set password')
    expect(dialog.textContent).toContain('Configuration → Access → Users')
    expect(dialog.textContent).toContain('Change my password')
    expect(byTestId('recovery-sign-in-link-command')!.textContent).toBe(RECOVERY.sign_in_link_command)
    expect(byTestId('recovery-status-command')!.textContent).toBe(RECOVERY.status_command)
    expect(byTestId('recovery-create-administrator-command')!.textContent)
      .toBe(RECOVERY.create_administrator_command)
    wrapper.unmount()
  })

  it('says so when the control plane did not answer with the commands', async () => {
    auth.accountRecovery = null
    const wrapper = mountPage()
    await settle()
    byTestId('forgot-password')!.click()
    await settle()
    expect(byTestId('recovery-commands-unavailable')!.textContent).toContain('Reload this page')
    wrapper.unmount()
  })
})
