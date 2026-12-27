import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import ConfigPage from '@/pages/ConfigPage.vue'

// Every request stays in flight: this file pins what the page is made of, not
// what any section loads.
vi.mock('axios', () => ({
  default: {
    get: vi.fn(() => new Promise(() => {})),
    put: vi.fn(() => new Promise(() => {})),
    post: vi.fn(() => new Promise(() => {})),
  },
}))

const route = reactive<{ params: Record<string, string>; query: Record<string, string>; hash: string }>({
  params: {},
  query: {},
  hash: '',
})
type Target = { params?: Record<string, string>; query?: Record<string, string>; hash?: string }
const navigate = (to: Target) => {
  route.params = to.params ?? {}
  route.query = to.query ?? {}
  route.hash = to.hash ?? ''
}
const replace = vi.fn(async (to: Target) => navigate(to))
const push = vi.fn(async (to: Target) => navigate(to))
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => route,
  useRouter: () => ({ replace, push }),
}))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ can: () => true }) }))

const CARD_STUBS = {
  RouterLink: { props: ['to'], template: '<a><slot /></a>' },
  ApiAddressesCard: { template: '<div data-testid="card-api-addresses" />' },
  InferenceNodeEndpointsCard: { template: '<div data-testid="card-inference-node-endpoints" />' },
  OutboundProxyCard: { template: '<div data-testid="card-outbound-proxy" />' },
  ReplicaRemovalSettingsCard: { template: '<div data-testid="card-replica-removal" />' },
  ApiGatewayRetrySettingsCard: { template: '<div data-testid="card-api-gateway-retries" />' },
  ErrorReportSettingsCard: { template: '<div data-testid="card-error-reports" />' },
  ErrorTracePolicyCard: { template: '<div data-testid="card-error-trace-policy" />' },
  ControlPlaneSoftwareUpdateCard: { template: '<div data-testid="card-control-plane-software" />' },
  ModelCatalogsSettings: { template: '<div data-testid="catalogs-settings" />' },
  EnvFilesSettings: { template: '<div data-testid="env-files-settings" />' },
  TestRequestFailureSettingsCard: { template: '<div data-testid="card-test-request-failures" />' },
  BetaFeaturesCard: { template: '<div data-testid="card-beta-features" />' },
  UsersCard: { template: '<div data-testid="card-users" />' },
  SingleSignOnCard: { template: '<div data-testid="card-sign-in" />' },
  CertificatesCard: { template: '<div id="certificates" data-testid="card-certificates" />' },
}

function mountPage() {
  return mount(ConfigPage, { attachTo: document.body, global: { stubs: CARD_STUBS } })
}

afterEach(() => {
  document.body.innerHTML = ''
  route.params = {}
  route.query = {}
  route.hash = ''
  replace.mockClear()
  push.mockClear()
})

describe('ConfigPage', () => {
  it('no longer shows the inference nodes\' data directories (they live on each server card)', () => {
    const wrapper = mountPage()
    expect(wrapper.text()).toContain('Configuration')
    expect(wrapper.text()).not.toContain('Data directories')
    expect(wrapper.text()).not.toContain('Data directory')
    expect(wrapper.find('[data-inference-node-directories]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('groups the settings into tabs and opens General by default', () => {
    const wrapper = mountPage()
    expect(wrapper.findAll('[data-testid^="config-tab-"][role="tab"]').map(tab => tab.text())).toEqual([
      'General', 'Access', 'Network', 'Security', 'Catalogs', 'Providers', 'Env files', 'Diagnostics',
      'Beta features',
    ])
    const general = wrapper.get('[data-testid="config-tab-panel-general"]')
    expect(general.text()).toContain('License Key')
    // The key is optional: the card says so and says what public models need.
    expect(general.get('[data-testid="license-key-purpose"]').text()).toContain(
      'Public models download without a license key',
    )
    // The control plane's software moved to the Updates page.
    expect(general.find('[data-testid="card-control-plane-software"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="card-users"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it.each([
    ['access', ['card-users', 'card-sign-in']],
    ['network', ['card-api-addresses', 'card-inference-node-endpoints', 'card-outbound-proxy']],
    ['catalogs', ['catalogs-settings']],
    ['env-files', ['env-files-settings']],
    ['security', ['card-certificates']],
    ['diagnostics', ['card-error-reports', 'card-test-request-failures', 'card-error-trace-policy']],
    ['beta-features', ['card-beta-features']],
  ])('opens the %s tab the URL names, with its cards', async (tab, cards) => {
    route.params = { tab }
    const wrapper = mountPage()
    await flushPromises()
    for (const card of cards) {
      expect(wrapper.find(`[data-testid="config-tab-panel-${tab}"] [data-testid="${card}"]`).exists()).toBe(true)
    }
    wrapper.unmount()
  })

  it('switches this browser\'s theme from the Appearance card on the General tab', async () => {
    document.documentElement.classList.remove('dark')
    const wrapper = mountPage()
    const card = wrapper.get('[data-testid="config-tab-panel-general"] [data-testid="card-appearance"]')
    expect(card.text()).toContain('Applies to this browser only.')
    const toggle = card.get('[data-testid="appearance-dark-mode"]')
    expect(toggle.attributes('aria-checked')).toBe('false')
    await toggle.trigger('click')
    await flushPromises()
    expect(document.documentElement.classList.contains('dark')).toBe(true)
    expect(localStorage.getItem('theme')).toBe('dark')
    expect(card.get('[data-testid="appearance-dark-mode"]').attributes('aria-checked')).toBe('true')
    await card.get('[data-testid="appearance-dark-mode"]').trigger('click')
    await flushPromises()
    expect(document.documentElement.classList.contains('dark')).toBe(false)
    wrapper.unmount()
  })

  it('keeps the picked tab in the path, /config/<tab>, one history entry each', async () => {
    const wrapper = mountPage()
    wrapper.get('[data-testid="config-tab-security"]').element.dispatchEvent(
      new MouseEvent('mousedown', { bubbles: true, button: 0 }),
    )
    await flushPromises()
    expect(push).toHaveBeenLastCalledWith({ name: 'config', params: { tab: 'security' }, query: {} })
    wrapper.unmount()
  })

  it('opens the tab holding a #section deep link', async () => {
    route.hash = '#certificates'
    const wrapper = mountPage()
    await flushPromises()
    expect(route.params).toEqual({ tab: 'security' })
    expect(wrapper.find('[data-testid="card-certificates"]').exists()).toBe(true)
    wrapper.unmount()
  })
})
