import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub } from '@vue/test-utils'
import OutboundProxyCard from '@/components/OutboundProxyCard.vue'
import {
  checkOutboundProxyDestinations,
  getOutboundProxy,
  type OutboundDestinationCheck,
  type OutboundProxyDestinationsCheck,
  type OutboundProxyView,
} from '@/utils/outboundProxyCommands'
import { showFailureToast } from '@/utils/error'
import { errorReportDetailPath } from '@/utils/errorReports'

vi.mock('@/utils/outboundProxyCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/outboundProxyCommands')>()),
  getOutboundProxy: vi.fn(),
  checkOutboundProxyDestinations: vi.fn(),
}))
vi.mock('@/utils/error', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/error')>()),
  showFailureToast: vi.fn(() => '___probe___'),
}))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
// The permissions the control plane computes for the Administrator role, as far as
// this card asks; an operator without them gets an empty list.
const ADMINISTRATOR_PERMISSIONS: string[] = ['settings:write']
const authState = {
  permissions: [...ADMINISTRATOR_PERMISSIONS],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
}
vi.mock('@/stores/auth', () => ({ useAuthStore: () => authState }))

// Not sentences the card could compose: the card must show the control plane's words.
const CHANGE_COMMAND =
  'sudo onprem-ai-ctl config apply'
// Ids the shape the control plane mints, unmistakably non-real (the shared test-UUID
// pattern), shown by their distinguishing part: the complete id is one hover or one
// copy away, the id is what an operator sends to support.
const LICENSE_SERVER_REPORT_ID = '9a8b7c6d-0000-4000-8000-00000000000b'
const CHECK_INSTANCE_ID = '0f1e2d3c-0000-4000-8000-00000000000a'
const LICENSE_SERVER_FAILURE = [
  '___probe___ The control plane could not reach the license server through the proxy.',
  'Cause:   ___probe___ the proxy requires a sign-in (407)',
  'Fix:     1. Add the proxy\'s user name and password: write HTTPS_PROXY=http://user:password@<host>:<port> in /etc/onprem-ai/control-plane/config.env',
  '         2. Run sudo onprem-ai-ctl config apply',
  `Report:  ${LICENSE_SERVER_REPORT_ID}`,
].join('\n')

function viewFixture(overrides: Partial<OutboundProxyView> = {}): OutboundProxyView {
  return {
    cp_backend_instance_id: CHECK_INSTANCE_ID,
    proxy_url: 'http://[REDACTED]@192.0.2.10:3128',
    proxy_exceptions: ['192.0.2.0/24', '.internal.example'],
    change_command: CHANGE_COMMAND,
    ...overrides,
  }
}

function destinationFixture(
  overrides: Partial<OutboundDestinationCheck> = {},
): OutboundDestinationCheck {
  return {
    destination: 'software-release-server',
    checked_url: 'https://___probe___-releases.example/releases',
    reachable: true,
    message:
      '___probe___ The software release server answered HTTP 200. The control plane reached it and verified its certificate.',
    error_report_id: null,
    ...overrides,
  }
}

function checkFixture(
  overrides: Partial<OutboundProxyDestinationsCheck> = {},
): OutboundProxyDestinationsCheck {
  return {
    cp_backend_instance_id: CHECK_INSTANCE_ID,
    through_proxy: true,
    destinations: [
      destinationFixture(),
      destinationFixture({
        destination: 'license-server',
        checked_url: 'https://___probe___-licenses.example/entitlements',
        reachable: false,
        message: LICENSE_SERVER_FAILURE,
        error_report_id: LICENSE_SERVER_REPORT_ID,
      }),
    ],
    ...overrides,
  }
}

async function mountCard() {
  const wrapper = mount(OutboundProxyCard, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
  await flushPromises()
  return wrapper
}

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector(`[data-testid="${testId}"]`)
}

beforeEach(() => {
  authState.permissions = [...ADMINISTRATOR_PERMISSIONS]
  vi.mocked(getOutboundProxy).mockResolvedValue(viewFixture())
})

