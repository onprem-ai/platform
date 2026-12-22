import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub } from '@vue/test-utils'
import { reactive } from 'vue'
import AgentAccessConfirmPage from '@/pages/AgentAccessConfirmPage.vue'
import { RouteNames } from '@/router/route-names'
import { buildLoginPathWithRedirect } from '@/utils/authRedirect'
import { openInfoHint } from '@/testing/infoHint'
import { copyToClipboard } from '@/utils/clipboard'
import {
  createControlPlaneApiKey,
  listControlPlaneApiKeys,
  type ControlPlaneApiKeyList,
  type CreatedControlPlaneApiKey,
} from '@/utils/controlPlaneApiKeyCommands'
import { createDeferred } from '@/utils/deferred'

// The agent access confirm page: the signed-in person allows their own AI agent
// access. The page reads the link's three values from the address's fragment, reads
// the key list for the facts it shows, and sends one create command. Everything it
// shows about addresses, lifetimes, permissions and refusals is the control plane's.

const auth = reactive({ user: { username: '___probe___-admin' } })
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

// The address the page is opened at: only its fragment matters here.
const navigation = vi.hoisted(() => ({ hash: '', replace: vi.fn() }))
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => ({
    path: '/mcp-access/confirm',
    fullPath: `/mcp-access/confirm${navigation.hash}`,
    query: {},
    hash: navigation.hash,
  }),
  useRouter: () => ({ replace: navigation.replace }),
}))
vi.mock('@/utils/controlPlaneApiKeyCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/controlPlaneApiKeyCommands')>()),
  listControlPlaneApiKeys: vi.fn(),
  createControlPlaneApiKey: vi.fn(),
}))
vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn() }))

const AGENT_KEY_HALF_DIGEST = 'a'.repeat(64)
const TICKET = 'eyJ1c2VyX2lkIjoiX19fcHJvYmVfX18ifQ.aGVsbG8.___probe___-signature'
const NAME = 'agent-___probe___-laptop'
const LINK_HASH = `#agent-key-half-digest=${AGENT_KEY_HALF_DIGEST}&ticket=${TICKET}&name=${NAME}`
const REQUEST_SOURCE_ADDRESS = '203.0.113.7'
const NAME_RULE = '___probe___ name rule from the control plane.'
/** The second half as the control plane answers it, and as the page shows and copies it. */
const CODE = 'H7M6AOMI'
const GROUPED_CODE = 'H7M6-AOMI'
const EXPIRES_AT = '2026-12-22T18:00:00Z'

/** The key list's answer, as the control plane sends it. */
function listed(overrides: Partial<ControlPlaneApiKeyList> = {}): ControlPlaneApiKeyList {
  return {
    control_plane_api_keys: [],
    mcp_endpoint_url: 'https://control-plane.example:3443/mcp',
    mcp_flat_endpoint_url: 'https://control-plane.example:3443/mcp/flat',
    name_rule: NAME_RULE,
    lifetime_day_choices: [7, 30, 90, 365, null],
    default_lifetime_days: 30,
    permission_scope_choices: ['alerts:read', 'metrics:read', 'models:write'],
    privileged_scope_choices: [
      { permission: 'users:write', description: 'Deactivate and reactivate accounts, and change their roles' },
    ],
    read_only_scope_choices: ['alerts:read', 'metrics:read'],
    request_source_address: REQUEST_SOURCE_ADDRESS,
    agent_access_lifetime_hour_choices: [1, 8, 24, 72, 168],
    agent_access_default_lifetime_hours: 8,
    agent_access_lifetime_hours_without_address_limit: 24,
    ...overrides,
  }
}

/** The created answer of a two-part key: the second half, and no whole key. */
function allowedAnswer(overrides: Partial<CreatedControlPlaneApiKey> = {}): CreatedControlPlaneApiKey {
  return {
    control_plane_api_key_id: 'control-plane-api-key-9',
    name: NAME,
    key_prefix: null,
    username: '___probe___-admin',
    secret_stored: false,
    secret_unavailable_reason: '___probe___ no stored copy',
    revoke_unavailable_reason: null,
    created_at: '2026-12-22T10:00:00Z',
    last_used_at: null,
    revoked_at: null,
    expires_at: EXPIRES_AT,
    expired: false,
    scopes: ['all-of-account'],
    allowed_source_ranges: [`${REQUEST_SOURCE_ADDRESS}/32`],
    key: null,
    key_second_half: CODE,
    ...overrides,
  }
}

/** A refusal as the control plane answers it. */
function refusal(
  status: number,
  detail: string,
  errorReportId?: string,
  headers: Record<string, string> = {},
) {
  return Object.assign(new Error(`Request failed with status code ${status}`), {
    isAxiosError: true,
    response: {
      status,
      data: errorReportId === undefined ? { detail } : { detail, error_report_id: errorReportId },
      headers,
    },
  })
}

