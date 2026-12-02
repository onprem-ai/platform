import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import NotificationsPage from '@/pages/NotificationsPage.vue'
import {
  getAlertNotificationsConfig,
  revealAlertNotificationsSecrets,
  updateAlertNotificationsConfig,
  type AlertNotificationsConfigView,
} from '@/utils/alertNotificationCommands'

const ADMINISTRATOR_PERMISSIONS = [
  'settings:read',
  'settings:write',
  'alert-notification-secrets:reveal',
]
const auth = reactive({
  permissions: [...ADMINISTRATOR_PERMISSIONS],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
})

vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))
vi.mock('vue-router', () => ({ RouterLink: { template: '<a><slot /></a>' } }))
vi.mock('@/components/CodeEditor.vue', () => ({
  default: {
    props: ['modelValue', 'readonly', 'language'],
    template: '<textarea :value="modelValue" :data-readonly="readonly" :data-language="language" />',
  },
}))
vi.mock('@/utils/alertNotificationCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/alertNotificationCommands')>()),
  getAlertNotificationsConfig: vi.fn(),
  updateAlertNotificationsConfig: vi.fn(),
  getAlertNotificationsTemplates: vi.fn(),
  updateAlertNotificationsTemplates: vi.fn(),
  revealAlertNotificationsSecrets: vi.fn(),
  updateAlertNotificationsSecrets: vi.fn(),
  sendTestNotification: vi.fn(),
}))

const DEFAULT_CONFIG = 'route:\n  receiver: blackhole\nreceivers:\n  - name: blackhole\n'

function configFixture(overrides: Partial<AlertNotificationsConfigView> = {}): AlertNotificationsConfigView {
  return {
    alertmanager_config: null,
    default_alertmanager_config: DEFAULT_CONFIG,
    alertmanager_config_sha256: null,
    referenced_variable_names: [],
    defined_variable_names: [],
    unused_variable_names: [],
    notification_configured: false,
    secrets_note: 'Write each secret under Edit secrets.',
    applied: true,
    not_applied_reason: null,
    error_report_id: null,
    ...overrides,
  }
}

const mountPage = () =>
  mount(NotificationsPage, {
    global: { stubs: { Teleport: true } },
  })

describe('NotificationsPage', () => {
  beforeEach(() => {
    auth.permissions = [...ADMINISTRATOR_PERMISSIONS]
    vi.mocked(getAlertNotificationsConfig).mockReset()
    vi.mocked(updateAlertNotificationsConfig).mockReset()
    vi.mocked(revealAlertNotificationsSecrets).mockReset()
  })
  afterEach(() => vi.restoreAllMocks())

  it('shows a spinner, never a value, until the control plane answers', async () => {
    vi.mocked(getAlertNotificationsConfig).mockReturnValue(new Promise(() => {}))
    const page = mountPage()
    await flushPromises()
    expect(page.find('[data-testid="notifications-applied"] .animate-spin').exists()).toBe(true)
    expect(page.find('[data-testid="notifications-applied-badge"]').exists()).toBe(false)
    expect(page.find('[data-testid="notifications-config-editor"]').exists()).toBe(false)
    expect(page.find('[data-testid="notifications-default-badge"]').exists()).toBe(false)
  })

  it('opens on the shipped default, marked as such, with the test disabled and its reason', async () => {
    vi.mocked(getAlertNotificationsConfig).mockResolvedValue(configFixture())
    const page = mountPage()
    await flushPromises()
    expect((page.find('[data-testid="notifications-config-editor"]').element as HTMLTextAreaElement).value).toBe(DEFAULT_CONFIG)
    expect(page.find('[data-testid="notifications-default-badge"]').exists()).toBe(true)
    expect(page.find('[data-testid="notifications-applied-badge"]').text()).toBe('Applied')
    expect(page.find('[data-testid="notifications-send-test"]').attributes('disabled')).toBeDefined()
    expect(page.find('[data-testid="notifications-send-test-why"]').exists()).toBe(true)
    expect(page.find('[data-testid="notifications-reset-default"]').attributes('disabled')).toBeDefined()
  })

  it('draws every action for a reader, disabled with its reason, and the editor read-only', async () => {
    auth.permissions = ['settings:read']
    vi.mocked(getAlertNotificationsConfig).mockResolvedValue(configFixture({ notification_configured: true }))
    const page = mountPage()
    await flushPromises()
    for (const action of ['send-test', 'edit-templates', 'edit-secrets', 'save']) {
      const button = page.find(`[data-testid="notifications-${action}"]`)
      expect(button.exists(), action).toBe(true)
      expect(button.attributes('disabled'), action).toBeDefined()
    }
    for (const reason of ['send-test-why', 'edit-templates-why', 'edit-secrets-why', 'save-why']) {
      expect(page.find(`[data-testid="notifications-${reason}"]`).exists(), reason).toBe(true)
    }
    expect(page.find('[data-testid="notifications-config-editor"]').attributes('data-readonly')).toBe('true')
  })

  it('shows why a stored configuration is not applied, with its error report', async () => {
    vi.mocked(getAlertNotificationsConfig).mockResolvedValue(
      configFixture({
        alertmanager_config: 'route: {}',
        alertmanager_config_sha256: 'a'.repeat(64),
        applied: false,
        not_applied_reason: 'This is a defect.',
        error_report_id: 'error-report-1',
      }),
    )
    const page = mountPage()
    await flushPromises()
    expect(page.find('[data-testid="notifications-applied-badge"]').text()).toBe('Not applied')
    expect(page.find('[data-testid="notifications-error-report"]').text()).toContain('error-report-1')
  })

  it('saves with the SHA-256 it started from, and shows a refusal with its reason', async () => {
    vi.mocked(getAlertNotificationsConfig).mockResolvedValue(
      configFixture({ alertmanager_config: 'route: {}', alertmanager_config_sha256: 'b'.repeat(64) }),
    )
    vi.mocked(updateAlertNotificationsConfig).mockRejectedValue({
      isAxiosError: true,
      response: { status: 422, data: { detail: 'Alertmanager would not load this configuration: x.' } },
    })
    const page = mountPage()
    await flushPromises()
    await page.find('[data-testid="notifications-save"]').trigger('click')
    await flushPromises()
    expect(updateAlertNotificationsConfig).toHaveBeenCalledWith('route: {}', 'b'.repeat(64), false)
    expect(page.find('[data-testid="notifications-save-error"]').text()).toContain('would not load')
  })

  it('validates with a dry run', async () => {
    const config = configFixture({ alertmanager_config: 'route: {}', alertmanager_config_sha256: 'c'.repeat(64) })
    vi.mocked(getAlertNotificationsConfig).mockResolvedValue(config)
    vi.mocked(updateAlertNotificationsConfig).mockResolvedValue(config)
    const page = mountPage()
    await flushPromises()
    await page.find('[data-testid="notifications-validate"]').trigger('click')
    await flushPromises()
    expect(updateAlertNotificationsConfig).toHaveBeenCalledWith('route: {}', 'c'.repeat(64), true)
    expect(page.find('[data-testid="notifications-validated"]').exists()).toBe(true)
  })
})