afterEach(() => {
  document.body.innerHTML = ''
  vi.clearAllMocks()
})

describe('OutboundProxyCard', () => {
  it('draws the absence markers when no proxy and no exceptions are set', async () => {
    vi.mocked(getOutboundProxy).mockResolvedValue(
      viewFixture({ proxy_url: null, proxy_exceptions: [] }),
    )
    const wrapper = await mountCard()
    expect(byTestId('outbound-proxy-address')?.textContent).toBe(
      'No proxy: the control plane connects directly',
    )
    expect(byTestId('outbound-proxy-exceptions')?.textContent).toBe('No exceptions are saved.')
    // The change command stays drawn with its sentence, whatever the values say.
    expect(document.body.textContent).toContain("Change it on the control plane's machine:")
    expect(byTestId('outbound-proxy-change-command')?.textContent).toContain(CHANGE_COMMAND)
    wrapper.unmount()
  })

  it('shows the redacted address and the exceptions as the control plane gave them', async () => {
    const wrapper = await mountCard()
    expect(byTestId('outbound-proxy-address')?.textContent).toBe('http://[REDACTED]@192.0.2.10:3128')
    expect(byTestId('outbound-proxy-exceptions')?.textContent).toBe('192.0.2.0/24, .internal.example')
    wrapper.unmount()
  })

  it('shows each destination\'s check result, its message and its error report link', async () => {
    vi.mocked(checkOutboundProxyDestinations).mockResolvedValue(checkFixture())
    const wrapper = await mountCard()
    ;(byTestId('outbound-proxy-check') as HTMLButtonElement).click()
    await flushPromises()
    expect(checkOutboundProxyDestinations).toHaveBeenCalledOnce()
    expect(checkOutboundProxyDestinations).toHaveBeenCalledWith()
    expect(
      byTestId('outbound-proxy-check-result-software-release-server-reachable')?.textContent?.trim(),
    ).toBe('Reachable')
    expect(
      byTestId('outbound-proxy-check-result-license-server-reachable')?.textContent?.trim(),
    ).toBe('Not reachable')
    expect(byTestId('outbound-proxy-check-result-license-server')?.textContent).toContain(
      '___probe___ The control plane could not reach the license server',
    )
    // The message's Report line, and beside it the report line the card draws:
    // the short id linking to the report, the complete id one hover or copy away.
    expect(byTestId('outbound-proxy-check-result-license-server')?.textContent).toContain(
      `Report:  ${LICENSE_SERVER_REPORT_ID}`,
    )
    const report = byTestId('outbound-proxy-check-result-license-server-report')!
    expect(report.textContent).toContain('Error report ID:')
    const link = report.querySelector<HTMLElement>('[data-testid="short-uuid-link"]')!
    expect(link.textContent?.trim()).toBe('9a8b7c6d')
    expect(link.getAttribute('title')).toContain(LICENSE_SERVER_REPORT_ID)
    expect(link.getAttribute('title')).toContain('send it to support')
    expect(wrapper.getComponent(RouterLinkStub).props('to')).toBe(
      errorReportDetailPath(LICENSE_SERVER_REPORT_ID),
    )
    expect(
      report.querySelector('[data-testid="short-uuid-copy"]')!.getAttribute('aria-label'),
    ).toBe(`Copy ${LICENSE_SERVER_REPORT_ID}`)
    // A destination the check reached wrote no report: the line stays drawn, with
    // its absence marker and the reason.
    const successfulReport = byTestId('outbound-proxy-check-result-software-release-server-report')!
    expect(successfulReport.textContent).toContain('N/A')
    expect(successfulReport.querySelector('[data-testid="short-uuid-link"]')).toBeNull()
    // The instance that made the checks, named small under the results, its
    // complete id one hover or copy away.
    const instance = byTestId('outbound-proxy-check-instance')!
    expect(instance.textContent).toContain('control-plane backend instance')
    expect(instance.textContent).toContain('0f1e2d3c')
    expect(instance.textContent).not.toContain(CHECK_INSTANCE_ID)
    expect(
      instance.querySelector('[data-testid="short-uuid-copy"]')!.getAttribute('aria-label'),
    ).toBe(`Copy ${CHECK_INSTANCE_ID}`)
    wrapper.unmount()
  })

  it('keeps the last check result while the next one runs', async () => {
    vi.mocked(checkOutboundProxyDestinations).mockResolvedValueOnce(checkFixture())
    const wrapper = await mountCard()
    ;(byTestId('outbound-proxy-check') as HTMLButtonElement).click()
    await flushPromises()
    vi.mocked(checkOutboundProxyDestinations).mockReturnValue(new Promise(() => {}))
    ;(byTestId('outbound-proxy-check') as HTMLButtonElement).click()
    await flushPromises()
    expect((byTestId('outbound-proxy-check') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('outbound-proxy-check-result-license-server-reachable')?.textContent?.trim()).toBe(
      'Not reachable',
    )
    wrapper.unmount()
  })

  it('keeps the control plane\'s refusal of the check beside the button', async () => {
    vi.mocked(checkOutboundProxyDestinations).mockRejectedValue({
      isAxiosError: true,
      response: { status: 403, data: { detail: '___probe___ this account may not change settings' } },
    })
    const wrapper = await mountCard()
    ;(byTestId('outbound-proxy-check') as HTMLButtonElement).click()
    await flushPromises()
    expect(byTestId('outbound-proxy-check-error')?.textContent).toContain(
      '___probe___ this account may not change settings',
    )
    expect(showFailureToast).toHaveBeenCalledWith(
      'The connection check could not run',
      expect.objectContaining({ isAxiosError: true }),
    )
    wrapper.unmount()
  })

  it('draws the check for an operator, disabled with the reason', async () => {
    authState.permissions = []
    const wrapper = await mountCard()
    expect((byTestId('outbound-proxy-check') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('outbound-proxy-check-why')?.getAttribute('aria-label')).toContain(
      'settings:write',
    )
    expect(byTestId('outbound-proxy-check-why')?.getAttribute('aria-label')).toContain(
      'Configuration → Access → Users',
    )
    wrapper.unmount()
  })

  it('shows a spinner, never a value, until the control plane answered', async () => {
    let answer: (value: OutboundProxyView) => void = () => {}
    vi.mocked(getOutboundProxy).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mount(OutboundProxyCard, {
      attachTo: document.body,
      global: { stubs: { RouterLink: RouterLinkStub } },
    })
    await flushPromises()
    expect(byTestId('outbound-proxy-loading')).not.toBeNull()
    // No absence marker before the answer: none of these is a fact yet.
    expect(byTestId('outbound-proxy-address')).toBeNull()
    expect(byTestId('outbound-proxy-exceptions')).toBeNull()
    expect(byTestId('outbound-proxy-change-command')).toBeNull()
    answer(viewFixture())
    await flushPromises()
    expect(byTestId('outbound-proxy-loading')).toBeNull()
    expect(byTestId('outbound-proxy-address')?.textContent).toBe('http://[REDACTED]@192.0.2.10:3128')
    wrapper.unmount()
  })

  it('shows why the settings could not be read', async () => {
    vi.mocked(getOutboundProxy).mockRejectedValue({
      isAxiosError: true,
      response: { status: 500, data: { detail: '___probe___ the environment could not be read' } },
    })
    const wrapper = await mountCard()
    expect(byTestId('outbound-proxy-error')?.textContent).toContain(
      '___probe___ the environment could not be read',
    )
    expect(byTestId('outbound-proxy-address')).toBeNull()
    // The check does not need the read: the button stays drawn.
    expect((byTestId('outbound-proxy-check') as HTMLButtonElement).disabled).toBe(false)
    wrapper.unmount()
  })
})
