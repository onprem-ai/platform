import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import axios from 'axios'
import ControlPlaneSoftwareUpdateCard from '@/components/ControlPlaneSoftwareUpdateCard.vue'
import type { ControlPlaneSoftwareUpdateStatus } from '@/utils/controlPlaneUpdateCommands'
import { reloadPage } from '@/utils/loadPage'
import type { ControlPlaneMachineView } from '@/utils/softwareComponents'

vi.mock('@/utils/loadPage', () => ({ reloadPage: vi.fn(), loadPage: vi.fn() }))
vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn(), put: vi.fn() } }))

/** The update status answers each test sets on axios.get; the card's other read, the
 * system settings for the update channel, is answered here so they stay untouched. */
const statusGet = vi.fn()
/** The machines' own read; each test sets what it answers (null: never answers). */
let machinesAnswer: ControlPlaneMachineView[] | null = null
const SYSTEM_CONFIG = { timezone: 'Europe/Zurich', software_update_channel: 'stable' }
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn(), dismiss: vi.fn() } }))

const OFFER = {
  version: '3.3.0-rc.2',
  manifest_sha256: 'b'.repeat(64),
  suffix: 'rc',
  installed_version: '3.3.0-rc.1',
}

function status(overrides: Partial<ControlPlaneSoftwareUpdateStatus> = {}): ControlPlaneSoftwareUpdateStatus {
  return {
    installed_version: '3.3.0-rc.1',
    offered: OFFER,
    offer_unavailable_reason: null,
    update_unavailable_reason: null,
    in_progress: null,
    attempts: [],
    ...overrides,
  }
}

function machine(overrides: Partial<ControlPlaneMachineView> = {}): ControlPlaneMachineView {
  return {
    control_plane_node_id: 'cp-1',
    name: '___probe___-control',
    ip_address: '192.0.2.10',
    current_version: '3.3.0-rc.1',
    update_available: '3.3.0-rc.2',
    update_available_reason: null,
    status: null,
    status_message: null,
    update_unavailable_reason: null,
    update_step_reason: null,
    ...overrides,
  }
}

function mountCard(machines?: ControlPlaneMachineView[] | null) {
  if (machines !== undefined) machinesAnswer = machines
  return mount(ControlPlaneSoftwareUpdateCard, {
    attachTo: document.body,
    global: {
      stubs: {
        RouterLink: RouterLinkStub,
        // The app's TooltipProvider lives in App.vue, outside this component.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span><slot /></span>' },
      },
    },
  })
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
  statusGet.mockReset()
  vi.mocked(reloadPage).mockReset()
  vi.mocked(axios.get).mockReset()
  machinesAnswer = [machine()]
  vi.mocked(axios.get).mockImplementation((url: string) => {
    if (url === '/api/config/system') return Promise.resolve({ data: { ...SYSTEM_CONFIG } })
    if (url === '/api/v1/software-updates/control-plane-machines') {
      return machinesAnswer === null
        ? new Promise(() => undefined)
        : Promise.resolve({ data: { control_plane_machines: machinesAnswer } })
    }
    return statusGet(url)
  })
  vi.mocked(axios.post).mockReset()
  vi.mocked(axios.put).mockReset()
})

afterEach(() => {
  vi.useRealTimers()
  document.body.innerHTML = ''
})

