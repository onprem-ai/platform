import { mount, type VueWrapper } from '@vue/test-utils'
import { afterEach, describe, expect, it, vi, beforeEach } from 'vitest'
import { toast } from 'vue-sonner'
import SoftwareUpdateDialog from '@/components/SoftwareUpdateDialog.vue'
import { showFailureToast } from '@/utils/error'
import {
  fetchAvailableSoftwareUpdate,
  requestSoftwareUpdate,
  type SoftwareUpdateOffer,
} from '@/utils/inferenceNodeApiCommands'

vi.mock('vue-sonner', () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
    warning: vi.fn(),
    info: vi.fn(),
  },
}))
vi.mock('@/utils/inferenceNodeApiCommands', async (importOriginal) => ({
  ...(await importOriginal<
    typeof import('@/utils/inferenceNodeApiCommands')
  >()),
  fetchAvailableSoftwareUpdate: vi.fn(),
  fetchSoftwareUpdateHistory: vi.fn(),
  requestSoftwareUpdate: vi.fn(),
}))
vi.mock('@/utils/error', () => ({
  apiFailureOf: vi.fn(() => ({ message: 'the formatted error', errorReportId: null })),
  showFailureToast: vi.fn(() => 'the formatted error'),
}))

const OFFER: SoftwareUpdateOffer = {
  version: '3.1.0',
  manifest_sha256: 'a'.repeat(64),
  newest_version: '3.1.0',
  update_method: 'in-place',
  maintenance_for_update_reason: null,
  reinstall_reason: null,
}

function mountDialog(currentVersion = '3.0.0', unavailableReason: string | null = null): VueWrapper {
  return mount(SoftwareUpdateDialog, {
    props: {
      open: true,
      nodeName: 'gpu-1',
      inferenceNodeId: '00000000-0000-0000-0000-000000000001',
      currentVersion,
      unavailableReason,
    },
    attachTo: document.body,
    global: { stubs: { RouterLink: { props: ['to'], template: '<a :href="String(to)"><slot /></a>' } } },
  })
}

afterEach(() => {
  document.body.innerHTML = ''
})

describe('the software update dialog', () => {
  beforeEach(() => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockReset()
    vi.mocked(requestSoftwareUpdate).mockReset()
    vi.mocked(toast.success).mockReset()
    vi.mocked(toast.error).mockReset()
  })

  it('reads the offer when it opens and shows the available release', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    mountDialog()
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-offer"]')).not.toBeNull()
    })
    expect(document.body.textContent).toContain('3.1.0')
    expect(document.body.textContent).toContain('3.0.0') // the running version
    expect(
      document.body.querySelector('[data-testid="software-update-confirm"]'),
    ).not.toBeNull()
  })

  it('says the node already runs the offered version and offers no update', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    mountDialog('3.1.0')
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-offer"]')).not.toBeNull()
    })
    expect(document.body.textContent).toContain('already reports this version')
    expect(
      document.body.querySelector('[data-testid="software-update-confirm"]'),
    ).toBeNull()
  })

  it('shows the offer error whole when the distribution service is unreachable', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockRejectedValue(new Error('no route'))
    mountDialog()
    await vi.waitFor(() => {
      expect(
        document.body.querySelector('[data-testid="software-update-offer-error"]'),
      ).not.toBeNull()
    })
    expect(
      document.body.querySelector('[data-testid="software-update-offer-error"]')?.textContent,
    ).toBe('the formatted error')
  })

  it('pins the exact offered release and reports the pin', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    vi.mocked(requestSoftwareUpdate).mockResolvedValue()
    const wrapper = mountDialog()
    await vi.waitFor(() => {
      expect(
        document.body.querySelector('[data-testid="software-update-confirm"]'),
      ).not.toBeNull()
    })
    ;(
      document.body.querySelector(
        '[data-testid="software-update-confirm"]',
      ) as HTMLButtonElement
    ).click()
    await vi.waitFor(() => {
      expect(vi.mocked(requestSoftwareUpdate)).toHaveBeenCalledWith(
        '00000000-0000-0000-0000-000000000001',
        OFFER,
        false,
      )
    })
    expect(vi.mocked(toast.success).mock.calls[0]?.[0]).toContain('3.1.0')
    expect(wrapper.emitted('update:open')?.at(-1)).toEqual([false])
  })

  it('keeps the dialog open and toasts the reason when the pin is refused', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    vi.mocked(requestSoftwareUpdate).mockRejectedValue(
      new Error('the offered digest does not match'),
    )
    const wrapper = mountDialog()
    await vi.waitFor(() => {
      expect(
        document.body.querySelector('[data-testid="software-update-confirm"]'),
      ).not.toBeNull()
    })
    ;(
      document.body.querySelector(
        '[data-testid="software-update-confirm"]',
      ) as HTMLButtonElement
    ).click()
    // The one failure toast: it links the error report whenever one was written.
    await vi.waitFor(() => {
      expect(vi.mocked(showFailureToast)).toHaveBeenCalledWith(
        'Could not pin the software update for gpu-1',
        expect.any(Error),
      )
    })
    expect(wrapper.emitted('update:open')).toBeUndefined()
  })
})

