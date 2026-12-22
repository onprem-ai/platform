import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import { reactive } from 'vue'
import McpAccessPage from '@/pages/McpAccessPage.vue'
import { copyToClipboard } from '@/utils/clipboard'
import {
  createControlPlaneApiKey,
  getAgentAccessInstructions,
  listControlPlaneApiKeys,
  revealControlPlaneApiKey,
  revokeControlPlaneApiKey,
  type ControlPlaneApiKeyList,
  type ControlPlaneApiKeyView,
} from '@/utils/controlPlaneApiKeyCommands'
import { RouteNames } from '@/router/route-names'
import { createDeferred } from '@/utils/deferred'

// The test window (happy-dom) has no confirm(): each test that reaches a
// confirmation stubs it, and the stub is undone after the test
// (unstubGlobals in vitest.config.ts).
function stubConfirm() {
  const confirm = vi.fn<(message?: string) => boolean>()
  vi.stubGlobal('confirm', confirm)
  return confirm
}

// The page asks the store for the signed-in account only; whether it is an
// administrator changes nothing on this page.
const auth = reactive({
  user: { username: 'admin', permissions: ['metrics:read', 'users:write'] },
  permissions: ['users:write'],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
})

vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

// The query the page is opened with, and the replace that clears it.
const navigation = vi.hoisted(() => ({ query: {} as Record<string, string>, replace: vi.fn() }))
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => ({ path: '/mcp-access', query: navigation.query }),
  useRouter: () => ({ replace: navigation.replace }),
}))
vi.mock('@/utils/controlPlaneApiKeyCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/controlPlaneApiKeyCommands')>()),
  listControlPlaneApiKeys: vi.fn(),
  revealControlPlaneApiKey: vi.fn(),
  createControlPlaneApiKey: vi.fn(),
  revokeControlPlaneApiKey: vi.fn(),
  getAgentAccessInstructions: vi.fn(),
}))
// The page's copy mechanism, with its own tests (utils/clipboard.test.ts).
vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn() }))

const CONTROL_PLANE_API_KEY = 'onprem-cp-___probe___secret-key'
const MCP_ENDPOINT_URL = 'http://control-plane.example:5173/mcp'
const MCP_FLAT_ENDPOINT_URL = 'http://control-plane.example:5173/mcp/flat'
const NAME_RULE = '___probe___ name rule from the control plane.'
const REQUEST_SOURCE_ADDRESS = '203.0.113.7'