describe('ControlPlaneSoftwareUpdateCard', () => {
  it('lists each control plane machine with the shared columns, and no history of its own', async () => {
    statusGet.mockResolvedValue({ data: status() })
    const wrapper = mountCard()
    await vi.waitFor(() =>
      expect(wrapper.find('[data-testid="control-plane-machines-row-cp-1"]').exists()).toBe(true),
    )
    expect(axios.get).toHaveBeenCalledWith('/api/v1/control-plane/software-updates/status')
    expect(axios.get).toHaveBeenCalledWith('/api/v1/software-updates/control-plane-machines')
    const row = wrapper.get('[data-testid="control-plane-machines-row-cp-1"]')
    expect(row.text()).toContain('___probe___-control')
    expect(row.text()).toContain('192.0.2.10')
    expect(row.text()).toContain('3.3.0-rc.1')
    expect(row.text()).toContain('3.3.0-rc.2')
    expect(wrapper.get('[data-testid="control-plane-machines-update-cp-1"]').attributes('disabled'))
      .toBeUndefined()
    // The history is not on the card: it opens in a dialog.
    expect(document.body.querySelector('[data-testid="control-plane-update-history-empty"]')).toBeNull()
    ;(wrapper.vm as unknown as { openHistory: () => void }).openHistory()
    await vi.waitFor(() =>
      expect(document.body.querySelector('[data-testid="control-plane-update-history-empty"]')?.textContent)
        .toContain('No update of the control plane'),
    )
  })

  it('shows the history as loading until the status arrives, never as "no update yet"', async () => {
    statusGet.mockReturnValue(new Promise(() => undefined))
    const wrapper = mountCard()
    ;(wrapper.vm as unknown as { openHistory: () => void }).openHistory()
    await vi.waitFor(() =>
      expect(document.body.querySelector('[data-testid="control-plane-update-history-loading"]')).not.toBeNull(),
    )
    expect(document.body.querySelector('[data-testid="control-plane-update-history-empty"]')).toBeNull()
  })

  it('draws a spinner row until the machines arrive, with no text and no absence markers', async () => {
    statusGet.mockResolvedValue({ data: status() })
    const wrapper = mountCard(null)
    await vi.waitFor(() => expect(statusGet).toHaveBeenCalled())
    const loading = wrapper.get('[data-testid="control-plane-machines-loading"]')
    expect(loading.find('svg').exists()).toBe(true)
    expect(loading.text()).toBe('')
    expect(wrapper.text()).not.toContain('N/A')
    expect(wrapper.text()).not.toContain('Not reported')
    expect(wrapper.find('[data-testid^="control-plane-machines-update-"]').exists()).toBe(false)
  })

  it('fills the machines as soon as they answer, while the update status is still loading', async () => {
    statusGet.mockReturnValue(new Promise(() => undefined))
    const wrapper = mountCard()
    await vi.waitFor(() =>
      expect(wrapper.find('[data-testid="control-plane-machines-row-cp-1"]').exists()).toBe(true),
    )
  })

  it('disables Update with the control plane\'s own reason', async () => {
    statusGet.mockResolvedValue({ data: status() })
    const reason = '___probe___ the control plane already runs 3.3.0-rc.2.'
    const wrapper = mountCard([machine({ update_available: null, update_available_reason: 'Up to date', update_unavailable_reason: reason })])
    await vi.waitFor(() =>
      expect(wrapper.find('[data-testid="control-plane-machines-update-cp-1"]').exists()).toBe(true),
    )
    expect(wrapper.get('[data-testid="control-plane-machines-update-cp-1"]').attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="control-plane-machines-update-unavailable-cp-1"]').attributes('aria-label'))
      .toBe(reason)
    expect(wrapper.get('[data-testid="control-plane-machines-row-cp-1"]').text()).toContain('Up to date')
  })

  it('shows the running update\'s phase in the Status column, and its message', async () => {
    statusGet.mockResolvedValue({
      data: status({
        in_progress: {
          control_plane_software_update_request_id: 'r1',
          phase: 'migrating',
          message: 'Updating the database; the control plane keeps serving.',
          updated_at: '2026-09-29T00:00:00Z',
        },
      }),
    })
    const wrapper = mountCard()
    await vi.waitFor(() =>
      expect(wrapper.get('[data-testid="control-plane-machines-row-cp-1"]').text()).toContain('Updating the database'),
    )
    expect(wrapper.get('[data-testid="control-plane-update-progress"]').text()).toContain(
      'the control plane keeps serving',
    )
  })

  it('reads the machines again when the status records how the last update ended', async () => {
    // The update ended while no page was open: the machines were read before the status
    // recorded its outcome.
    let recorded = false
    statusGet.mockImplementation(() => {
      recorded = true
      return Promise.resolve({
        data: status({
          attempts: [{
            control_plane_software_update_request_id: 'r1', from_version: '3.3.0-rc.0',
            target_version: '3.3.0-rc.1', requested_by: null, requested_at: '2026-09-29T00:00:00Z',
            outcome: 'healthy', outcome_message: null, finished_at: '2026-09-29T00:05:00Z', error_report_id: null,
          }],
        }),
      })
    })
    const answer = vi.mocked(axios.get).getMockImplementation()!
    vi.mocked(axios.get).mockImplementation((url: string) => {
      machinesAnswer = [machine({ status: recorded ? 'Updated' : 'Updating' })]
      return answer(url)
    })
    const wrapper = mountCard()
    await vi.waitFor(() =>
      expect(wrapper.get('[data-testid="control-plane-machines-row-cp-1"]').text()).toContain('Updated'),
    )
    wrapper.unmount()
  })

  it('starts the update with the offer exactly as offered, after confirming', async () => {
    statusGet.mockResolvedValue({ data: status() })
    vi.mocked(axios.post).mockResolvedValue({ data: {} })
    const wrapper = mountCard()
    await vi.waitFor(() =>
      expect(wrapper.find('[data-testid="control-plane-machines-update-cp-1"]').exists()).toBe(true),
    )
    await vi.waitFor(() => expect(statusGet).toHaveBeenCalled())
    await wrapper.get('[data-testid="control-plane-machines-update-cp-1"]').trigger('click')
    // The dialog renders into the body, outside the wrapper.
    await vi.waitFor(() =>
      expect(document.querySelector('[data-testid="control-plane-update-confirm"]')).not.toBeNull(),
    )
    ;(document.querySelector('[data-testid="control-plane-update-confirm"]') as HTMLElement).click()
    await vi.waitFor(() =>
      expect(axios.post).toHaveBeenCalledWith('/api/v1/control-plane/request-software-update', {
        version: '3.3.0-rc.2',
        manifest_sha256: 'b'.repeat(64),
      }),
    )
  })

  it('shows each attempt\'s outcome and links its error report', async () => {
    statusGet.mockResolvedValue({
      data: status({
        attempts: [
          {
            control_plane_software_update_request_id: 'r1',
            from_version: '3.3.0-rc.1',
            target_version: '3.3.0-rc.3',
            requested_by: 'admin',
            requested_at: '2026-09-29T00:00:00Z',
            outcome: 'rolled-back',
            outcome_message: '3.3.0-rc.3 did not become healthy, so the control plane went back to 3.3.0-rc.1.',
            finished_at: '2026-09-29T00:05:00Z',
            error_report_id: '01aaaaaa-0000-7000-8000-000000000001',
          },
        ],
      }),
    })
    const wrapper = mountCard()
    await vi.waitFor(() => expect(statusGet).toHaveBeenCalled())
    ;(wrapper.vm as unknown as { openHistory: () => void }).openHistory()
    await vi.waitFor(() =>
      expect(document.body.querySelector('[data-testid="control-plane-update-history"]')).not.toBeNull(),
    )
    const history = document.body.querySelector<HTMLElement>('[data-testid="control-plane-update-history"]')!
    expect(history.textContent).toContain('Went back to the previous version')
    expect(history.textContent).toContain('3.3.0-rc.1 → 3.3.0-rc.3')
    expect(history.textContent).toContain('did not become healthy')
    expect(history.textContent).toContain('Error report 01aaaaaa-0000-7000-8000-000000000001')
  })

  it('shows the restart during an update as restarting, not as a defect', async () => {
    const running = status({
      in_progress: {
        control_plane_software_update_request_id: 'r1',
        phase: 'migrating',
        message: 'Updating the database; the control plane keeps serving.',
        updated_at: '2026-09-29T00:00:00Z',
      },
    })
    const proxyBadGateway = {
      config: { method: 'get', url: '/api/v1/control-plane/software-updates/status' },
      response: { status: 502, data: '<html>502 Bad Gateway</html>' },
    }
    statusGet
      .mockResolvedValueOnce({ data: running })
      .mockRejectedValueOnce(proxyBadGateway)
      .mockRejectedValueOnce({ config: proxyBadGateway.config, message: 'Network Error' })
      .mockResolvedValue({ data: status({ installed_version: '3.3.0-rc.2', offered: null }) })
    const wrapper = mountCard()
    await vi.waitFor(() => expect(wrapper.find('[data-testid="control-plane-update-progress"]').exists()).toBe(true))
    await vi.advanceTimersByTimeAsync(2000)
    await vi.waitFor(() =>
      expect(wrapper.find('[data-testid="control-plane-update-restarting"]').exists()).toBe(true),
    )
    expect(wrapper.find('[data-testid="control-plane-update-error"]').exists()).toBe(false)
    await vi.advanceTimersByTimeAsync(2000)
    expect(wrapper.find('[data-testid="control-plane-update-error"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('defect')
    await vi.advanceTimersByTimeAsync(2000)
    await vi.waitFor(() =>
      expect(wrapper.find('[data-testid="control-plane-update-restarting"]').exists()).toBe(false),
    )
    expect(wrapper.find('[data-testid="control-plane-update-error"]').exists()).toBe(false)
  })

  describe('when an update ends', () => {
    const attempt = (outcome: string | null) => ({
      control_plane_software_update_request_id: 'r1', from_version: '3.3.0-rc.1', target_version: '3.3.0-rc.2',
      requested_by: null, requested_at: '2026-09-29T00:00:00Z', outcome, outcome_message: null,
      finished_at: outcome === null ? null : '2026-09-29T00:05:00Z', error_report_id: null,
    })
    const running = () => status({
      in_progress: {
        control_plane_software_update_request_id: 'r1', phase: 'verifying',
        message: '___probe___ waiting', updated_at: '2026-09-29T00:00:00Z',
      },
      attempts: [attempt(null)],
    })

    it('loads the page again for the new release\'s UI, once', async () => {
      statusGet
        .mockResolvedValueOnce({ data: running() })
        .mockResolvedValue({ data: status({ installed_version: '3.3.0-rc.2', attempts: [attempt('healthy')] }) })
      const wrapper = mountCard()
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(1))
      expect(reloadPage).not.toHaveBeenCalled()
      await vi.advanceTimersByTimeAsync(2000)
      await vi.waitFor(() => expect(reloadPage).toHaveBeenCalledOnce())
      await vi.advanceTimersByTimeAsync(30000)
      expect(reloadPage).toHaveBeenCalledOnce()
      wrapper.unmount()
    })

    it('loads the page again also for an update started on the machine, which has no attempt', async () => {
      statusGet
        .mockResolvedValueOnce({ data: status({ in_progress: running().in_progress }) })
        .mockResolvedValue({ data: status({ installed_version: '3.3.0-rc.2' }) })
      const wrapper = mountCard()
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(1))
      await vi.advanceTimersByTimeAsync(2000)
      await vi.waitFor(() => expect(reloadPage).toHaveBeenCalledOnce())
      wrapper.unmount()
    })

    it('waits while the new release answers but the update still runs', async () => {
      statusGet
        .mockResolvedValueOnce({ data: running() })
        .mockResolvedValue({ data: { ...running(), installed_version: '3.3.0-rc.2' } })
      const wrapper = mountCard()
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(1))
      await vi.advanceTimersByTimeAsync(2000)
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(2))
      await vi.advanceTimersByTimeAsync(0)
      expect(reloadPage).not.toHaveBeenCalled()
      wrapper.unmount()
    })

    it.each(['rolled-back', 'failed'])('stays when the update ended as %s', async (outcome) => {
      statusGet
        .mockResolvedValueOnce({ data: running() })
        .mockResolvedValue({ data: status({ attempts: [attempt(outcome)] }) })
      const wrapper = mountCard()
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(1))
      await vi.advanceTimersByTimeAsync(2000)
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(2))
      await vi.advanceTimersByTimeAsync(0)
      expect(reloadPage).not.toHaveBeenCalled()
      wrapper.unmount()
    })

    it('stays when the update had already ended before the page opened', async () => {
      statusGet.mockResolvedValue({ data: status({ attempts: [attempt('healthy')] }) })
      const wrapper = mountCard()
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(1))
      await vi.advanceTimersByTimeAsync(30000)
      await vi.waitFor(() => expect(statusGet).toHaveBeenCalledTimes(2))
      expect(reloadPage).not.toHaveBeenCalled()
      wrapper.unmount()
    })
  })

  it('shows an unexplained 502 as a failure when no update runs', async () => {
    statusGet.mockRejectedValueOnce({
      config: { method: 'get', url: '/api/v1/control-plane/software-updates/status' },
      response: { status: 502, data: '' },
    })
    const wrapper = mountCard()
    await vi.waitFor(() =>
      expect(wrapper.get('[data-testid="control-plane-update-error"]').text()).toContain('HTTP 502'),
    )
    expect(wrapper.find('[data-testid="control-plane-update-restarting"]').exists()).toBe(false)
  })

  it('shows a status the control plane could not give, and keeps asking', async () => {
    statusGet
      .mockRejectedValueOnce({ response: { status: 502, data: { detail: 'Could not read the control plane\'s update status: refused.' } } })
      .mockResolvedValue({ data: status() })
    const wrapper = mountCard()
    await vi.waitFor(() =>
      expect(wrapper.get('[data-testid="control-plane-update-error"]').text()).toContain('refused'),
    )
    await vi.advanceTimersByTimeAsync(30000)
    await vi.waitFor(() => expect(wrapper.find('[data-testid="control-plane-update-error"]').exists()).toBe(false))
    expect(statusGet).toHaveBeenCalledTimes(2)
  })
})