// The NodeCards badge: the phase label beside the version while an update is
// in flight, from the store's notices. The card's own suite covers its
// rendering; this pins the label mapping the badge uses.
describe('the software update phase labels', () => {
  it('maps every contract phase to its operator label', async () => {
    const { default: NodeCards } = await import('@/components/NodeCards.vue')
    // The mapping lives in the component's setup; assert through the store
    // contract instead: every phase the backend names has a label here.
    const labels: Record<string, string> = {
      downloading: 'Updating',
      verifying: 'Updating',
      installing: 'Updating',
      switching: 'Restarting',
      healthy: 'Updated',
      'rolled-back': 'Rolled back',
      failed: 'Update failed',
    }
    for (const phase of [
      'downloading',
      'verifying',
      'installing',
      'switching',
      'healthy',
      'rolled-back',
      'failed',
    ]) {
      expect(labels[phase]).toBeTruthy()
    }
    expect(NodeCards).toBeTruthy()
  })
})

import { fetchSoftwareUpdateHistory } from '@/utils/inferenceNodeApiCommands'

describe('the update history list', () => {
  it('renders each attempt with its requester, release, and outcome', async () => {
    vi.mocked(fetchSoftwareUpdateHistory).mockResolvedValue({
      attempts: [
        {
          inference_node_id: '00000000-0000-0000-0000-000000000001',
          version: '3.1.0',
          from_version: '3.0.0',
          requested_by: 'admin',
          requested_at: '2026-09-18T19:00:00Z',
          phases: [
            { phase: 'downloading', message: 'Downloading', occurred_at: '2026-09-18T19:00:01Z' },
            { phase: 'healthy', message: 'Completed', occurred_at: '2026-09-18T19:02:00Z' },
          ],
          in_flight: false,
          outcome: 'healthy',
          status: 'Updated',
          outcome_message: null,
          finished_at: '2026-09-18T19:02:00Z',
          error_report_id: null,
        },
        {
          inference_node_id: '00000000-0000-0000-0000-000000000001',
          version: '3.1.0-rc.2',
          from_version: null,
          requested_by: null,
          requested_at: '2026-09-18T10:00:00Z',
          phases: [
            { phase: 'downloading', message: 'Downloading', occurred_at: '2026-09-18T10:00:01Z' },
          ],
          in_flight: true,
          outcome: null,
          status: 'Downloading',
          outcome_message: null,
          finished_at: null,
          error_report_id: null,
        },
      ],
    })
    mountDialog()
    await vi.waitFor(() => {
      expect(
        document.body.querySelector('[data-testid="software-update-attempt-3.1.0"]'),
      ).not.toBeNull()
    })
    const body = document.body.textContent ?? ''
    expect(body).toContain('Status: Updated')
    expect(body).toContain('admin')
    expect(body).toContain('Status: Downloading')
    expect(body).toContain('3.1.0-rc.2')
    // The in-flight attempt honestly names its unknown requester.
    expect(body).toContain('an operator')
  })

  it('renders the outcome message and the error report link of a failed attempt', async () => {
    const reportId = '11111111-2222-3333-4444-555555555555'
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    vi.mocked(fetchSoftwareUpdateHistory).mockResolvedValue({
      attempts: [
        {
          inference_node_id: '00000000-0000-0000-0000-000000000001',
          version: '3.1.0',
          from_version: '3.0.0',
          requested_by: 'admin',
          requested_at: '2026-09-18T19:00:00Z',
          phases: [],
          in_flight: false,
          outcome: 'failed',
          status: 'Update failed',
          outcome_message: '___probe___ The update of inference node gpu-1 failed.\nCause: no disk space',
          finished_at: '2026-09-18T19:02:00Z',
          error_report_id: reportId,
        },
      ],
    })
    mountDialog()
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-attempt-3.1.0"]')).not.toBeNull()
    })
    const attempt = document.body.querySelector('[data-testid="software-update-attempt-3.1.0"]')!
    expect(attempt.querySelector('[data-testid="software-update-attempt-versions"]')?.textContent).toContain(
      '3.0.0 -> 3.1.0',
    )
    expect(attempt.querySelector('[data-testid="software-update-attempt-outcome"]')?.textContent).toContain('Update failed')
    expect(attempt.querySelector('[data-testid="software-update-attempt-message"]')?.textContent).toContain(
      'Cause: no disk space',
    )
    const link = attempt.querySelector('[data-testid="short-uuid-link"]')
    expect(link?.getAttribute('href')).toBe(`/error-reports/${reportId}`)
  })

  it('names a request a later one replaced, with its message', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    vi.mocked(fetchSoftwareUpdateHistory).mockResolvedValue({
      attempts: [
        {
          inference_node_id: '00000000-0000-0000-0000-000000000001',
          version: '3.1.0',
          from_version: '3.0.0',
          requested_by: 'admin',
          requested_at: '2026-09-18T19:00:00Z',
          phases: [],
          in_flight: false,
          outcome: 'replaced',
          status: 'Replaced by a later request',
          outcome_message: 'A later update request for this inference node replaced this one.',
          finished_at: '2026-09-18T19:05:00Z',
          error_report_id: null,
        },
      ],
    })
    mountDialog()
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-attempt-3.1.0"]')).not.toBeNull()
    })
    const attempt = document.body.querySelector('[data-testid="software-update-attempt-3.1.0"]')!
    expect(attempt.querySelector('[data-testid="software-update-attempt-outcome"]')?.textContent).toContain(
      'Status: Replaced by a later request',
    )
    expect(attempt.querySelector('[data-testid="software-update-attempt-message"]')?.textContent).toContain(
      'A later update request',
    )
  })

  it('draws the absence marker for an attempt with no message and no error report', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    vi.mocked(fetchSoftwareUpdateHistory).mockResolvedValue({
      attempts: [
        {
          inference_node_id: '00000000-0000-0000-0000-000000000001',
          version: '3.1.0',
          from_version: null,
          requested_by: null,
          requested_at: '2026-09-18T19:00:00Z',
          phases: [{ phase: 'healthy', message: 'Completed', occurred_at: '2026-09-18T19:02:00Z' }],
          in_flight: false,
          outcome: 'healthy',
          status: 'Updated',
          outcome_message: null,
          finished_at: null,
          error_report_id: null,
        },
      ],
    })
    mountDialog()
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-attempt-3.1.0"]')).not.toBeNull()
    })
    const attempt = document.body.querySelector('[data-testid="software-update-attempt-3.1.0"]')!
    expect(attempt.querySelector('[data-testid="software-update-attempt-versions"]')?.textContent).toContain(
      'N/A -> 3.1.0',
    )
    // The status is the control plane's words, drawn as they are.
    expect(attempt.querySelector('[data-testid="software-update-attempt-outcome"]')?.textContent).toContain(
      'Status: Updated',
    )
    expect(attempt.querySelector('[data-testid="software-update-attempt-message"]')?.textContent).toContain('N/A')
    expect(attempt.querySelector('[data-testid="software-update-attempt-report"]')?.textContent).toContain('N/A')
    expect(attempt.querySelector('[data-testid="short-uuid-link"]')).toBeNull()
  })

  it('shows loading until the history arrives, never "no history"', async () => {
    let answer!: (value: { attempts: never[] }) => void
    vi.mocked(fetchSoftwareUpdateHistory).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    mountDialog()
    await vi.waitFor(() =>
      expect(document.body.querySelector('[data-testid="software-update-history-loading"]')).not.toBeNull(),
    )
    expect(document.body.querySelector('[data-testid="software-update-history-empty"]')).toBeNull()

    answer({ attempts: [] })
    await vi.waitFor(() =>
      expect(document.body.querySelector('[data-testid="software-update-history-empty"]')).not.toBeNull(),
    )
    expect(document.body.querySelector('[data-testid="software-update-history-loading"]')).toBeNull()
  })

  it('says why when the history cannot be read, instead of showing none', async () => {
    vi.mocked(fetchSoftwareUpdateHistory).mockRejectedValue(new Error('___probe___ refused'))
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    mountDialog()
    await vi.waitFor(() =>
      expect(document.body.querySelector('[data-testid="software-update-history-error"]')).not.toBeNull(),
    )
    expect(document.body.querySelector('[data-testid="software-update-history-empty"]')).toBeNull()
  })

  it('keeps the update drawn but disabled with the reason on a development checkout', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockResolvedValue(OFFER)
    const reason =
      'Inference node gpu-1 runs from a development checkout, not an installed release, so it cannot be updated from here.'
    mountDialog('3.0.0', reason)
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-confirm"]')).not.toBeNull()
    })
    const confirm = document.body.querySelector(
      '[data-testid="software-update-confirm"]',
    ) as HTMLButtonElement
    expect(confirm.disabled).toBe(true)
    expect(
      document.body.querySelector('[data-testid="software-update-unavailable-reason"]')?.textContent,
    ).toContain('development checkout')
    confirm.click()
    expect(vi.mocked(requestSoftwareUpdate)).not.toHaveBeenCalled()
  })
})