function controlPlaneApiKeyFixture(
  overrides: Partial<ControlPlaneApiKeyView> = {},
): ControlPlaneApiKeyView {
  return {
    control_plane_api_key_id: 'control-plane-api-key-1',
    name: 'mcp',
    key_prefix: 'onprem-cp-abcdef',
    username: 'admin',
    secret_stored: false,
    secret_unavailable_reason: "This control plane API key was created without 'Store API key value', so only its digest is kept and the key cannot be shown again.",
    revoke_unavailable_reason: null,
    created_at: '2026-09-26T09:00:00Z',
    last_used_at: null,
    revoked_at: null,
    expires_at: '2026-10-26T09:00:00Z',
    expired: false,
    scopes: ['all-of-account'],
    allowed_source_ranges: null,
    ...overrides,
  }
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountPage() {
  return mount(McpAccessPage, {
    attachTo: document.body,
    global: {
      stubs: {
        RouterLink: RouterLinkStub,
        // The app's TooltipProvider lives in App.vue, outside this page.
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

/** A list answer of these control plane API keys, as the control plane sends it. */
function listed(controlPlaneApiKeys: ControlPlaneApiKeyView[]): ControlPlaneApiKeyList {
  return {
    control_plane_api_keys: controlPlaneApiKeys,
    mcp_endpoint_url: MCP_ENDPOINT_URL,
    mcp_flat_endpoint_url: MCP_FLAT_ENDPOINT_URL,
    name_rule: NAME_RULE,
    lifetime_day_choices: [7, 30, 90, 365, null],
    default_lifetime_days: 30,
    permission_scope_choices: ['alerts:read', 'metrics:read', 'models:write'],
    privileged_scope_choices: [
      { permission: 'control-plane-api-keys:write', description: 'Create, list, show and revoke the account\'s control plane API keys' },
      { permission: 'users:write', description: 'Deactivate and reactivate accounts, and change their roles' },
    ],
    read_only_scope_choices: ['alerts:read', 'metrics:read'],
    request_source_address: REQUEST_SOURCE_ADDRESS,
    agent_access_lifetime_hour_choices: [1, 8, 24, 72, 168],
    agent_access_default_lifetime_hours: 8,
    agent_access_lifetime_hours_without_address_limit: 24,
  }
}

/** Open the part of the scope picker that holds the filter and the two permission
 * lists; it is closed until the person opens it or chooses "Custom scope". */
async function openPermissions(): Promise<void> {
  const toggle = byTestId('control-plane-api-key-scope-permissions-toggle')!
  if (toggle.getAttribute('aria-expanded') !== 'true') {
    toggle.click()
    await settle()
  }
  expect(toggle.getAttribute('aria-expanded')).toBe('true')
}

/** Open the explanation of an info icon: it is named by what it explains, and its
 * sentences, which `drawnIn` itself does not hold, appear on a click. */
async function expectExplanation(
  testId: string,
  name: string,
  sentences: string[],
  drawnIn: Element,
): Promise<void> {
  const icon = byTestId(testId)!
  expect(icon.tagName).toBe('BUTTON')
  expect(icon.getAttribute('aria-label')).toBe(name)
  for (const sentence of sentences) expect(drawnIn.textContent).not.toContain(sentence)
  icon.click()
  await vi.waitFor(() => {
    for (const sentence of sentences) expect(document.body.textContent).toContain(sentence)
  })
}

/** The create request the dialog sends when only the name was typed. */
function createRequest(overrides: Record<string, unknown>) {
  return {
    store_secret_value: false,
    lifetime_days: 30,
    scopes: ['all-of-account'],
    allowed_source_ranges: null,
    ...overrides,
  }
}

/** Open a control plane API key's actions menu from the keyboard (jsdom has no
 * PointerEvent, so the pointer path cannot be driven here). */
async function openControlPlaneApiKeyActions(name: string): Promise<void> {
  byTestId(`control-plane-api-key-actions-${name}`)!.dispatchEvent(
    new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }),
  )
  await settle()
}

beforeEach(() => {
  navigation.query = {}
  navigation.replace.mockReset()
  auth.permissions = ['users:write']
  vi.mocked(listControlPlaneApiKeys).mockReset().mockResolvedValue({ ...listed([controlPlaneApiKeyFixture()]), privileged_scope_choices: [] })
  vi.mocked(createControlPlaneApiKey).mockReset()
  vi.mocked(revokeControlPlaneApiKey).mockReset()
  vi.mocked(revealControlPlaneApiKey).mockReset()
  vi.mocked(getAgentAccessInstructions).mockReset()
  vi.mocked(copyToClipboard).mockReset().mockResolvedValue(undefined)
})

afterEach(() => {
  document.body.innerHTML = ''
  vi.restoreAllMocks()
})

describe('McpAccessPage', () => {
  it('lists control plane API keys by prefix, never the key, with the MCP endpoint the control plane named', async () => {
    const wrapper = mountPage()
    await settle()
    const row = byTestId('control-plane-api-key-admin-mcp')!
    expect(row.textContent).toContain('onprem-cp-abcdef…')
    expect(byTestId('mcp-endpoint-url')!.textContent).toBe(MCP_ENDPOINT_URL)
    expect(byTestId('mcp-flat-endpoint-url')!.textContent).toBe(MCP_FLAT_ENDPOINT_URL)
    wrapper.unmount()
  })

  it('always draws last used and the endpoint, as N/A when there is no value', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({ ...listed([controlPlaneApiKeyFixture({ last_used_at: null })]), privileged_scope_choices: [], mcp_endpoint_url: null, mcp_flat_endpoint_url: null })
    const wrapper = mountPage()
    await settle()
    expect(byTestId('control-plane-api-key-last-used-mcp')!.textContent).toBe('N/A')
    expect(byTestId('mcp-endpoint-url')!.textContent).toBe('N/A')
    expect(byTestId('copy-mcp-endpoint-url')!.hasAttribute('disabled')).toBe(true)
    wrapper.unmount()
  })

  it('draws a key provided to the deployment as its digest with N/A for its prefix', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({ ...listed([controlPlaneApiKeyFixture({ key_prefix: null, expires_at: null })]), privileged_scope_choices: [] })
    const wrapper = mountPage()
    await settle()
    expect(byTestId('control-plane-api-key-prefix-mcp')!.textContent!.trim()).toBe('N/A')
    expect(byTestId('control-plane-api-key-prefix-mcp')!.getAttribute('title')).toContain('digest')
    wrapper.unmount()
  })

  it('opens the create dialog with a stored copy on when the DevOps agent sends the operator here', async () => {
    navigation.query = { create: 'devops-agent' }
    mountPage()
    await settle()

    const storeSwitch = byTestId('control-plane-api-key-store-secret-value')!
    expect(storeSwitch.getAttribute('aria-checked')).toBe('true')
    expect(navigation.replace).toHaveBeenCalledWith({ path: '/mcp-access', query: {} })
  })

  it('creates a control plane API key for the signed-in user, shows it once, and lists it without the key', async () => {
    const second = controlPlaneApiKeyFixture({
      control_plane_api_key_id: 'control-plane-api-key-2',
      name: 'second',
    })
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({ ...second, key: CONTROL_PLANE_API_KEY, key_second_half: null })
    const wrapper = mountPage()
    await settle()
    // After creating, the page asks the control plane for the list again.
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture(), second]))
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    const nameInput = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    nameInput.value = 'second'
    nameInput.dispatchEvent(new Event('input'))
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'second' }),
    )
    expect(listControlPlaneApiKeys).toHaveBeenCalledTimes(2)
    // The new key opens masked: it reaches the screen only when the operator asks.
    expect(byTestId('control-plane-api-key-created-key')!.textContent).not.toContain(CONTROL_PLANE_API_KEY)
    byTestId('control-plane-api-key-created-key-toggle')!.click()
    await settle()
    expect(byTestId('control-plane-api-key-created-key')!.textContent).toBe(CONTROL_PLANE_API_KEY)
    // The example names the endpoint exactly as the control plane sent it.
    expect(byTestId('control-plane-api-key-created-example')!.textContent).toContain(
      `"url": "${MCP_ENDPOINT_URL}",`,
    )
    expect(byTestId('control-plane-api-key-created-example')!.textContent).not.toContain(
      CONTROL_PLANE_API_KEY,
    )
    expect(byTestId('control-plane-api-key-admin-second')!.textContent).not.toContain(CONTROL_PLANE_API_KEY)
    wrapper.unmount()
  })

  it('stores an encrypted copy only when the operator opts in', async () => {
    const selfHealing = controlPlaneApiKeyFixture({
      control_plane_api_key_id: 'control-plane-api-key-2',
      name: 'self-healing',
      secret_stored: true,
      secret_unavailable_reason: null,
    })
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...selfHealing,
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([selfHealing]))
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    const storeSwitch = byTestId('control-plane-api-key-store-secret-value')!
    expect(storeSwitch.getAttribute('aria-checked')).toBe('false')
    const nameInput = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    nameInput.value = 'self-healing'
    nameInput.dispatchEvent(new Event('input'))
    storeSwitch.click()
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'self-healing', store_secret_value: true }),
    )
    expect(byTestId('control-plane-api-key-stored-self-healing')!.textContent).toContain('stored')
    wrapper.unmount()
  })

  it('revokes after confirmation and shows the list the control plane answers next', async () => {
    stubConfirm().mockReturnValue(true)
    vi.mocked(revokeControlPlaneApiKey).mockResolvedValue(
      controlPlaneApiKeyFixture({ revoked_at: '2026-09-26T10:00:00Z' }),
    )
    const wrapper = mountPage()
    await settle()
    expect(listControlPlaneApiKeys).toHaveBeenCalledWith(false)
    expect(byTestId('control-plane-api-keys-menu')).not.toBeNull()
    // The control plane leaves the revoked key out of the active list.
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([]))
    await openControlPlaneApiKeyActions('mcp')
    byTestId('revoke-control-plane-api-key-mcp')!.click()
    await settle()
    expect(revokeControlPlaneApiKey).toHaveBeenCalledWith('control-plane-api-key-1')
    expect(listControlPlaneApiKeys).toHaveBeenLastCalledWith(false)
    expect(byTestId('control-plane-api-key-admin-mcp')).toBeNull()
    wrapper.unmount()
  })

  it('asks the control plane for revoked keys too once the operator shows them', async () => {
    const wrapper = mountPage()
    await settle()
    ;(wrapper.vm as unknown as { toggleShowRevokedControlPlaneApiKeys: () => void })
      .toggleShowRevokedControlPlaneApiKeys()
    await settle()
    expect(listControlPlaneApiKeys).toHaveBeenLastCalledWith(true)
    wrapper.unmount()
  })

  it('keeps Revoke in the actions menu, disabled with the control plane reason', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(
      listed([
        controlPlaneApiKeyFixture({
          revoked_at: '2026-09-26T10:00:00Z',
          revoke_unavailable_reason: '___probe___ the reason from the control plane',
        }),
      ]),
    )
    const wrapper = mountPage()
    await settle()
    await openControlPlaneApiKeyActions('mcp')
    const revokeItem = byTestId('revoke-control-plane-api-key-mcp')!
    expect(revokeItem.getAttribute('data-disabled')).not.toBeNull()
    expect(
      byTestId('revoke-control-plane-api-key-unavailable-mcp')!.getAttribute('aria-label'),
    ).toBe('___probe___ the reason from the control plane')
    wrapper.unmount()
  })

  it('offers an operator who is not an administrator the same control plane API key controls', async () => {
    auth.permissions = []
    const wrapper = mountPage()
    await settle()
    expect(byTestId('create-control-plane-api-key')).not.toBeNull()
    await openControlPlaneApiKeyActions('mcp')
    expect(byTestId('revoke-control-plane-api-key-mcp')).not.toBeNull()
    wrapper.unmount()
  })

  it('explains control plane API keys in a dialog, not inline', async () => {
    const wrapper = mountPage()
    await settle()
    expect(byTestId('mcp-access-info-text')).toBeNull()
    byTestId('mcp-access-info')!.click()
    await settle()
    expect(byTestId('mcp-access-info-text')!.textContent).toContain('Authorization: Bearer')
    wrapper.unmount()
  })

  it('points to the operations reference from the page menu', async () => {
    const wrapper = mountPage()
    await settle()
    // Not on the page itself: one step away, in the menu beside the title.
    expect(byTestId('control-plane-operations-link')).toBeNull()
    byTestId('mcp-access-page-menu')!.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }),
    )
    await settle()
    const link = wrapper.findComponent(RouterLinkStub)
    expect(link.props('to')).toEqual({
      name: RouteNames.Docs,
      params: { group: 'reference', page: ['control-plane-operations'] },
    })
    expect(byTestId('control-plane-operations-link')!.textContent?.trim()).toBe(
      'Read API / MCP Reference',
    )
    wrapper.unmount()
  })

  it('keeps Show Key in the actions menu, disabled with the reason when the key is not stored', async () => {
    const wrapper = mountPage()
    await settle()
    await openControlPlaneApiKeyActions('mcp')
    const showItem = byTestId('show-control-plane-api-key-mcp')!
    expect(showItem.textContent).toContain('Show Key')
    expect(showItem.getAttribute('data-disabled')).not.toBeNull()
    expect(byTestId('show-control-plane-api-key-unavailable-mcp')!.getAttribute('aria-label')).toContain(
      "created without 'Store API key value'",
    )
    expect(revealControlPlaneApiKey).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('shows a stored key in a dialog after the control plane reads it back', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(
      listed([controlPlaneApiKeyFixture({ secret_stored: true, secret_unavailable_reason: null })]),
    )
    vi.mocked(revealControlPlaneApiKey).mockResolvedValue({
      name: 'mcp',
      key: CONTROL_PLANE_API_KEY,
    })
    const wrapper = mountPage()
    await settle()
    await openControlPlaneApiKeyActions('mcp')
    const showItem = byTestId('show-control-plane-api-key-mcp')!
    expect(showItem.getAttribute('data-disabled')).toBeNull()
    expect(byTestId('show-control-plane-api-key-unavailable-mcp')).toBeNull()
    showItem.click()
    await settle()
    expect(revealControlPlaneApiKey).toHaveBeenCalledWith('control-plane-api-key-1')
    expect(byTestId('control-plane-api-key-shown-key')!.textContent).not.toContain(CONTROL_PLANE_API_KEY)
    byTestId('control-plane-api-key-shown-key-toggle')!.click()
    await settle()
    expect(byTestId('control-plane-api-key-shown-key')!.textContent).toBe(CONTROL_PLANE_API_KEY)
    wrapper.unmount()
  })

  it('shows the name rule and the refusal the control plane answers, checking nothing itself', async () => {
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(
      Object.assign(new Error('Request failed with status code 422'), {
        isAxiosError: true,
        response: {
          status: 422,
          data: { detail: "___probe___ 'Bad Name' cannot name a control plane API key." },
        },
      }),
    )
    const wrapper = mountPage()
    await settle()
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    const createForm = byTestId('control-plane-api-key-name-input')!.closest('form')!
    await expectExplanation(
      'control-plane-api-key-name-rule',
      'About Name',
      [NAME_RULE, 'Name it after the program or agent that will use it.'],
      createForm,
    )
    const nameInput = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    nameInput.value = 'Bad Name'
    nameInput.dispatchEvent(new Event('input'))
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()
    // The name goes to the control plane as typed; its refusal is what the operator reads.
    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'Bad Name' }),
    )
    expect(byTestId('control-plane-api-key-error')!.textContent).toContain(
      "'Bad Name' cannot name a control plane API key.",
    )
    wrapper.unmount()
  })
})


