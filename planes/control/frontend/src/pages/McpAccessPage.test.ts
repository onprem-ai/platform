import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import { reactive } from 'vue'
import McpAccessPage from '@/pages/McpAccessPage.vue'
import {
  createControlPlaneApiKey,
  listControlPlaneApiKeys,
  revealControlPlaneApiKey,
  revokeControlPlaneApiKey,
  type ControlPlaneApiKeyView,
} from '@/utils/controlPlaneApiKeyCommands'
import { RouteNames } from '@/router/route-names'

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
}))

const CONTROL_PLANE_API_KEY = 'onprem-cp-___probe___secret-key'
const MCP_ENDPOINT_URL = 'http://control-plane.example:5173/mcp'
const MCP_FLAT_ENDPOINT_URL = 'http://control-plane.example:5173/mcp/flat'
const NAME_RULE = '___probe___ name rule from the control plane.'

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
function listed(controlPlaneApiKeys: ControlPlaneApiKeyView[]) {
  return {
    control_plane_api_keys: controlPlaneApiKeys,
    mcp_endpoint_url: MCP_ENDPOINT_URL,
    mcp_flat_endpoint_url: MCP_FLAT_ENDPOINT_URL,
    name_rule: NAME_RULE,
    lifetime_day_choices: [7, 30, 90, 365, null],
    default_lifetime_days: 30,
    permission_scope_choices: ['alerts:read', 'metrics:read'],
    privileged_scope_choices: [
      { permission: 'control-plane-api-keys:write', description: 'Create, list, show and revoke the account\'s control plane API keys' },
      { permission: 'users:write', description: 'Deactivate and reactivate accounts, and change their roles' },
    ],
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
  vi.mocked(listControlPlaneApiKeys).mockReset().mockResolvedValue({
    control_plane_api_keys: [controlPlaneApiKeyFixture()],
    mcp_endpoint_url: MCP_ENDPOINT_URL,
    mcp_flat_endpoint_url: MCP_FLAT_ENDPOINT_URL,
    name_rule: NAME_RULE,
    lifetime_day_choices: [7, 30, 90, 365, null],
    default_lifetime_days: 30,
    permission_scope_choices: ['alerts:read', 'metrics:read'],
    privileged_scope_choices: [],
  })
  vi.mocked(createControlPlaneApiKey).mockReset()
  vi.mocked(revokeControlPlaneApiKey).mockReset()
  vi.mocked(revealControlPlaneApiKey).mockReset()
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
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({
      control_plane_api_keys: [controlPlaneApiKeyFixture({ last_used_at: null })],
      mcp_endpoint_url: null,
      mcp_flat_endpoint_url: null,
      name_rule: NAME_RULE,
    lifetime_day_choices: [7, 30, 90, 365, null],
    default_lifetime_days: 30,
    permission_scope_choices: ['alerts:read', 'metrics:read'],
    privileged_scope_choices: [],
    })
    const wrapper = mountPage()
    await settle()
    expect(byTestId('control-plane-api-key-last-used-mcp')!.textContent).toBe('N/A')
    expect(byTestId('mcp-endpoint-url')!.textContent).toBe('N/A')
    expect(byTestId('copy-mcp-endpoint-url')!.hasAttribute('disabled')).toBe(true)
    wrapper.unmount()
  })

  it('draws a key provided to the deployment as its digest with N/A for its prefix', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({
      control_plane_api_keys: [controlPlaneApiKeyFixture({ key_prefix: null, expires_at: null })],
      mcp_endpoint_url: MCP_ENDPOINT_URL,
      mcp_flat_endpoint_url: MCP_FLAT_ENDPOINT_URL,
      name_rule: NAME_RULE,
      lifetime_day_choices: [7, 30, 90, 365, null],
      default_lifetime_days: 30,
      permission_scope_choices: ['alerts:read', 'metrics:read'],
      privileged_scope_choices: [],
    })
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
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({ ...second, key: CONTROL_PLANE_API_KEY })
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

    expect(createControlPlaneApiKey).toHaveBeenCalledWith('second', false, 30, ['all-of-account'])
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

    expect(createControlPlaneApiKey).toHaveBeenCalledWith('self-healing', true, 30, ['all-of-account'])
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
      params: { group: 'api-reference', page: 'control-plane-operations' },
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
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue({
      control_plane_api_keys: [
        controlPlaneApiKeyFixture({ secret_stored: true, secret_unavailable_reason: null }),
      ],
      mcp_endpoint_url: MCP_ENDPOINT_URL,
      mcp_flat_endpoint_url: MCP_FLAT_ENDPOINT_URL,
      name_rule: NAME_RULE,
    lifetime_day_choices: [7, 30, 90, 365, null],
    default_lifetime_days: 30,
    permission_scope_choices: ['alerts:read', 'metrics:read'],
    privileged_scope_choices: [],
    })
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
    expect(byTestId('control-plane-api-key-name-rule')!.textContent).toContain(NAME_RULE)
    const nameInput = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-name-input"]',
    )!
    nameInput.value = 'Bad Name'
    nameInput.dispatchEvent(new Event('input'))
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()
    // The name goes to the control plane as typed; its refusal is what the operator reads.
    expect(createControlPlaneApiKey).toHaveBeenCalledWith('Bad Name', false, 30, ['all-of-account'])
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
    expect(createControlPlaneApiKey).toHaveBeenCalledWith('never-ending', false, null, ['all-of-account'])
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
    // The account's permissions are offered, disabled while the key may do everything.
    const metrics = document.body.querySelector<HTMLInputElement>(
      '[data-testid="control-plane-api-key-scope-metrics:read"]',
    )!
    expect(metrics.disabled).toBe(true)
    // Privileged permissions are offered apart, never among the ordinary ones.
    expect(byTestId('control-plane-api-key-scope-users:write')).toBeNull()
    expect(byTestId('control-plane-api-key-privileged-scope-users:write')).not.toBeNull()
    byTestId('control-plane-api-key-scope-chosen')!.click()
    await settle()
    expect(metrics.disabled).toBe(false)
    metrics.click()
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith('reader', false, 30, ['metrics:read'])
    wrapper.unmount()
  })

  it('adds a privileged permission beside everything the roles allow', async () => {
    vi.mocked(listControlPlaneApiKeys).mockResolvedValue(listed([controlPlaneApiKeyFixture()]))
    vi.mocked(createControlPlaneApiKey).mockResolvedValue({
      ...controlPlaneApiKeyFixture({ name: 'provisioner', scopes: ['all-of-account', 'users:write'] }),
      key: CONTROL_PLANE_API_KEY,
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
    byTestId('control-plane-api-key-privileged-scope-users:write')!.click()
    await settle()
    byTestId('control-plane-api-key-submit')!.click()
    await settle()

    expect(createControlPlaneApiKey).toHaveBeenCalledWith('provisioner', false, 30, [
      'all-of-account',
      'users:write',
    ])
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

    expect(createControlPlaneApiKey).toHaveBeenCalledWith('grafana', false, 30, [
      'alerts:read',
      'prometheus:read',
    ])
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
