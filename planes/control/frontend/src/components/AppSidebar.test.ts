import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h } from 'vue'
import { TooltipProvider } from '@/components/ui/tooltip'
import { SidebarProvider } from '@/components/ui/sidebar'
import AppSidebar from '@/components/AppSidebar.vue'
import { changeOwnPassword } from '@/utils/userCommands'

// The navigation menu: the pages in their groups, the account as the last item of
// Administration, and no section of its own at the bottom.
const logout = vi.fn()
const fetchUser = vi.fn()
// Deliberately not a sentence the menu could compose: it must show the control plane's.
const SINGLE_SIGN_ON_REASON = '___probe___ the identity provider keeps the password'
const authUser = {
  username: '___probe___-admin',
  has_password: true,
  change_own_password_unavailable_reason: null as string | null,
}
vi.mock('@/stores', () => ({
  useAuthStore: () => ({ user: authUser, accountManagementUrl: null, logout, fetchUser }),
}))
vi.mock('@/utils/userCommands', () => ({ changeOwnPassword: vi.fn() }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock('@/composables/useControlPlaneFacts', () => ({
  useControlPlaneFacts: () => ({ featureEnabled: () => false }),
}))
vi.mock('@/components/ControlPlaneVersion.vue', () => ({ default: { template: '<span />' } }))
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => ({ name: 'home', path: '/home' }),
  useRouter: () => ({ resolve: () => ({ path: '/x' }) }),
  RouterLink: { props: ['to'], template: '<a><slot /></a>' },
}))