describe('control plane API key expiry', () => {
  it('preselects the control plane default lifetime and sends the one chosen', async () => {
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'never-ending', expires_at: null }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    const lifetime = byTestId('control-plane-api-key-lifetime') as HTMLSelectElement
    expect(lifetime.selectedOptions[0]?.textContent).toBe('30 days')
    expect([...lifetime.options].map((option) => option.textContent)).toEqual([
      '7 days',
      '30 days',
      '90 days',
      '365 days',
      'Never',
    ])
    lifetime.selectedIndex = 4
    lifetime.dispatchEvent(new Event('change'))
    const name = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    name.value = 'never-ending'
    name.dispatchEvent(new Event('input'))
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()
    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'never-ending', lifetime_days: null }),
    )
    wrapper.unmount()
  })

  it('shows when each key expires, and an expired key as expired', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(
      listed([
        controlPlaneApiKeyFixture({ name: 'forever', expires_at: null }),
        controlPlaneApiKeyFixture({
          control_plane_api_key_id: 'control-plane-api-key-2',
          name: 'old',
          expires_at: '2026-09-01T09:00:00Z',
          expired: true,
        }),
      ]),
    )
    const wrapper = mountPage()
    await settle()
    expect(byTestId('control-plane-api-key-expires-forever')!.textContent).toBe('never')
    expect(byTestId('control-plane-api-key-state-old')!.textContent).toContain('expired')
    wrapper.unmount()
  })

  it('creates a key that may do only the permissions chosen, from the account\'s own', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'reader', scopes: ['metrics:read'] }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    const nameInput = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    nameInput.value = 'reader'
    nameInput.dispatchEvent(new Event('input'))
    // The permissions are one step away: closed at first, with the selection in one line.
    const toggle = byTestId('control-plane-api-key-scope-permissions-toggle')!
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    expect(byTestId('control-plane-api-key-scope-summary')!.textContent!.replace(/\s+/g, ' ').trim()).toBe(
      '3 of 3 permissions, 0 of 2 privileged',
    )
    // Privileged permissions are offered apart, never among the ordinary ones.
    expect(byTestId('control-plane-api-key-scope-users:write')).toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scope-users:write')).not.toBeNull()
    // "Custom scope" opens them, with the ticks the default showed: every ordinary one.
    byTestId('control-plane-api-key-scope-chosen')!.click()
    await settle()
    expect(toggle.getAttribute('aria-expanded')).toBe('true')
    const metrics = byTestId('control-plane-api-key-scope-metrics:read') as HTMLInputElement
    expect(metrics.disabled).toBe(false)
    expect(metrics.checked).toBe(true)
    byTestId('control-plane-api-key-scopes-unselect-all')!.click()
    await settle()
    metrics.click()
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'reader', scopes: ['metrics:read'] }),
    )
    wrapper.unmount()
  })

  it('creates a key with the same scope as the account, privileged permissions included', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'provisioner' }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('provisioner')
    // Never the default: a privileged permission is asked for.
    expect((byTestId('control-plane-api-key-scope-all') as HTMLInputElement).checked).toBe(true)
    expect((byTestId('control-plane-api-key-scope-same-as-user') as HTMLInputElement).checked).toBe(false)

    byTestId('control-plane-api-key-scope-same-as-user')!.click()
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({
        name: 'provisioner',
        scopes: ['all-of-account', 'control-plane-api-keys:write', 'users:write'],
      }),
    )
    wrapper.unmount()
  })

  it('a privileged permission ticked under the default makes it a custom scope with every ordinary one', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'provisioner' }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    const nameInput = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    nameInput.value = 'provisioner'
    nameInput.dispatchEvent(new Event('input'))
    expect(byTestId('control-plane-api-key-privileged-scopes')!.textContent).toContain(
      'Deactivate and reactivate accounts',
    )
    await openPermissions()
    byTestId('control-plane-api-key-privileged-scope-users:write')!.click()
    await settle()
    expect((byTestId('control-plane-api-key-scope-chosen') as HTMLInputElement).checked).toBe(true)
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({
        name: 'provisioner',
        scopes: ['alerts:read', 'metrics:read', 'models:write', 'users:write'],
      }),
    )
    wrapper.unmount()
  })

  it('filters both permission lists by one text, keeping hidden ticks chosen', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({
      ...listed([controlPlaneApiKeyFixture()]),
      permission_scope_choices: ['alerts:read', 'metrics:read', 'prometheus:read'],
    })
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'grafana', scopes: ['alerts:read', 'prometheus:read'] }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    const nameInput = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    nameInput.value = 'grafana'
    nameInput.dispatchEvent(new Event('input'))
    byTestId('control-plane-api-key-scope-chosen')!.click()
    await settle()
    // "Custom scope" starts from every ordinary permission: clear them, tick one.
    byTestId('control-plane-api-key-scopes-unselect-all')!.click()
    await settle()
    byTestId('control-plane-api-key-scope-alerts:read')!.click()
    await settle()
    const filter = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-scope-filter"]',
    )!

    filter.value = 'PROM'
    filter.dispatchEvent(new Event('input'))
    await settle()
    expect(byTestId('control-plane-api-key-scope-prometheus:read')).not.toBeNull()
    expect(byTestId('control-plane-api-key-scope-metrics:read')).toBeNull()
    expect(byTestId('control-plane-api-key-scope-alerts:read')).toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scope-users:write')).toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scopes-no-match')!.textContent).toContain('"PROM"')
    expect(byTestId('control-plane-api-key-scope-filter-hidden-chosen')!.textContent).toContain(
      '1 ticked permission is',
    )

    // A privileged permission is found by its description too.
    filter.value = 'roles'
    filter.dispatchEvent(new Event('input'))
    await settle()
    expect(byTestId('control-plane-api-key-privileged-scope-users:write')).not.toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scope-control-plane-api-keys:write')).toBeNull()
    expect(byTestId('control-plane-api-key-scopes-no-match')!.textContent).toContain('"roles"')

    filter.value = 'prom'
    filter.dispatchEvent(new Event('input'))
    await settle()
    byTestId('control-plane-api-key-scope-prometheus:read')!.click()
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'grafana', scopes: ['alerts:read', 'prometheus:read'] }),
    )
    wrapper.unmount()
  })

  it('says so when the roles hold no privileged permission', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({
      ...listed([controlPlaneApiKeyFixture()]),
      privileged_scope_choices: [],
    })
    const wrapper = mountPage()
    await settle()
    byTestId('create-control-plane-api-key')!.click()
    await settle()
    expect(byTestId('control-plane-api-key-privileged-scopes')).not.toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scopes-none')!.textContent).toContain(
      'no privileged permission',
    )
    wrapper.unmount()
  })

  it('shows each key\'s scopes in the list', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(
      listed([
        controlPlaneApiKeyFixture(),
        controlPlaneApiKeyFixture({
          control_plane_api_key_id: 'control-plane-api-key-2',
          name: 'reader',
          scopes: ['metrics:read', 'alerts:read'],
        }),
      ]),
    )
    const wrapper = mountPage()
    await settle()
    expect(byTestId('control-plane-api-key-scopes-mcp')!.textContent).toContain('all-of-account')
    expect(byTestId('control-plane-api-key-scopes-reader')!.textContent).toContain('metrics:read, alerts:read')
    wrapper.unmount()
  })
})