/** The refusal that asks for the account's password, as the control plane answers
 * it: the sentence, and the header that names the confirmation (lower case, as the
 * HTTP client keeps header names). */
function passwordAsked(detail: string) {
  return refusal(403, detail, undefined, { 'x-onprem-ai-confirm-identity': 'password' })
}

const PASSWORD_NEEDED =
  'Allowing an AI agent access from any network address needs your password to confirm it. Enter it and try again.'
const PASSWORD_NOT_CORRECT =
  'The password is not correct, so nothing was changed. Enter your own password and try again.'

function mountPage() {
  return mount(AgentAccessConfirmPage, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
}

function byTestId<ElementType extends HTMLElement = HTMLElement>(testId: string): ElementType | null {
  return document.body.querySelector<ElementType>(`[data-testid="${testId}"]`)
}

function typeInto(testId: string, text: string): void {
  const field = byTestId<HTMLInputElement | HTMLTextAreaElement>(testId)!
  field.value = text
  field.dispatchEvent(new Event('input'))
}

/** Open the explanation of an info icon: it is named by what it explains, and its
 * sentences, which the page itself does not draw, appear on a click. */
async function expectExplanation(testId: string, name: string, sentences: string[]): Promise<void> {
  const icon = byTestId<HTMLButtonElement>(testId)!
  expect(icon.tagName).toBe('BUTTON')
  expect(icon.getAttribute('aria-label')).toBe(name)
  const page = (byTestId('agent-access-form') ?? byTestId('agent-access-allowed'))!
  for (const sentence of sentences) expect(page.textContent).not.toContain(sentence)
  await openInfoHint(icon, sentences)
}

async function allow(): Promise<void> {
  byTestId('agent-access-allow')!.click()
  await flushPromises()
}

/** The create request of a link confirmed with nothing changed on the page. */
function defaultRequest(overrides: Record<string, unknown> = {}) {
  return {
    agent_key_half_digest: AGENT_KEY_HALF_DIGEST,
    agent_access_ticket: TICKET,
    name: NAME,
    // "Same scope as you", the page's default: the account's scope and every
    // privileged permission the key list answered for it.
    scopes: ['all-of-account', 'users:write'],
    lifetime_hours: 8,
    allowed_source_ranges: [REQUEST_SOURCE_ADDRESS],
    password: null,
    ...overrides,
  }
}

beforeEach(() => {
  sessionStorage.clear()
  navigation.replace.mockReset()
  navigation.hash = LINK_HASH
  auth.user = { username: '___probe___-admin' }
  vi.mocked(listControlPlaneApiKeys).mockReset().mockResolvedValue(listed())
  vi.mocked(createControlPlaneApiKey).mockReset().mockResolvedValue(allowedAnswer())
  vi.mocked(copyToClipboard).mockReset().mockResolvedValue(undefined)
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('what the agent access confirm page shows', () => {
  it('shows its title, and gives the warning weight without relying on color', async () => {
    const wrapper = mountPage()
    await flushPromises()

    expect(document.body.querySelector('h1')!.textContent).toBe('Grant Access to AI Agent')
    // Nothing between the title and the warning.
    expect(byTestId('agent-access-account')).toBeNull()
    const warning = byTestId('agent-access-own-agent-warning')!
    expect(warning.textContent!.trim()).toBe('Only continue if your own AI agent sent you this link.')
    // An icon, a heavy border and bold text: the weight survives a grey-scale screen.
    expect(warning.querySelector('svg')).not.toBeNull()
    expect(warning.className).toContain('font-semibold')
    expect(warning.className).toContain('border-2')
    wrapper.unmount()
  })

  it('reads the name from the link, and only reads the list when opened', async () => {
    const wrapper = mountPage()
    await flushPromises()

    expect(listControlPlaneApiKeys).toHaveBeenCalledTimes(1)
    expect(listControlPlaneApiKeys).toHaveBeenCalledWith(false)
    // Opening the page changes nothing.
    expect(createControlPlaneApiKey).not.toHaveBeenCalled()
    const name = byTestId<HTMLInputElement>('agent-access-name')!
    expect(name.value).toBe(NAME)
    expect(name.disabled).toBe(false)
    await expectExplanation('agent-access-name-info', 'About Access name', [
      NAME_RULE,
      'The access is listed under this name.',
    ])
    expect(name.getAttribute('aria-describedby')).toBeNull()
    wrapper.unmount()
  })

  it('prefills the address, the default lifetime and the choices the control plane answered', async () => {
    const wrapper = mountPage()
    await flushPromises()

    const worksFrom = byTestId<HTMLTextAreaElement>('control-plane-api-key-allowed-source-ranges')!
    expect(worksFrom.value).toBe(REQUEST_SOURCE_ADDRESS)
    // One line under the field, its verdict; the rest is behind the info icon, with
    // the longest time without a limit as the control plane answered it.
    expect(byTestId('control-plane-api-key-allowed-source-ranges-meaning')!.textContent).toBe(
      'Limited: works only from the addresses above.',
    )
    await expectExplanation('control-plane-api-key-allowed-source-ranges-info', 'About Allowed IPs', [
      'Network addresses or ranges, one per line or separated by commas.',
      'A request from any other address is refused.',
      'Without a limit, the access can last at most 1 day.',
    ])
    await expectExplanation('agent-access-lifetime-info', 'About Expires in', [
      'The access ends by itself after this time. You can revoke it earlier under Settings → MCP access.',
    ])
    await expectExplanation('control-plane-api-key-scope-choices-info', 'About Permission scope', [
      'Read only: every permission that only reads, nothing privileged.',
      'A key never does more than your roles allow.',
    ])

    const lifetime = byTestId<HTMLSelectElement>('agent-access-lifetime')!
    expect([...lifetime.options].map((option) => option.textContent)).toEqual([
      '1 hour',
      '8 hours',
      '1 day',
      '3 days',
      '7 days',
    ])
    expect(lifetime.selectedOptions[0]?.textContent).toBe('8 hours')

    // "Permission scope": the account's own scope is the default on this page; the
    // lists are the account's, one step away.
    expect(byTestId<HTMLInputElement>('control-plane-api-key-scope-same-as-user')!.checked).toBe(true)
    expect(byTestId<HTMLInputElement>('control-plane-api-key-scope-all')!.checked).toBe(false)
    expect(byTestId('control-plane-api-key-scope-permissions-toggle')!.getAttribute('aria-expanded')).toBe('false')
    expect(byTestId('control-plane-api-key-scope-summary')!.textContent!.replace(/\s+/g, ' ').trim()).toBe(
      '3 of 3 permissions, 1 of 1 privileged',
    )
    expect(byTestId('control-plane-api-key-scope-alerts:read')).not.toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scope-users:write')).not.toBeNull()
    wrapper.unmount()
  })

  it('names every field for a screen reader', async () => {
    const wrapper = mountPage()
    await flushPromises()

    const labelOf = (testId: string) =>
      document.body.querySelector(`label[for="${byTestId(testId)!.id}"]`)?.textContent?.trim()
    expect(labelOf('agent-access-name')).toBe('Access name:')
    expect(labelOf('control-plane-api-key-allowed-source-ranges')).toBe('Allowed IPs:')
    expect(labelOf('agent-access-lifetime')).toBe('Expires in:')
    expect(byTestId('control-plane-api-key-scope-choices')!.querySelector('legend')!.textContent!.trim()).toBe('Permission scope:')
    expect(byTestId('agent-access-allow')!.textContent!.trim()).toBe('Allow access')
    expect(byTestId('agent-access-allow')!.getAttribute('type')).toBe('submit')
    wrapper.unmount()
  })

  it('shows spinners, and no default value, until the list has answered', async () => {
    const answer = createDeferred<ControlPlaneApiKeyList>()
    vi.mocked(listControlPlaneApiKeys).mockReturnValue(answer.promise)
    const wrapper = mountPage()
    await flushPromises()

    for (const region of [
      'agent-access-works-from-loading',
      'agent-access-lifetime-loading',
      'control-plane-api-key-scopes-loading',
      'control-plane-api-key-privileged-scopes-loading',
    ]) {
      expect(byTestId(region)!.querySelector('svg'), region).not.toBeNull()
      expect(byTestId(region)!.textContent!.trim(), region).toBe('')
    }
    // The default choice is drawn selected before the lists arrive, and nothing can
    // be sent before they do.
    expect(byTestId<HTMLInputElement>('control-plane-api-key-scope-same-as-user')!.checked).toBe(true)
    byTestId('agent-access-allow')!.click()
    await flushPromises()
    expect(createControlPlaneApiKey).not.toHaveBeenCalled()
    // The info icons are drawn from the start.
    expect(byTestId('agent-access-name-info')).not.toBeNull()
    expect(byTestId('agent-access-lifetime-info')).not.toBeNull()
    // No field that would state a value the control plane has not given: an empty
    // "Allowed IPs" would say "any address", an empty list "no permission".
    expect(byTestId('control-plane-api-key-allowed-source-ranges')).toBeNull()
    expect(byTestId('agent-access-lifetime')).toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scopes-none')).toBeNull()
    expect(document.body.textContent).not.toContain('N/A')
    const allowButton = byTestId<HTMLButtonElement>('agent-access-allow')!
    expect(allowButton.disabled).toBe(true)
    expect(allowButton.querySelector('svg')).not.toBeNull()

    answer.resolve(listed())
    await flushPromises()
    expect(byTestId('agent-access-works-from-loading')).toBeNull()
    expect(byTestId<HTMLTextAreaElement>('control-plane-api-key-allowed-source-ranges')!.value).toBe(
      REQUEST_SOURCE_ADDRESS,
    )
    expect(byTestId<HTMLButtonElement>('agent-access-allow')!.disabled).toBe(false)
    wrapper.unmount()
  })

  it('shows why the list could not be read, and keeps the form drawn but disabled', async () => {
    vi.mocked(listControlPlaneApiKeys).mockRejectedValue(
      refusal(403, '___probe___ the account may not manage control plane API keys'),
    )
    const wrapper = mountPage()
    await flushPromises()

    const loadError = byTestId('agent-access-load-error')!
    expect(loadError.getAttribute('role')).toBe('alert')
    expect(loadError.textContent).toContain('___probe___ the account may not manage control plane API keys')
    expect(byTestId('agent-access-works-from-loading')).toBeNull()
    expect(byTestId('agent-access-works-from')!.textContent).toContain('N/A')
    expect(byTestId<HTMLButtonElement>('agent-access-allow')!.disabled).toBe(true)
    expect(byTestId('agent-access-allow-unavailable')!.getAttribute('aria-label')).toContain(
      'did not answer',
    )
    wrapper.unmount()
  })
})

describe('a link without its three values', () => {
  for (const [what, hash] of [
    ['opened by hand, with no fragment', ''],
    ['cut after the digest', `#agent-key-half-digest=${AGENT_KEY_HALF_DIGEST}`],
    ['without a ticket', `#agent-key-half-digest=${AGENT_KEY_HALF_DIGEST}&name=${NAME}`],
    ['without a name', `#agent-key-half-digest=${AGENT_KEY_HALF_DIGEST}&ticket=${TICKET}`],
    ['with an empty digest', `#agent-key-half-digest=&ticket=${TICKET}&name=${NAME}`],
  ] as const) {
    it(`${what}: says the link is incomplete and draws the form disabled with the reason`, async () => {
      navigation.hash = hash
      const wrapper = mountPage()
      await flushPromises()

      const incomplete = byTestId('agent-access-link-incomplete')!
      expect(incomplete.getAttribute('role')).toBe('alert')
      expect(incomplete.textContent).toContain('This link is incomplete')
      expect(incomplete.textContent).toContain('Copy the instructions again')
      expect(wrapper.findComponent(RouterLinkStub).props('to')).toEqual({ name: RouteNames.McpAccess })

      // Always drawn, never hidden: every control is there, disabled.
      expect(byTestId<HTMLInputElement>('agent-access-name')!.disabled).toBe(true)
      expect(byTestId<HTMLTextAreaElement>('control-plane-api-key-allowed-source-ranges')!.disabled).toBe(true)
      expect(byTestId<HTMLSelectElement>('agent-access-lifetime')!.disabled).toBe(true)
      expect(byTestId<HTMLInputElement>('control-plane-api-key-scope-all')!.disabled).toBe(true)
      const allowButton = byTestId<HTMLButtonElement>('agent-access-allow')!
      expect(allowButton.disabled).toBe(true)
      expect(byTestId('agent-access-allow-unavailable')!.getAttribute('aria-label')).toContain(
        'This link is incomplete',
      )
      allowButton.click()
      await flushPromises()
      expect(createControlPlaneApiKey).not.toHaveBeenCalled()
      wrapper.unmount()
    })
  }

  it('draws no such notice for a complete link', async () => {
    const wrapper = mountPage()
    await flushPromises()
    expect(byTestId('agent-access-link-incomplete')).toBeNull()
    expect(byTestId('agent-access-allow-unavailable')).toBeNull()
    wrapper.unmount()
  })
})

describe('the request Allow access sends', () => {
  it('sends the link, the prefilled address, the default lifetime, the account\'s own scope and no password', async () => {
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledTimes(1)
    expect(createControlPlaneApiKey).toHaveBeenCalledWith(defaultRequest())
    // Nothing touched: `all-of-account` and every privileged permission of the account.
    expect(vi.mocked(createControlPlaneApiKey).mock.calls[0][0].scopes).toEqual([
      'all-of-account',
      ...listed().privileged_scope_choices.map((choice) => choice.permission),
    ])
    // Never a lifetime in days beside the hours, and never a stored copy.
    const request = vi.mocked(createControlPlaneApiKey).mock.calls[0][0]
    expect(request).not.toHaveProperty('lifetime_days')
    expect(request).not.toHaveProperty('store_secret_value')
    wrapper.unmount()
  })

  it('sends the name, the addresses and the lifetime the person changed', async () => {
    const wrapper = mountPage()
    await flushPromises()
    typeInto('agent-access-name', 'agent-build-server')
    typeInto('control-plane-api-key-allowed-source-ranges', '198.51.100.4\n10.20.0.0/16')
    const lifetime = byTestId<HTMLSelectElement>('agent-access-lifetime')!
    lifetime.selectedIndex = 3
    lifetime.dispatchEvent(new Event('change'))
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      defaultRequest({
        name: 'agent-build-server',
        allowed_source_ranges: ['198.51.100.4', '10.20.0.0/16'],
        lifetime_hours: 72,
      }),
    )
    wrapper.unmount()
  })

  it('sends null for the addresses when the limit is removed, and no password before one is asked', async () => {
    const wrapper = mountPage()
    await flushPromises()
    byTestId('control-plane-api-key-remove-address-limit')!.click()
    await flushPromises()
    expect(byTestId<HTMLTextAreaElement>('control-plane-api-key-allowed-source-ranges')!.value).toBe('')
    expect(byTestId('control-plane-api-key-allowed-source-ranges-meaning')!.textContent).toContain(
      'any address',
    )
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      defaultRequest({ allowed_source_ranges: null, password: null }),
    )
    wrapper.unmount()
  })

  it('puts the person\'s own address back after the limit was removed', async () => {
    const wrapper = mountPage()
    await flushPromises()
    byTestId('control-plane-api-key-remove-address-limit')!.click()
    await flushPromises()
    byTestId('control-plane-api-key-use-own-address')!.click()
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(defaultRequest())
    wrapper.unmount()
  })

  it('sends the read-only permissions the control plane names, as the person left them', async () => {
    const wrapper = mountPage()
    await flushPromises()
    byTestId('control-plane-api-key-scope-read-only')!.click()
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      defaultRequest({ scopes: ['alerts:read', 'metrics:read'] }),
    )
    wrapper.unmount()
  })

  it('sends the scope of the account alone for "Same scope as you, without privileged permissions"', async () => {
    const wrapper = mountPage()
    await flushPromises()
    byTestId('control-plane-api-key-scope-all')!.click()
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(defaultRequest({ scopes: ['all-of-account'] }))
    wrapper.unmount()
  })

  it('keeps the default when the person chose another scope before the lists arrived', async () => {
    const answer = createDeferred<ControlPlaneApiKeyList>()
    vi.mocked(listControlPlaneApiKeys).mockReturnValue(answer.promise)
    const wrapper = mountPage()
    await flushPromises()
    byTestId('control-plane-api-key-scope-all')!.click()
    await flushPromises()
    answer.resolve(listed())
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(defaultRequest({ scopes: ['all-of-account'] }))
    wrapper.unmount()
  })

  it('sends the permissions chosen one by one, a privileged one among them', async () => {
    const wrapper = mountPage()
    await flushPromises()
    byTestId('control-plane-api-key-scope-chosen')!.click()
    await flushPromises()
    // "Custom scope" opens the lists with the ticks the default showed: every
    // permission of both lists.
    expect(byTestId('control-plane-api-key-scope-permissions-toggle')!.getAttribute('aria-expanded')).toBe('true')
    expect(byTestId<HTMLInputElement>('control-plane-api-key-privileged-scope-users:write')!.checked).toBe(true)
    byTestId('control-plane-api-key-scopes-unselect-all')!.click()
    await flushPromises()
    byTestId('control-plane-api-key-scope-models:write')!.click()
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      defaultRequest({ scopes: ['models:write', 'users:write'] }),
    )
    wrapper.unmount()
  })
})