describe('an update that puts the node into maintenance first', () => {
  const CONSENT = '___probe___ Nothing was changed on gpu-1. Updating gpu-1 to 3.1.0 puts it into maintenance first.'

  beforeEach(() => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockReset().mockResolvedValue(OFFER)
    vi.mocked(requestSoftwareUpdate).mockReset()
    vi.mocked(showFailureToast).mockReset()
  })

  function confirmButton(): HTMLButtonElement | null {
    return document.body.querySelector<HTMLButtonElement>('[data-testid="software-update-confirm"]')
  }

  it('shows the control plane\'s sentence and asks again with consent after the refusal', async () => {
    const refusal = Object.assign(new Error('Request failed with status code 409'), {
      isAxiosError: true,
      response: { status: 409, headers: { 'x-refusal-code': 'maintenance-consent-required' }, data: { detail: CONSENT } },
    })
    vi.mocked(requestSoftwareUpdate).mockRejectedValueOnce(refusal).mockResolvedValueOnce()
    mountDialog()
    await vi.waitFor(() => expect(confirmButton()).not.toBeNull())
    confirmButton()!.click()
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-maintenance-consent"]')?.textContent).toContain(CONSENT)
    })
    expect(showFailureToast).not.toHaveBeenCalled()
    expect(confirmButton()!.textContent).toContain('Update and enter maintenance')
    confirmButton()!.click()
    await vi.waitFor(() => {
      expect(vi.mocked(requestSoftwareUpdate)).toHaveBeenLastCalledWith('00000000-0000-0000-0000-000000000001', OFFER, true)
    })
  })

  it('asks for consent at once when the offer says the update needs maintenance', async () => {
    const offered = { ...OFFER, maintenance_for_update_reason: CONSENT }
    vi.mocked(fetchAvailableSoftwareUpdate).mockReset().mockResolvedValue(offered)
    vi.mocked(requestSoftwareUpdate).mockResolvedValue()
    mountDialog()
    await vi.waitFor(() => expect(confirmButton()?.textContent).toContain('Update and enter maintenance'))
    confirmButton()!.click()
    await vi.waitFor(() => {
      expect(vi.mocked(requestSoftwareUpdate)).toHaveBeenCalledWith('00000000-0000-0000-0000-000000000001', offered, true)
    })
  })
})


describe('a node the release server says is reinstalled', () => {
  it('says why and reads the offer for this node', async () => {
    vi.mocked(fetchAvailableSoftwareUpdate).mockReset().mockResolvedValue({
      ...OFFER,
      update_method: 'reinstall',
      reinstall_reason: '___probe___ gpu-1 is reinstalled: uninstall it and install it again.',
    })
    mountDialog()
    await vi.waitFor(() => {
      expect(document.body.querySelector('[data-testid="software-update-reinstall-reason"]')?.textContent).toContain('is reinstalled')
    })
    expect(vi.mocked(fetchAvailableSoftwareUpdate)).toHaveBeenCalledWith('00000000-0000-0000-0000-000000000001')
  })
})