/** A refusal as the control plane answers it. */
function refusal(status: number, detail: string, errorReportId?: string) {
  return Object.assign(new Error(`Request failed with status code ${status}`), {
    isAxiosError: true,
    response: {
      status,
      data: errorReportId === undefined ? { detail } : { detail, error_report_id: errorReportId },
    },
  })
}

async function openCreateDialogNamed(name: string): Promise<void> {
  byTestId('create-control-plane-api-key')!.click()
  await settle()
  const nameInput = byTestId('control-plane-api-key-name-input') as HTMLInputElement
  nameInput.value = name
  nameInput.dispatchEvent(new Event('input'))
  await settle()
}

describe('the key table while the control plane has not answered', () => {
  it('draws a spinner row, no text and no empty list', async () => {
    const answer = createDeferred<ControlPlaneApiKeyList>()
    vi.mocked(listControlPlaneApiKeys).mockReturnValue(answer.promise)
    const wrapper = mountPage()
    await settle()
    const loading = byTestId('control-plane-api-keys-loading')!
    expect(loading.querySelector('svg')).not.toBeNull()
    expect(loading.textContent!.trim()).toBe('')
    expect(byTestId('control-plane-api-keys-empty')).toBeNull()

    answer.resolve(listed([]))
    await settle()
    expect(byTestId('control-plane-api-keys-loading')).toBeNull()
    expect(byTestId('control-plane-api-keys-empty')).not.toBeNull()
    wrapper.unmount()
  })
})

