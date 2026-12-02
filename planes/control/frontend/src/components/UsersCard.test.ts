import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import UsersCard from '@/components/UsersCard.vue'
import {
  addUserRole,
  deactivateUser,
  listRoles,
  listUsers,
  reactivateUser,
  removeUserRole,
  setUserPassword,
  type RoleView,
  type UserView,
} from '@/utils/userCommands'
import { showFailureToast } from '@/utils/error'

// The test window (happy-dom) has no confirm(): each test that reaches a
// confirmation stubs it, and the stub is undone after the test
// (unstubGlobals in vitest.config.ts).
function stubConfirm() {
  const confirm = vi.fn<(message?: string) => boolean>()
  vi.stubGlobal('confirm', confirm)
  return confirm
}

vi.mock('@/utils/userCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/userCommands')>()),
  listUsers: vi.fn(),
  listRoles: vi.fn(),
  addUserRole: vi.fn(),
  removeUserRole: vi.fn(),
  deactivateUser: vi.fn(),
  reactivateUser: vi.fn(),
  setUserPassword: vi.fn(),
}))
vi.mock('@/utils/error', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/error')>()),
  showFailureToast: vi.fn(),
}))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

// Deliberately not a sentence the card could compose itself: the card must show the
// control plane's reason as it came.
const OWN_ACCOUNT_REASON = '___probe___ reason the control plane gave'
const SINGLE_SIGN_ON_REASON = '___probe___ roles come from the identity provider'

const ROLES: RoleView[] = [
  { role: 'administrator', display_name: 'Administrator', description: '___probe___ administrator description', permissions: ['users:write'] },
  { role: 'operator', display_name: 'Operator', description: '___probe___ operator description', permissions: [] },
  { role: 'viewer', display_name: 'Viewer', description: '___probe___ viewer description', permissions: [] },
  { role: 'error-report-submitter', display_name: 'Error report submitter', description: '___probe___ submitter description', permissions: [] },
]