describe('the password field', () => {
  it('is not drawn before the control plane asks for the password', async () => {
    const wrapper = mountPage()
    await flushPromises()

    expect(byTestId('agent-access-password')).toBeNull()
    expect(byTestId('agent-access-password-field')).toBeNull()
    expect(document.body.textContent).not.toContain('Your password')
    wrapper.unmount()
  })

  it('is drawn, focused, with the control plane\'s sentence, when the refusal asks for the password', async () => {
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(passwordAsked(PASSWORD_NEEDED))
    const wrapper = mountPage()
    await flushPromises()
    typeInto('agent-access-name', 'agent-build-server')
    byTestId('control-plane-api-key-remove-address-limit')!.click()
    await flushPromises()
    await allow()

    const password = byTestId<HTMLInputElement>('agent-access-password')!
    expect(password.getAttribute('type')).toBe('password')
    expect(password.getAttribute('autocomplete')).toBe('current-password')
    expect(password.disabled).toBe(false)
    expect(password.value).toBe('')
    expect(document.activeElement).toBe(password)
    expect(document.body.querySelector(`label[for="${password.id}"]`)!.textContent!.trim()).toBe('Your password')
    // The reason is the control plane's own sentence, tied to the field.
    const reason = byTestId('agent-access-password-reason')!
    expect(password.getAttribute('aria-describedby')).toBe(reason.id)
    expect(reason.getAttribute('role')).toBe('alert')
    expect(reason.querySelector('[data-testid="api-failure-message"]')!.textContent).toBe(PASSWORD_NEEDED)
    // Shown one time, at the field.
    expect(byTestId('agent-access-refusal')).toBeNull()

    // Everything else stays as filled, and nothing was allowed.
    expect(byTestId('agent-access-allowed')).toBeNull()
    expect(byTestId<HTMLInputElement>('agent-access-name')!.value).toBe('agent-build-server')
    expect(byTestId<HTMLTextAreaElement>('control-plane-api-key-allowed-source-ranges')!.value).toBe('')
    expect(byTestId<HTMLButtonElement>('agent-access-allow')!.disabled).toBe(false)

    // The next "Allow access" sends the password.
    vi.mocked(createControlPlaneApiKey).mockResolvedValue(
      allowedAnswer({ name: 'agent-build-server', allowed_source_ranges: null }),
    )
    typeInto('agent-access-password', '___probe___-password')
    await flushPromises()
    await allow()

    expect(createControlPlaneApiKey).toHaveBeenCalledTimes(2)
    expect(createControlPlaneApiKey).toHaveBeenNthCalledWith(
      1,
      defaultRequest({ name: 'agent-build-server', allowed_source_ranges: null, password: null }),
    )
    expect(createControlPlaneApiKey).toHaveBeenNthCalledWith(
      2,
      defaultRequest({
        name: 'agent-build-server',
        allowed_source_ranges: null,
        password: '___probe___-password',
      }),
    )
    expect(byTestId('agent-access-code')!.textContent).toBe(GROUPED_CODE)
    // The password field is gone with the form once the access is allowed.
    expect(byTestId('agent-access-password')).toBeNull()
    expect(byTestId('agent-access-password-reason')).toBeNull()
    wrapper.unmount()
  })

  it('stays, cleared, with the new sentence, when the password was not correct', async () => {
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(passwordAsked(PASSWORD_NEEDED))
    const wrapper = mountPage()
    await flushPromises()
    await allow()
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(passwordAsked(PASSWORD_NOT_CORRECT))
    typeInto('agent-access-password', '___probe___-not-the-password')
    await flushPromises()
    await allow()

    const password = byTestId<HTMLInputElement>('agent-access-password')!
    expect(password.value).toBe('')
    expect(document.activeElement).toBe(password)
    expect(
      byTestId('agent-access-password-reason')!.querySelector('[data-testid="api-failure-message"]')!.textContent,
    ).toBe(PASSWORD_NOT_CORRECT)
    expect(byTestId('agent-access-refusal')).toBeNull()
    expect(createControlPlaneApiKey).toHaveBeenLastCalledWith(
      defaultRequest({ password: '___probe___-not-the-password' }),
    )
    wrapper.unmount()
  })

  it('shows another refusal in its own place while the field stays drawn', async () => {
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(passwordAsked(PASSWORD_NEEDED))
    const wrapper = mountPage()
    await flushPromises()
    await allow()
    const taken = `The control plane API key was not created.\nCause: ___probe___ a key of yours has this name already\nFix: 1. Choose another name.`
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(refusal(409, taken))
    typeInto('agent-access-password', '___probe___-password')
    await flushPromises()
    await allow()

    expect(byTestId('agent-access-refusal')!.querySelector('[data-testid="api-failure-message"]')!.textContent).toBe(taken)
    expect(byTestId('agent-access-password-reason')).toBeNull()
    const password = byTestId<HTMLInputElement>('agent-access-password')!
    expect(password.value).toBe('___probe___-password')
    expect(password.getAttribute('aria-describedby')).toBeNull()
    wrapper.unmount()
  })

  it('is not drawn for a single sign-on account that must sign in again: the refusal says what to do', async () => {
    const signInAgain =
      'Allowing an AI agent access from any network address needs a recent sign-in: your account signs in with single sign-on, and the last sign-in is more than 10 minutes old. Sign out, sign in again, and repeat it within 10 minutes.'
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(
      refusal(403, signInAgain, undefined, { 'x-onprem-ai-confirm-identity': 'recent-sign-in' }),
    )
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    expect(byTestId('agent-access-password')).toBeNull()
    const shown = byTestId('agent-access-refusal')!
    expect(shown.getAttribute('role')).toBe('alert')
    expect(shown.querySelector('[data-testid="api-failure-message"]')!.textContent).toBe(signInAgain)
    wrapper.unmount()
  })

  it('reacts to the header alone, never to the words of a refusal', async () => {
    // The same sentence without the header: an ordinary refusal, and no field.
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(refusal(403, PASSWORD_NEEDED))
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    expect(byTestId('agent-access-password')).toBeNull()
    expect(byTestId('agent-access-refusal')!.querySelector('[data-testid="api-failure-message"]')!.textContent).toBe(
      PASSWORD_NEEDED,
    )
    wrapper.unmount()
  })
})

