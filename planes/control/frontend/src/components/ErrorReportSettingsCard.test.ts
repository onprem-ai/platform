import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import axios from 'axios'
import ErrorReportSettingsCard from '@/components/ErrorReportSettingsCard.vue'

vi.mock('axios', () => ({ default: { get: vi.fn(), put: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const EMPTY_SETTINGS = {
  error_report_package_cap_bytes: null,
  inference_node_error_report_package_directory: null,
  inference_node_error_report_package_cap_bytes: null,
}

function mountCard() {
  return mount(ErrorReportSettingsCard, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

beforeEach(() => {
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: EMPTY_SETTINGS })
  vi.mocked(axios.put).mockReset().mockResolvedValue({ data: EMPTY_SETTINGS })
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('ErrorReportSettingsCard', () => {
  it('loads the settings and shows the defaults as placeholders, not as values', async () => {
    const wrapper = mountCard()
    await settle()
    expect(axios.get).toHaveBeenCalledWith('/api/config/error-reports')
    expect(wrapper.find('[data-testid="error-report-package-directory"]').exists()).toBe(false)
    expect(
      wrapper.get('[data-testid="error-report-package-cap-gib"]').attributes('placeholder'),
    ).toBe('2')
    expect(wrapper.text()).toContain('Empty means the default, 2 GiB')
    expect(wrapper.text()).not.toContain('GB')
  })

  it('shows a stored cap in GiB', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: {
        ...EMPTY_SETTINGS,
        error_report_package_cap_bytes: 4 * 1024 ** 3,
        inference_node_error_report_package_directory: '/srv/onprem/error-reports',
      },
    })
    const wrapper = mountCard()
    await settle()
    expect(
      (wrapper.get('[data-testid="error-report-package-cap-gib"]').element as HTMLInputElement)
        .value,
    ).toBe('4')
    expect(
      (wrapper.get('[data-testid="inference-node-error-report-package-directory"]')
        .element as HTMLInputElement).value,
    ).toBe('/srv/onprem/error-reports')
  })

  it('saves what the operator typed, in bytes', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="error-report-package-cap-gib"]').setValue('4')
    await wrapper.get('[data-testid="inference-node-error-report-package-cap-gib"]').setValue('8')
    await wrapper.get('[data-testid="save-error-report-settings"]').trigger('click')
    await settle()
    expect(axios.put).toHaveBeenCalledWith('/api/config/error-reports', {
      error_report_package_cap_bytes: 4 * 1024 ** 3,
      inference_node_error_report_package_directory: null,
      inference_node_error_report_package_cap_bytes: 8 * 1024 ** 3,
    })
  })

  it('sends null for a field the operator emptied, so the default comes back', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: { ...EMPTY_SETTINGS, inference_node_error_report_package_directory: '/srv/old' },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="inference-node-error-report-package-directory"]').setValue('')
    await wrapper.get('[data-testid="save-error-report-settings"]').trigger('click')
    await settle()
    expect(vi.mocked(axios.put).mock.calls[0][1]).toMatchObject({
      inference_node_error_report_package_directory: null,
    })
  })

  it('refuses a cap that is not a whole positive number of GiB, and says why', async () => {
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="error-report-package-cap-gib"]').setValue('2.5')
    await wrapper.get('[data-testid="save-error-report-settings"]').trigger('click')
    await settle()
    expect(axios.put).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="error-report-settings-error"]').text()).toBe(
      'Maximum package storage must be a whole positive number of GiB, or empty for the default.',
    )
  })

  it('renders the control plane sentence inline when the save is refused', async () => {
    vi.mocked(axios.put).mockRejectedValue({
      response: { status: 422, data: { detail: '/srv/onprem is not writable by the control plane' } },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="save-error-report-settings"]').trigger('click')
    await settle()
    expect(wrapper.get('[data-testid="error-report-settings-error"]').text()).toBe(
      '/srv/onprem is not writable by the control plane',
    )
  })

  it('names the error report a refused save wrote, with a link that opens it', async () => {
    vi.mocked(axios.put).mockRejectedValue({
      response: {
        status: 409,
        data: {
          detail: 'The settings could not be stored.',
          error_report_id: '___probe___-report',
        },
      },
    })
    const wrapper = mountCard()
    await settle()
    await wrapper.get('[data-testid="save-error-report-settings"]').trigger('click')
    await settle()
    const shown = wrapper.get('[data-testid="error-report-settings-error"]')
    expect(shown.get('[data-testid="api-failure-message"]').text()).toBe(
      'The settings could not be stored.',
    )
    expect(shown.text()).toContain('Error report ___probe___-report')
    const link = shown.getComponent(RouterLinkStub)
    expect(link.props('to')).toBe('/error-reports/___probe___-report')
    expect(link.text()).toBe('Open error report')
  })

  it('disables Save and explains why when the settings failed to load, without discarding the reason', async () => {
    const detail = 'gpu-host-01 is not connected to the control plane'
    vi.mocked(axios.get).mockRejectedValue({
      response: { status: 409, data: { detail } },
    })
    const wrapper = mountCard()
    await settle()
    expect(wrapper.get('[data-testid="error-report-settings-error"]').text()).toBe(detail)
    const saveButton = wrapper.get('[data-testid="save-error-report-settings"]')
    expect(saveButton.attributes('disabled')).toBeDefined()
    expect(wrapper.text()).toContain(
      'could not be loaded, so saving is disabled to avoid overwriting them',
    )
    await saveButton.trigger('click')
    await settle()
    expect(axios.put).not.toHaveBeenCalled()
  })
})