describe('copying the instructions for an AI agent', () => {
  const INSTRUCTIONS = '# Connect to the onprem.ai control plane\n___probe___ instructions with a ticket'
  const TICKET_EXPIRES_AT = '2026-12-22T10:15:00Z'

  it('always draws the button, and says nothing was copied before it is used', async () => {
    const wrapper = mountPage()
    await settle()
    const button = byTestId('copy-agent-access-instructions') as HTMLButtonElement
    expect(button.textContent).toContain('Copy instructions for my AI agent')
    expect(button.disabled).toBe(false)
    await expectExplanation(
      'agent-access-instructions-info',
      'About the instructions for your AI agent',
      ['the instructions hold a ticket for your account and no key is copied.', 'It makes one half of a key itself'],
      byTestId('agent-access-instructions')!,
    )
    expect(byTestId('agent-access-instructions-status')!.textContent).toContain('No instructions copied yet.')
    expect(getAgentAccessInstructions).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('fetches the instructions, copies the text, and says until when the ticket is valid', async () => {
    vi.mocked(getAgentAccessInstructions).mockResolvedValue({
      instructions_markdown: INSTRUCTIONS,
      agent_access_ticket_expires_at: TICKET_EXPIRES_AT,
    })
    const wrapper = mountPage()
    await settle()
    byTestId('copy-agent-access-instructions')!.click()
    await settle()

    expect(getAgentAccessInstructions).toHaveBeenCalledTimes(1)
    expect(copyToClipboard).toHaveBeenCalledWith(INSTRUCTIONS, 'Instructions copied')
    const status = byTestId('agent-access-instructions-status')!
    expect(status.getAttribute('role')).toBe('status')
    expect(status.textContent).toContain('Paste them to your AI agent; it answers with a link.')
    // The end time as the page shows every other time.
    expect(byTestId('agent-access-ticket-expires-at')!.textContent).toBe(
      new Date(TICKET_EXPIRES_AT).toLocaleString(),
    )
    expect(byTestId('agent-access-instructions-error')).toBeNull()
    wrapper.unmount()
  })

  it('shows the refusal the control plane answers, with its error report, and copies nothing', async () => {
    vi.mocked(getAgentAccessInstructions).mockRejectedValue(
      refusal(
        422,
        'The agent access instructions were not made.\nCause: ___probe___ no Host header\nFix: 1. ___probe___ next step',
        '01a0e222-9320-7fbf-b09c-3ec52167e64b',
      ),
    )
    const wrapper = mountPage()
    await settle()
    byTestId('copy-agent-access-instructions')!.click()
    await settle()

    expect(copyToClipboard).not.toHaveBeenCalled()
    const error = byTestId('agent-access-instructions-error')!
    expect(error.getAttribute('role')).toBe('alert')
    expect(error.textContent).toContain('Cause: ___probe___ no Host header')
    expect(error.textContent).toContain('Fix: 1. ___probe___ next step')
    expect(error.textContent).toContain('01a0e222-9320-7fbf-b09c-3ec52167e64b')
    expect(error.querySelector('[data-testid="api-failure-open-error-report"]')).not.toBeNull()
    expect(byTestId('agent-access-ticket-expires-at')).toBeNull()
    wrapper.unmount()
  })
})

describe('where a control plane API key works from', () => {
  it('shows each key\'s ranges in the Works from column, and "any address" without a limit', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(
      listed([
        controlPlaneApiKeyFixture({ name: 'anywhere', allowed_source_ranges: null }),
        controlPlaneApiKeyFixture({
          control_plane_api_key_id: 'control-plane-api-key-2',
          name: 'limited',
          allowed_source_ranges: ['203.0.113.7/32', '10.20.0.0/16'],
        }),
      ]),
    )
    const wrapper = mountPage()
    await settle()
    expect(
      [...document.body.querySelectorAll('th')].map((heading) => heading.textContent!.trim()),
    ).toContain('Works from')
    expect(byTestId('control-plane-api-key-works-from-anywhere')!.textContent).toBe('any address')
    expect(byTestId('control-plane-api-key-works-from-anywhere')!.getAttribute('title')).toContain(
      'any network address',
    )
    expect(byTestId('control-plane-api-key-works-from-limited')!.textContent).toBe(
      '203.0.113.7/32, 10.20.0.0/16',
    )
    wrapper.unmount()
  })

  it('sends the addresses typed in the create dialog, one per line or separated by commas', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'limited' }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('limited')
    const worksFrom = byTestId('control-plane-api-key-allowed-source-ranges') as HTMLTextAreaElement
    // The field is named for a screen reader by its label.
    expect(document.body.querySelector(`label[for="${worksFrom.id}"]`)!.textContent).toContain('Works from')
    // Empty means any address, and the field says so.
    expect(worksFrom.value).toBe('')
    expect(byTestId('control-plane-api-key-allowed-source-ranges-meaning')!.textContent).toContain(
      'any address',
    )
    worksFrom.value = '203.0.113.7,\n 10.20.0.0/16\n'
    worksFrom.dispatchEvent(new Event('input'))
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'limited', allowed_source_ranges: ['203.0.113.7', '10.20.0.0/16'] }),
    )
    wrapper.unmount()
  })

  it('fills in the address the control plane saw, and removes the limit again', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'mine' }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('mine')
    const worksFrom = byTestId('control-plane-api-key-allowed-source-ranges') as HTMLTextAreaElement
    expect(byTestId('control-plane-api-key-own-address')!.textContent).toBe(REQUEST_SOURCE_ADDRESS)
    byTestId('control-plane-api-key-use-own-address')!.click()
    await settle()
    expect(worksFrom.value).toBe(REQUEST_SOURCE_ADDRESS)

    byTestId('control-plane-api-key-remove-address-limit')!.click()
    await settle()
    expect(worksFrom.value).toBe('')

    byTestId('control-plane-api-key-use-own-address')!.click()
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()
    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'mine', allowed_source_ranges: [REQUEST_SOURCE_ADDRESS] }),
    )
    wrapper.unmount()
  })

  it('keeps the own-address control drawn, disabled with the reason, when the control plane cannot tell the address', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({
      ...listed([controlPlaneApiKeyFixture()]),
      request_source_address: null,
    })
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('mine')
    expect((byTestId('control-plane-api-key-use-own-address') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('control-plane-api-key-own-address-not-known')!.getAttribute('aria-label')).toContain(
      'could not tell',
    )
    wrapper.unmount()
  })

  it('shows the control plane\'s refusal of an address and keeps the dialog filled', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockRejectedValue(
      refusal(422, 'The control plane API key was not created.\nCause: ___probe___ 0.0.0.0/0 holds every address\nFix: 1. Remove the limit instead.'),
    )
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('everywhere')
    const worksFrom = byTestId('control-plane-api-key-allowed-source-ranges') as HTMLTextAreaElement
    worksFrom.value = '0.0.0.0/0'
    worksFrom.dispatchEvent(new Event('input'))
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    // The entry goes to the control plane as typed; its refusal is what the person reads.
    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'everywhere', allowed_source_ranges: ['0.0.0.0/0'] }),
    )
    expect(byTestId('control-plane-api-key-error')!.textContent).toContain(
      'Cause: ___probe___ 0.0.0.0/0 holds every address',
    )
    expect((byTestId('control-plane-api-key-allowed-source-ranges') as HTMLTextAreaElement).value).toBe('0.0.0.0/0')
    wrapper.unmount()
  })
})