describe('after the access was allowed', () => {
  it('shows the result alone: what is left to do, the grouped code, and the facts of the access', async () => {
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    // The form and the warning about the link's sender are gone.
    for (const gone of [
      'agent-access-form',
      'agent-access-own-agent-warning',
      'agent-access-name',
      'control-plane-api-key-allowed-source-ranges',
      'agent-access-lifetime',
      'control-plane-api-key-scope-choices',
      'agent-access-password',
      'agent-access-allow',
    ]) {
      expect(byTestId(gone), gone).toBeNull()
    }

    const result = byTestId('agent-access-allowed')!
    // Not "done": the headline is the one instruction, and it has the focus, so a
    // screen reader reads it.
    const headline = byTestId('agent-access-allowed-headline')!
    expect(headline.tagName).toBe('H2')
    expect(headline.textContent!.trim()).toBe(
      'Copy this code and paste it to your AI agent to finish the setup.',
    )
    expect(document.activeElement).toBe(headline)
    expect(result.getAttribute('aria-labelledby')).toBe(headline.id)
    expect(result.firstElementChild).toBe(headline)
    expect(document.body.textContent).not.toContain('Access allowed')
    expect(document.body.textContent).not.toContain('Almost there')
    expect(document.body.textContent).not.toContain('character by character')

    // The way back, above the result.
    const back = wrapper
      .findAllComponents(RouterLinkStub)
      .find((each) => each.attributes('data-testid') === 'agent-access-back-link')!
    expect(back.props('to')).toEqual({ name: RouteNames.McpAccess })
    expect(back.text()).toBe('Back to MCP access')
    expect(back.element.nextElementSibling).toBe(result)

    // The code: large, monospace, two groups of four, named character by character.
    const code = byTestId('agent-access-code')!
    expect(code.tagName).toBe('CODE')
    expect(code.textContent).toBe(GROUPED_CODE)
    expect(code.className).toContain('font-mono')
    expect(code.className).toContain('text-4xl')
    expect(code.getAttribute('aria-label')).toBe('Code for your AI agent: H 7 M 6 A O M I')

    // Copied grouped: the agent's instructions take the hyphen out.
    const copy = byTestId('agent-access-code-copy')!
    expect(copy.getAttribute('aria-label')).toBe('Copy the code')
    copy.click()
    expect(copyToClipboard).toHaveBeenCalledWith(GROUPED_CODE)

    // That the code is shown one time stays in view; what to do when it is lost is
    // behind the info icon beside it.
    expect(byTestId('agent-access-code-once')!.textContent!.replace(/\s+/g, ' ').trim()).toBe(
      'The code is shown only now.',
    )
    await expectExplanation('agent-access-code-once-info', 'About a lost code', [
      'Give the code only to your own AI agent, and never enter it on a web page.',
      'If you leave or reload this page before your AI agent has the code, the code is lost',
      'revoke the access under Settings → MCP access, copy the instructions again',
    ])

    expect(byTestId('agent-access-allowed-name')!.textContent).toBe(NAME)
    // The end time as this browser shows it, with its time zone.
    expect(byTestId('agent-access-allowed-until')!.textContent).toBe(
      new Date(EXPIRES_AT).toLocaleString(undefined, {
        year: 'numeric',
        month: 'short',
        day: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
        timeZoneName: 'short',
      }),
    )
    expect(byTestId('agent-access-allowed-from')!.textContent).toBe(`${REQUEST_SOURCE_ADDRESS}/32`)
    wrapper.unmount()
  })

  it('shows a code of another length as the control plane answered it, ungrouped', async () => {
    vi.mocked(createControlPlaneApiKey).mockResolvedValue(allowedAnswer({ key_second_half: 'H7M6AOMIP5' }))
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    expect(byTestId('agent-access-code')!.textContent).toBe('H7M6AOMIP5')
    byTestId('agent-access-code-copy')!.click()
    expect(copyToClipboard).toHaveBeenCalledWith('H7M6AOMIP5')
    wrapper.unmount()
  })

  it('says "any address" for an access without an address limit', async () => {
    vi.mocked(createControlPlaneApiKey).mockResolvedValue(allowedAnswer({ allowed_source_ranges: null }))
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    expect(byTestId('agent-access-allowed-from')!.textContent).toBe('any address')
    wrapper.unmount()
  })

  it('says so when the control plane answered no code', async () => {
    vi.mocked(createControlPlaneApiKey).mockResolvedValue(allowedAnswer({ key_second_half: null }))
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    expect(byTestId('agent-access-allowed')).toBeNull()
    expect(byTestId('agent-access-refusal')!.textContent).toContain('answered no code')
    // The form stays drawn.
    expect(byTestId('agent-access-form')).not.toBeNull()
    expect(byTestId('agent-access-name')).not.toBeNull()
    wrapper.unmount()
  })
})