let wrapper: VueWrapper | null = null
afterEach(() => {
  authUser.has_password = true
  authUser.change_own_password_unavailable_reason = null
  vi.mocked(changeOwnPassword).mockReset()
  fetchUser.mockReset()
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

function mountSidebar(): VueWrapper {
  const Shell = defineComponent(() => () =>
    h(TooltipProvider, () =>
      h(SidebarProvider, { open: true }, () =>
        h(AppSidebar, { alertBadge: null, alertBadgeClass: '', alertBadgeTitle: '' }),
      ),
    ),
  )
  wrapper = mount(Shell, { attachTo: document.body })
  return wrapper
}

describe('AppSidebar', () => {
  it('lists Deployments below Models and Servers immediately before Playground in Platform', () => {
    const platform = mountSidebar().get('[data-sidebar="group"]')
    const items = platform.findAll('[data-sidebar="menu-button"]').map(item => item.text())
    expect(items).toEqual(['Models', 'Deployments', 'API Access', 'Servers', 'Playground'])
  })

  it('lists User as the last item of Administration, and keeps nothing at the bottom', () => {
    const sidebar = mountSidebar()
    const groups = sidebar.findAll('[data-sidebar="group"]')
    const administration = groups.find((group) => group.text().startsWith('Administration'))!
    const items = administration.findAll('[data-sidebar="menu-button"]').map((item) => item.text())
    expect(items[0]).toBe('MCP')
    expect(items.at(-1)).toBe('User')
    expect(sidebar.find('[data-sidebar="footer"]').exists()).toBe(false)
    expect(sidebar.text()).not.toContain('Dark mode')
    expect(sidebar.text()).not.toContain('Collapse menu')
  })

  it('opens the account menu from User, with Logout', async () => {
    const sidebar = mountSidebar()
    // Opened from the keyboard: the test DOM has no PointerEvent for the pointer path.
    await sidebar.get('[data-testid="sidebar-user"]').trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(document.body.textContent).toContain('___probe___-admin')
    expect(document.body.textContent).toContain('Logout')
  })

  it('offers Change my password beside Logout, and changes it with the current password', async () => {
    vi.mocked(changeOwnPassword).mockResolvedValue({
      user_id: 'user-1',
      username: '___probe___-admin',
      password_changed_at: '2026-11-05T09:00:00Z',
    })
    const sidebar = await openAccountMenu()
    const item = document.body.querySelector<HTMLElement>('[data-testid="user-menu-change-password"]')!
    expect(item.hasAttribute('data-disabled')).toBe(false)
    item.click()
    await flushPromises()

    fill('password-dialog-current', '___probe___-old-password')
    fill('password-dialog-new', '___probe___-new-password')
    fill('password-dialog-confirmation', '___probe___-new-password')
    await submitDialog()

    expect(changeOwnPassword).toHaveBeenCalledWith('___probe___-old-password', '___probe___-new-password')
    expect(fetchUser).toHaveBeenCalled()
    expect(sidebar.exists()).toBe(true)
  })

  it('asks for no current password when the account has none yet', async () => {
    authUser.has_password = false
    vi.mocked(changeOwnPassword).mockResolvedValue({
      user_id: 'user-1',
      username: '___probe___-admin',
      password_changed_at: '2026-11-05T09:00:00Z',
    })
    await openAccountMenu()
    document.body.querySelector<HTMLElement>('[data-testid="user-menu-change-password"]')!.click()
    await flushPromises()

    expect(document.body.querySelector('[data-testid="password-dialog-current"]')).toBeNull()
    fill('password-dialog-new', '___probe___-new-password')
    fill('password-dialog-confirmation', '___probe___-new-password')
    await submitDialog()

    expect(changeOwnPassword).toHaveBeenCalledWith(null, '___probe___-new-password')
  })

  it('sends nothing when the two new passwords differ', async () => {
    await openAccountMenu()
    document.body.querySelector<HTMLElement>('[data-testid="user-menu-change-password"]')!.click()
    await flushPromises()

    fill('password-dialog-current', '___probe___-old-password')
    fill('password-dialog-new', '___probe___-new-password')
    fill('password-dialog-confirmation', '___probe___-other-password')
    await submitDialog()

    expect(changeOwnPassword).not.toHaveBeenCalled()
    expect(document.body.querySelector('[data-testid="password-dialog-mismatch"]')).not.toBeNull()
  })

  it('shows the control plane refusal in the dialog, with its error report', async () => {
    vi.mocked(changeOwnPassword).mockRejectedValue({
      isAxiosError: true,
      response: {
        status: 409,
        data: { detail: '___probe___ refusal from the control plane', error_report_id: '___probe___-report' },
      },
    })
    await openAccountMenu()
    document.body.querySelector<HTMLElement>('[data-testid="user-menu-change-password"]')!.click()
    await flushPromises()

    fill('password-dialog-current', '___probe___-old-password')
    fill('password-dialog-new', '___probe___-new-password')
    fill('password-dialog-confirmation', '___probe___-new-password')
    await submitDialog()

    const failure = document.body.querySelector('[data-testid="password-dialog-error"]')!
    expect(failure.textContent).toContain('___probe___ refusal from the control plane')
    expect(failure.textContent).toContain('___probe___-report')
  })

  it('keeps Change my password drawn for a single sign-on account, disabled with the reason', async () => {
    authUser.change_own_password_unavailable_reason = SINGLE_SIGN_ON_REASON
    await openAccountMenu()

    const item = document.body.querySelector<HTMLElement>('[data-testid="user-menu-change-password"]')!
    expect(item.hasAttribute('data-disabled')).toBe(true)
    expect(
      document.body
        .querySelector('[data-testid="user-menu-change-password-reason"]')!
        .getAttribute('aria-label'),
    ).toBe(SINGLE_SIGN_ON_REASON)
  })
})

async function openAccountMenu(): Promise<VueWrapper> {
  const sidebar = mountSidebar()
  await sidebar.get('[data-testid="sidebar-user"]').trigger('keydown', { key: 'Enter' })
  await flushPromises()
  return sidebar
}

function fill(testId: string, value: string): void {
  const input = document.body.querySelector<HTMLInputElement>(`[data-testid="${testId}"]`)!
  input.value = value
  input.dispatchEvent(new Event('input'))
}

async function submitDialog(): Promise<void> {
  // The input sends its value on the next tick, as it does for a person typing.
  await flushPromises()
  document.body
    .querySelector<HTMLFormElement>('[data-testid="password-dialog-form"]')!
    .dispatchEvent(new Event('submit', { cancelable: true }))
  await flushPromises()
}