describe('the explanations of the create dialog', () => {
  it('draws labels and controls only, with each explanation on the info icon beside its label', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('reader')
    const createForm = byTestId('control-plane-api-key-name-input')!.closest('form')!

    // Every field is named by its label.
    for (const [testId, label] of [
      ['control-plane-api-key-name-input', 'Name'],
      ['control-plane-api-key-lifetime', 'Expires after'],
      ['control-plane-api-key-store-secret-value', 'Store API key value'],
    ] as const) {
      const field = byTestId(testId)!
      expect(document.body.querySelector(`label[for="${field.id}"]`)!.textContent!.trim(), testId).toBe(label)
    }
    await expectExplanation(
      'control-plane-api-key-lifetime-info',
      'About Expires after',
      ['The key stops working on that day; a key that never expires works until it is revoked.'],
      createForm,
    )
    await expectExplanation(
      'control-plane-api-key-allowed-source-ranges-info',
      'About Works from',
      ['Network addresses or ranges, one per line or separated by commas.'],
      createForm,
    )
    await expectExplanation(
      'control-plane-api-key-scope-choices-info',
      'About May do',
      ['Custom scope: only the permissions you tick under Show permissions.'],
      createForm,
    )
    await expectExplanation(
      'control-plane-api-key-store-secret-value-info',
      'About Store API key value',
      ['Keep an encrypted copy so a control plane agent can act with this key', 'Revoking the key clears the copy.'],
      createForm,
    )
    // That the key is shown one time stays in view.
    expect(document.body.textContent).toContain('It is shown once, when it is created')
    wrapper.unmount()
  })
})