describe('a refusal of the control plane', () => {
  const NOT_CREATED = 'The control plane API key was not created.'
  const REFUSALS: [string, number, string][] = [
    [
      'an expired ticket',
      403,
      `${NOT_CREATED}\nCause: the link's ticket has expired: the instructions it came from were copied more than 15 minutes ago\nFix: 1. Copy the instructions again under Settings → MCP access and give them to your AI agent: it makes a new first half and answers with a new link.`,
    ],
    [
      'another account\'s ticket',
      403,
      `${NOT_CREATED}\nCause: the instructions this link came from were copied by another account\nFix: 1. Sign in with the account that copied the instructions, and open the link again.`,
    ],
    [
      'a link used already',
      409,
      'This link has been used already.\nCause: ___probe___ a first half makes one key\nFix: 1. Copy the instructions again under Settings → MCP access',
    ],
    [
      'a taken name',
      409,
      `${NOT_CREATED}\nCause: ___probe___ a key of yours has this name already\nFix: 1. Choose another name.`,
    ],
    [
      'a bad address',
      422,
      `${NOT_CREATED}\nCause: ___probe___ 10.0.0.5/24 has host bits set\nFix: 1. Give 10.0.0.0/24 instead.`,
    ],
  ]

  for (const [what, status, detail] of REFUSALS) {
    it(`${what}: shows the control plane's own text and keeps the form filled`, async () => {
      vi.mocked(createControlPlaneApiKey).mockRejectedValue(refusal(status, detail))
      const wrapper = mountPage()
      await flushPromises()
      typeInto('agent-access-name', 'agent-build-server')
      typeInto('control-plane-api-key-allowed-source-ranges', '198.51.100.4')
      await flushPromises()
      await allow()

      const shown = byTestId('agent-access-refusal')!
      expect(shown.getAttribute('role')).toBe('alert')
      // The whole text, line breaks included (the Cause: and Fix: layout).
      expect(shown.querySelector('[data-testid="api-failure-message"]')!.textContent).toBe(detail)
      expect(shown.className).toContain('whitespace-pre-wrap')
      expect(shown.querySelector('[data-testid="api-failure-error-report"]')).toBeNull()

      // Nothing is lost: the person corrects one field and clicks again.
      expect(byTestId('agent-access-allowed')).toBeNull()
      expect(byTestId<HTMLInputElement>('agent-access-name')!.value).toBe('agent-build-server')
      expect(byTestId<HTMLTextAreaElement>('control-plane-api-key-allowed-source-ranges')!.value).toBe(
        '198.51.100.4',
      )
      const allowButton = byTestId<HTMLButtonElement>('agent-access-allow')!
      expect(allowButton.disabled).toBe(false)

      vi.mocked(createControlPlaneApiKey).mockResolvedValue(allowedAnswer({ name: 'agent-build-server' }))
      await allow()
      expect(createControlPlaneApiKey).toHaveBeenCalledTimes(2)
      expect(byTestId('agent-access-refusal')).toBeNull()
      expect(byTestId('agent-access-code')!.textContent).toBe(GROUPED_CODE)
      wrapper.unmount()
    })
  }

  it('carries the error report of a refusal that wrote one, with a way to open it', async () => {
    const errorReportId = '01a0e222-9320-7fbf-b09c-3ec52167e64b'
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(
      refusal(409, 'This link has been used already.\nCause: ___probe___\nFix: 1. ___probe___', errorReportId),
    )
    const wrapper = mountPage()
    await flushPromises()
    await allow()

    const shown = byTestId('agent-access-refusal')!
    expect(shown.querySelector('[data-testid="api-failure-error-report"]')!.textContent).toContain(errorReportId)
    const open = wrapper
      .findAllComponents(RouterLinkStub)
      .find((each) => each.attributes('data-testid') === 'api-failure-open-error-report')!
    expect(open.props('to')).toBe(`/error-reports/${errorReportId}`)
    wrapper.unmount()
  })
})