function userFixture(overrides: Partial<UserView> = {}): UserView {
  return {
    user_id: 'user-1',
    username: 'alice',
    email: 'alice@example.invalid',
    account_kind: 'person',
    sign_in_kind: 'local',
    roles: ['operator'],
    roles_unavailable_reason: null,
    is_active: true,
    created_at: '2026-09-26T09:00:00Z',
    last_sign_in_at: '2026-09-30T09:00:00Z',
    active_control_plane_api_key_count: 2,
    deactivate_unavailable_reason: null,
    reactivate_unavailable_reason: 'This account is already active.',
    has_password: true,
    password_changed_at: null,
    set_password_unavailable_reason: null,
    ...overrides,
  }
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountCard() {
  return mount(UsersCard, {
    attachTo: document.body,
    global: {
      stubs: {
        RouterLink: RouterLinkStub,
        // The app's TooltipProvider lives in App.vue, outside this card.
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

/** Open an account's actions menu from the keyboard (jsdom has no PointerEvent). */
async function openActions(username: string): Promise<void> {
  byTestId(`user-actions-${username}`)!.dispatchEvent(
    new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }),
  )
  await settle()
}

beforeEach(() => {
  vi.mocked(listUsers).mockReset().mockResolvedValue([userFixture()])
  vi.mocked(listRoles).mockReset().mockResolvedValue(ROLES)
  vi.mocked(addUserRole).mockReset()
  vi.mocked(removeUserRole).mockReset()
  vi.mocked(deactivateUser).mockReset()
  vi.mocked(reactivateUser).mockReset()
  vi.mocked(setUserPassword).mockReset()
  vi.mocked(showFailureToast).mockReset()
})

afterEach(() => {
  vi.restoreAllMocks()
  document.body.innerHTML = ''
})

describe('UsersCard', () => {
  it('shows each account with how it signs in, its status, and its last sign-in', async () => {
    vi.mocked(listUsers).mockResolvedValue([
      userFixture({ sign_in_kind: 'oidc' }),
      userFixture({
        user_id: 'user-2',
        username: 'bob',
        email: null,
        is_active: false,
        last_sign_in_at: null,
      }),
      userFixture({
        user_id: 'user-3',
        username: 'ci-bot',
        email: null,
        account_kind: 'service-account',
        sign_in_kind: 'service-account',
      }),
    ])
    const wrapper = mountCard()
    await settle()

    expect(byTestId('user-kind-alice')!.textContent).toContain('Single sign-on')
    expect(byTestId('user-kind-bob')!.textContent).toContain('Password')
    expect(byTestId('user-kind-ci-bot')!.textContent).toContain('Service account')
    expect(byTestId('user-status-alice')!.textContent).toContain('active')
    expect(byTestId('user-status-bob')!.textContent).toContain('deactivated')
    // No value is drawn as the absence marker, never as a blank or a guess.
    expect(byTestId('user-last-sign-in-bob')!.textContent).toBe('N/A')
    expect(byTestId('user-row-bob')!.textContent).toContain('N/A')
    wrapper.unmount()
  })

  it('draws the table with an absence marker when there are no accounts', async () => {
    vi.mocked(listUsers).mockResolvedValue([])
    const wrapper = mountCard()
    await settle()
    expect(wrapper.find('table').exists()).toBe(true)
    expect(wrapper.text()).toContain('N/A')
    wrapper.unmount()
  })

  it('keeps both actions drawn and disables the unavailable one with the control plane reason', async () => {
    vi.mocked(listUsers).mockResolvedValue([
      userFixture({ deactivate_unavailable_reason: OWN_ACCOUNT_REASON }),
    ])
    const wrapper = mountCard()
    await settle()
    await openActions('alice')

    const deactivate = byTestId('deactivate-user-alice')!
    const reactivate = byTestId('reactivate-user-alice')!
    expect(deactivate.hasAttribute('data-disabled')).toBe(true)
    expect(deactivate.textContent).toContain(OWN_ACCOUNT_REASON)
    expect(reactivate.hasAttribute('data-disabled')).toBe(true)
    expect(reactivate.textContent).toContain('This account is already active.')
    wrapper.unmount()
  })

  it('names the API keys that stop working before deactivating, then reads the list again', async () => {
    const confirm = stubConfirm().mockReturnValue(true)
    vi.mocked(deactivateUser).mockResolvedValue(userFixture({ is_active: false }))
    const wrapper = mountCard()
    await settle()
    await openActions('alice')
    byTestId('deactivate-user-alice')!.click()
    await settle()

    expect(confirm.mock.calls[0]?.[0]).toContain('Its 2 control plane API keys stop working too.')
    expect(deactivateUser).toHaveBeenCalledWith('user-1')
    expect(listUsers).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('does nothing when the operator cancels the confirmation', async () => {
    stubConfirm().mockReturnValue(false)
    const wrapper = mountCard()
    await settle()
    await openActions('alice')
    byTestId('deactivate-user-alice')!.click()
    await settle()
    expect(deactivateUser).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('shows a refusal through the failure toast, which carries the error report', async () => {
    stubConfirm().mockReturnValue(true)
    const refusal = { response: { status: 409, data: { detail: 'refused', error_report_id: 'r-1' } } }
    vi.mocked(deactivateUser).mockRejectedValue(refusal)
    const wrapper = mountCard()
    await settle()
    await openActions('alice')
    byTestId('deactivate-user-alice')!.click()
    await settle()

    expect(showFailureToast).toHaveBeenCalledWith('alice was not deactivated', refusal)
    wrapper.unmount()
  })

  it('reactivates a deactivated account', async () => {
    vi.mocked(listUsers).mockResolvedValue([
      userFixture({
        is_active: false,
        deactivate_unavailable_reason: 'This account is already deactivated.',
        reactivate_unavailable_reason: null,
      }),
    ])
    vi.mocked(reactivateUser).mockResolvedValue(userFixture())
    const wrapper = mountCard()
    await settle()
    await openActions('alice')
    byTestId('reactivate-user-alice')!.click()
    await settle()
    expect(reactivateUser).toHaveBeenCalledWith('user-1')
    wrapper.unmount()
  })

  it('shows why the list could not be read', async () => {
    vi.mocked(listUsers).mockRejectedValue({
      response: { status: 403, data: { detail: 'Only an administrator can see the accounts.' } },
    })
    const wrapper = mountCard()
    await settle()
    expect(byTestId('users-load-error')!.textContent).toContain(
      'Only an administrator can see the accounts.',
    )
    // The refusal wrote no report, so none is named.
    expect(byTestId('api-failure-error-report')).toBeNull()
    wrapper.unmount()
  })

  it('names the error report a failed read wrote and links to it', async () => {
    vi.mocked(listUsers).mockRejectedValue({
      response: {
        status: 500,
        data: {
          detail: 'The accounts could not be read.',
          error_report_id: '___probe___-report',
        },
      },
    })
    const wrapper = mountCard()
    await settle()
    const shown = byTestId('users-load-error')!.textContent
    expect(shown).toContain('The accounts could not be read.')
    expect(shown).toContain('Error report ___probe___-report')
    const link = wrapper.getComponent(RouterLinkStub)
    expect(link.props('to')).toBe('/error-reports/___probe___-report')
    expect(link.text()).toBe('Open error report')
    wrapper.unmount()
  })

  it('lists the roles each account holds by their display names, in the order given', async () => {
    vi.mocked(listUsers).mockResolvedValue([
      userFixture({ roles: ['administrator', 'error-report-submitter'] }),
    ])
    const wrapper = mountCard()
    await settle()
    expect(byTestId('user-roles-alice')!.textContent!.trim()).toBe(
      'Administrator, Error report submitter',
    )
    wrapper.unmount()
  })

  it('shows a spinner in the Roles column until the roles are read, never a fallback', async () => {
    vi.mocked(listRoles).mockReturnValue(new Promise(() => {}))
    const wrapper = mountCard()
    await settle()
    const cell = byTestId('user-roles-alice')!
    expect(cell.querySelector('.animate-spin')).not.toBeNull()
    expect(cell.textContent!.trim()).toBe('')
    wrapper.unmount()
  })

  it('shows why the roles could not be read', async () => {
    vi.mocked(listRoles).mockRejectedValue({
      response: { status: 500, data: { detail: '___probe___ roles unreadable', error_report_id: 'r-2' } },
    })
    const wrapper = mountCard()
    await settle()
    expect(byTestId('roles-load-error')!.textContent).toContain('___probe___ roles unreadable')
    expect(byTestId('roles-load-error')!.textContent).toContain('Error report r-2')
    wrapper.unmount()
  })

  async function openRolesDialog(username: string): Promise<void> {
    await openActions(username)
    byTestId(`user-roles-action-${username}`)!.click()
    await settle()
  }

  it('lists every role with its description in the Roles dialog, Add for those not held and Remove for those held', async () => {
    const wrapper = mountCard()
    await settle()
    await openRolesDialog('alice')

    for (const role of ROLES) {
      const row = byTestId(`role-row-${role.role}`)!
      expect(row.textContent).toContain(role.display_name)
      expect(row.textContent).toContain(role.description)
    }
    expect(byTestId('remove-role-operator')).not.toBeNull()
    expect(byTestId('add-role-operator')).toBeNull()
    expect(byTestId('add-role-administrator')).not.toBeNull()
    expect(byTestId('remove-role-administrator')).toBeNull()
    wrapper.unmount()
  })

  it('adds a role and updates the row from the answer', async () => {
    const updated = userFixture({ roles: ['administrator', 'operator'] })
    vi.mocked(addUserRole).mockResolvedValue(updated)
    const wrapper = mountCard()
    await settle()
    await openRolesDialog('alice')
    // The list read after the command answers with the change too.
    vi.mocked(listUsers).mockResolvedValue([updated])
    byTestId('add-role-administrator')!.click()
    await settle()

    expect(addUserRole).toHaveBeenCalledWith('user-1', 'administrator')
    expect(removeUserRole).not.toHaveBeenCalled()
    expect(byTestId('user-roles-alice')!.textContent!.trim()).toBe('Administrator, Operator')
    // The dialog now offers Remove for the role just added.
    expect(byTestId('remove-role-administrator')).not.toBeNull()
    expect(byTestId('role-command-error')).toBeNull()
    wrapper.unmount()
  })

  it('removes a role and updates the row from the answer', async () => {
    vi.mocked(listUsers).mockResolvedValue([userFixture({ roles: ['operator', 'viewer'] })])
    const updated = userFixture({ roles: ['viewer'] })
    vi.mocked(removeUserRole).mockImplementation(async () => {
      vi.mocked(listUsers).mockResolvedValue([updated])
      return updated
    })
    const wrapper = mountCard()
    await settle()
    await openRolesDialog('alice')
    byTestId('remove-role-operator')!.click()
    await settle()

    expect(removeUserRole).toHaveBeenCalledWith('user-1', 'operator')
    expect(addUserRole).not.toHaveBeenCalled()
    expect(byTestId('user-roles-alice')!.textContent!.trim()).toBe('Viewer')
    expect(byTestId('add-role-operator')).not.toBeNull()
    wrapper.unmount()
  })

  it('shows the control plane refusal of a role change in the dialog, with its error report', async () => {
    vi.mocked(removeUserRole).mockRejectedValue({
      response: {
        status: 409,
        data: { detail: '___probe___ the only role cannot be removed', error_report_id: 'r-3' },
      },
    })
    const wrapper = mountCard()
    await settle()
    await openRolesDialog('alice')
    byTestId('remove-role-operator')!.click()
    await settle()

    const shown = byTestId('role-command-error')!.textContent
    expect(shown).toContain('___probe___ the only role cannot be removed')
    expect(shown).toContain('Error report r-3')
    // Nothing changed: the role is still held.
    expect(byTestId('remove-role-operator')).not.toBeNull()
    wrapper.unmount()
  })

  it('keeps Roles drawn for a single sign-on account, disabled with the control plane reason', async () => {
    vi.mocked(listUsers).mockResolvedValue([
      userFixture({ sign_in_kind: 'oidc', roles_unavailable_reason: SINGLE_SIGN_ON_REASON }),
    ])
    const wrapper = mountCard()
    await settle()
    await openActions('alice')

    const item = byTestId('user-roles-action-alice')!
    expect(item.hasAttribute('data-disabled')).toBe(true)
    expect(item.textContent).toContain(SINGLE_SIGN_ON_REASON)
    wrapper.unmount()
  })

  it('sets an account password from Set password and updates the row from the answer', async () => {
    vi.mocked(listUsers).mockResolvedValue([userFixture({ has_password: false })])
    vi.mocked(setUserPassword).mockResolvedValue(
      userFixture({ has_password: true, password_changed_at: '2026-11-05T09:00:00Z' }),
    )
    const wrapper = mountCard()
    await settle()
    await openActions('alice')
    byTestId('set-password-alice')!.click()
    await settle()

    // An administrator sets another account's password: no current password is asked.
    expect(byTestId('password-dialog-current')).toBeNull()
    fill('password-dialog-new', '___probe___-new-password')
    fill('password-dialog-confirmation', '___probe___-new-password')
    // The input sends its value on the next tick, as it does for a person typing.
    await settle()
    byTestId('password-dialog-form')!.dispatchEvent(new Event('submit', { cancelable: true }))
    await settle()

    expect(setUserPassword).toHaveBeenCalledWith('user-1', '___probe___-new-password')
    wrapper.unmount()
  })

  it('keeps Set password drawn and disabled with the control plane reason', async () => {
    vi.mocked(listUsers).mockResolvedValue([
      userFixture({ sign_in_kind: 'oidc', set_password_unavailable_reason: SINGLE_SIGN_ON_REASON }),
    ])
    const wrapper = mountCard()
    await settle()
    await openActions('alice')

    const item = byTestId('set-password-alice')!
    expect(item.hasAttribute('data-disabled')).toBe(true)
    expect(item.textContent).toContain(SINGLE_SIGN_ON_REASON)
    wrapper.unmount()
  })
})

function fill(testId: string, value: string): void {
  const input = byTestId(testId) as HTMLInputElement
  input.value = value
  input.dispatchEvent(new Event('input'))
}