describe('the Read only choice of the create dialog', () => {
  it('ticks exactly the permissions the control plane names, and they stay editable', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'reader', scopes: ['alerts:read'] }),
      key: CONTROL_PLANE_API_KEY,
      key_second_half: null,
    })
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('reader')
    const checkbox = (permission: string) =>
      byTestId(`control-plane-api-key-scope-${permission}`) as HTMLInputElement

    byTestId('control-plane-api-key-scope-read-only')!.click()
    await settle()
    await openPermissions()
    expect(checkbox('alerts:read').checked).toBe(true)
    expect(checkbox('metrics:read').checked).toBe(true)
    expect(checkbox('models:write').checked).toBe(false)
    expect(checkbox('alerts:read').disabled).toBe(false)

    // A tick changed afterwards: the other ticks stay, the choice is the chosen ones.
    checkbox('metrics:read').click()
    await settle()
    expect((byTestId('control-plane-api-key-scope-chosen') as HTMLInputElement).checked).toBe(true)
    expect((byTestId('control-plane-api-key-scope-read-only') as HTMLInputElement).checked).toBe(false)
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith(
      createRequest({ name: 'reader', scopes: ['alerts:read'] }),
    )
    wrapper.unmount()
  })
})

describe('an answer of the create dialog without a key', () => {
  it('says so in the dialog instead of showing an empty key', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'halved' }),
      key: null,
      key_second_half: 'K7QF2MXD9P',
    })
    const wrapper = mountPage()
    await settle()
    await openCreateDialogNamed('halved')
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(byTestId('control-plane-api-key-created-key')).toBeNull()
    expect(byTestId('control-plane-api-key-error')!.textContent).toContain('answered no key value')
    wrapper.unmount()
  })
})