describe('the link after a sign-in', () => {
  it('takes the fragment kept in the browser, puts it back into the address, and sends its values', async () => {
    // The guard sent the browser to sign in: the fragment stayed in the browser, and
    // the sign-in comes back to the page without one.
    buildLoginPathWithRedirect(`/mcp-access/confirm${LINK_HASH}`)
    navigation.hash = ''
    const wrapper = mountPage()
    await flushPromises()

    expect(byTestId('agent-access-link-incomplete')).toBeNull()
    expect(byTestId<HTMLInputElement>('agent-access-name')!.value).toBe(NAME)
    expect(navigation.replace).toHaveBeenCalledTimes(1)
    expect(navigation.replace).toHaveBeenCalledWith({
      path: '/mcp-access/confirm',
      query: {},
      hash: LINK_HASH,
    })
    // One use: nothing is left behind in the browser's storage.
    expect(sessionStorage.length).toBe(0)

    await allow()
    expect(createControlPlaneApiKey).toHaveBeenCalledWith(defaultRequest())
    wrapper.unmount()
  })

  it('reads the address alone when it holds the fragment, and navigates nowhere', async () => {
    const wrapper = mountPage()
    await flushPromises()

    expect(navigation.replace).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('is incomplete when neither the address nor the browser holds the values', async () => {
    navigation.hash = ''
    const wrapper = mountPage()
    await flushPromises()

    expect(byTestId('agent-access-link-incomplete')).not.toBeNull()
    expect(navigation.replace).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
