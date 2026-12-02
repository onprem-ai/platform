import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { reactive } from 'vue'
import ErrorReportPage from '@/pages/ErrorReportPage.vue'
import { copyToClipboard } from '@/utils/clipboard'
import {
  getErrorReport,
  retrieveErrorReportPackage,
  type GetErrorReportResult,
} from '@/utils/errorReportCommands'
import {
  ERROR_REPORT_ID,
  errorReportInventoryFixture,
  errorReportViewFixture,
} from '@/testing/errorReportFixture'
import { inferenceNodeInventoryEntryFixture } from '@/testing/inferenceNodeInventoryFixture'
import type { ErrorReportView } from '@/stores/liveStats'
import { INFERENCE_NODE_PLANE } from '@/utils/errorReports'

const liveStats = reactive({
  errorReportInventory: null as unknown,
  inferenceNodeInventory: null as unknown,
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
vi.mock('@/utils/errorReportCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/errorReportCommands')>()),
  getErrorReport: vi.fn(),
  retrieveErrorReportPackage: vi.fn(),
}))
vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn(() => Promise.resolve()) }))

const RouterLinkStub = { props: ['to'], template: '<a :data-to="JSON.stringify(to)"><slot /></a>' }

const SUPPORT_TEXT = `# Error report ${'0198c2f4'}\n\n**Not enough VRAM** (expected)\n`
const STACK_TRACE = [
  'File "control_plane/inference_services.py", line 214, in deploy_inference_service',
  '    await session.flush()',
].join('\n')

function mountPage(errorReportId = ERROR_REPORT_ID) {
  return mount(ErrorReportPage, {
    props: { errorReportId },
    attachTo: document.body,
    global: {
      stubs: {
        RouterLink: RouterLinkStub,
        // The app's TooltipProvider lives in App.vue, outside this page.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
        // The dialog teleports to the body when open; here its content renders in place,
        // and data-open says whether the page opened it.
        Dialog: { props: ['open'], template: '<div data-testid="dialog" :data-open="String(open)"><slot /></div>' },
        DialogContent: { template: '<div><slot /></div>' },
        DialogHeader: { template: '<div><slot /></div>' },
        DialogTitle: { template: '<h2><slot /></h2>' },
        DialogDescription: { template: '<p><slot /></p>' },
      },
    },
  })
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

beforeEach(() => {
  liveStats.errorReportInventory = errorReportInventoryFixture([errorReportViewFixture()])
  liveStats.inferenceNodeInventory = {
    generated_at: '2026-09-06T09:05:01Z',
    inference_nodes_by_id: { 'node-1': inferenceNodeInventoryEntryFixture() },
  }
  vi.mocked(getErrorReport).mockReset().mockResolvedValue({
    error_report: errorReportViewFixture(),
    stack_trace: STACK_TRACE,
    stack_trace_absent_reason: null,
    support_text: SUPPORT_TEXT,
    support_text_cropped: false,
    context_labels: { statement: 'SQL statement that failed' },
  })
  vi.mocked(retrieveErrorReportPackage).mockReset().mockResolvedValue({
    error_report_id: ERROR_REPORT_ID,
    file_transfer_id: '0199c1a0-8e1f-7c3a-9b21-4d5e6f708191',
    resource_name: `inference-nodes/node-1/error-reports/${ERROR_REPORT_ID}/package.zip`,
    deadline: '2026-09-07T10:10:00Z',
  })
  vi.mocked(copyToClipboard).mockReset().mockResolvedValue(undefined)
})

afterEach(() => {
  document.body.innerHTML = ''
})

function nodeReport(overrides: Partial<ErrorReportView> = {}): ErrorReportView {
  return errorReportViewFixture({
    plane: INFERENCE_NODE_PLANE,
    inference_node_id: 'node-1',
    package_location: 'INFERENCE_NODE',
    package_state: 'AVAILABLE',
    ...overrides,
  })
}

/** The channel is the only thing that moves a package's state; publishing is assigning
 * the store's snapshot, exactly as `beforeEach` does. */
function publish(view: ErrorReportView): void {
  liveStats.errorReportInventory = errorReportInventoryFixture([view])
}

describe('ErrorReportPage', () => {
  it('names the report, when it happened, where, the operation and who asked', async () => {
    const wrapper = mountPage()
    await settle()
    const header = wrapper.get('[data-testid="error-report-header"]')
    expect(header.text()).toContain(ERROR_REPORT_ID)
    expect(header.text()).toContain(new Date('2026-09-06T09:05:00Z').toLocaleString())
    expect(header.text()).toContain('Control plane')
    expect(header.text()).toContain('inference-services')
    expect(header.text()).toContain('POST /api/v1/inference-services/deploy')
    expect(header.text()).toContain('admin')
    expect(header.text()).toContain('10.0.0.7')
  })

  it('renders the complete message, the exception class, the source and the context', async () => {
    const wrapper = mountPage()
    await settle()
    const card = wrapper.get('[data-testid="error-report-error-card"]')
    expect(card.text()).toContain('unexpected-exception')
    expect(card.text()).toContain('violates foreign key constraint')
    expect(card.text()).toContain('is not present in table "inference_services".')
    expect(card.text()).toContain('sqlalchemy.exc.IntegrityError')
    expect(card.text()).toContain('control_plane/inference_services.py')
    expect(card.text()).toContain('deploy_inference_service')
    expect(card.text()).toContain('214')
    expect(card.text()).toContain('statement')
    expect(card.get('[data-testid="error-report-message"]').classes())
      .toContain('whitespace-pre-wrap')
  })

  it('shows each context value under the label the control plane gave it', async () => {
    const wrapper = mountPage()
    await settle()
    const entry = wrapper.get('[data-testid="error-report-context-statement"]')
    expect(entry.text()).toContain('SQL statement that failed')
  })

  it('shows N/A for the source when the report has none', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({ source_file: '', source_function: '', source_line: 0 }),
    ])
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="error-report-source-absent"]').text()).toBe('N/A')
  })

  it('opens the package dialog from the Download button beside Copy to Clipboard', async () => {
    const wrapper = mountPage()
    await settle()
    const header = wrapper.get('[data-testid="error-report-header"]')
    expect(header.find('[data-testid="open-package-dialog"]').text()).toBe('Download')
    expect(wrapper.get('[data-testid="dialog"]').attributes('data-open')).toBe('false')
    const clicked: string[] = []
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      clicked.push(this.getAttribute('href') ?? '')
    })
    await header.get('[data-testid="open-package-dialog"]').trigger('click')
    await settle()
    click.mockRestore()
    // The control plane confirmed the package is here, then the download was requested
    // and the dialog opened beside it.
    expect(getErrorReport).toHaveBeenCalledTimes(2)
    expect(clicked).toEqual([`/api/v1/error-reports/download-package?error_report_id=${ERROR_REPORT_ID}`])
    expect(wrapper.get('[data-testid="dialog"]').attributes('data-open')).toBe('true')
    expect(wrapper.get('[data-testid="package-dialog-description"]').text())
      .toBe('The download of a package with all relevant information was requested. It contains:')
    expect(wrapper.get('[data-testid="download-package-failure"]').text()).toBe('')
  })

  it('does not start a download the control plane refused, and shows its reason and report', async () => {
    const wrapper = mountPage()
    await settle()
    const detail = 'The control plane could not read this error report: object storage is not reachable.'
    vi.mocked(getErrorReport).mockRejectedValueOnce({
      isAxiosError: true,
      response: { status: 503, data: { detail, error_report_id: 'report-of-the-refusal' } },
    })
    const clicked: string[] = []
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      clicked.push(this.getAttribute('href') ?? '')
    })
    await wrapper.get('[data-testid="open-package-dialog"]').trigger('click')
    await settle()
    click.mockRestore()

    expect(clicked).toEqual([])
    expect(wrapper.get('[data-testid="dialog"]').attributes('data-open')).toBe('true')
    expect(wrapper.get('[data-testid="package-dialog-description"]').text())
      .toBe('The package cannot be downloaded now. It contains:')
    const failure = wrapper.get('[data-testid="download-package-failure"]')
    expect(failure.text()).toContain(detail)
    expect(failure.text()).toContain('report-of-the-refusal')
  })

  it('does not start a download of a package the control plane no longer holds', async () => {
    const wrapper = mountPage()
    await settle()
    vi.mocked(getErrorReport).mockResolvedValueOnce({
      error_report: errorReportViewFixture({
        package_state: 'EVICTED',
        package_state_reason: 'Deleted to keep error report packages under the cap.',
      }),
      stack_trace: null,
      stack_trace_absent_reason: 'The package was deleted.',
      support_text: SUPPORT_TEXT,
      support_text_cropped: false,
      context_labels: {},
    })
    liveStats.errorReportInventory = errorReportInventoryFixture([])
    const clicked: string[] = []
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      clicked.push(this.getAttribute('href') ?? '')
    })
    await wrapper.get('[data-testid="open-package-dialog"]').trigger('click')
    await settle()
    click.mockRestore()

    expect(clicked).toEqual([])
    expect(wrapper.get('[data-testid="package-dialog-description"]').text())
      .toBe('The package cannot be downloaded now. It contains:')
    expect(wrapper.get('[data-testid="download-package-failure"]').text())
      .toContain('This error report package cannot be downloaded')
  })

  it('lists each package file by path and size, with its description behind an info icon', async () => {
    const wrapper = mountPage()
    await settle()
    const file = errorReportViewFixture().package_files[0]
    const line = wrapper.findAll('[data-testid="error-report-package-file"]')[0]
    const description = line.find('[data-testid="error-report-package-file-description"]')
    expect(description.attributes('aria-label')).toContain(file.description)
    expect(line.find('[data-testid="tooltip-content"]').text()).toBe(file.description)
    const visibleText = line.text().replace(line.find('[data-testid="tooltip-content"]').text(), '')
    expect(visibleText).toContain(file.path)
    expect(visibleText).not.toContain(file.description)
  })

  it('shows the stack frames the control plane returned, and copies them', async () => {
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="error-report-stack-trace"]').text())
      .toContain('line 214, in deploy_inference_service')
    await wrapper.get('[data-testid="copy-stack-trace"]').trigger('click')
    expect(vi.mocked(copyToClipboard).mock.calls[0][0]).toBe(STACK_TRACE)
  })

  it('says why there are no frames, in full, instead of showing an empty block', async () => {
    const reason =
      'The error report package was removed to stay under the storage limit on 2026-09-06.'
    vi.mocked(getErrorReport).mockResolvedValue({
      error_report: errorReportViewFixture({
        package_state: 'EVICTED',
        package_state_reason: reason,
      }),
      stack_trace: null,
      stack_trace_absent_reason: reason,
      support_text: SUPPORT_TEXT,
      support_text_cropped: false,
      context_labels: {},
    })
    liveStats.errorReportInventory = errorReportInventoryFixture([])
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="error-report-stack-trace-absent"]').text()).toBe(reason)
    expect(wrapper.find('[data-testid="error-report-stack-trace"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="copy-stack-trace"]').exists()).toBe(false)
  })

  it('links the involved objects an operator can open, and shows the rest as text', async () => {
    const report = errorReportViewFixture({
      inference_node_id: 'node-1',
      plane: INFERENCE_NODE_PLANE,
      involved_object_ids: {
        deploy_profile_path: 'apertus-8b-instruct',
        inference_node_id: 'node-1',
        inference_service_replica_id: 'replica-1',
      },
    })
    liveStats.errorReportInventory = errorReportInventoryFixture([report])
    const wrapper = mountPage()
    await settle()
    const objects = wrapper.get('[data-testid="error-report-involved-objects"]')
    expect(objects.get('[data-testid="involved-deploy_profile_path"]').attributes('data-to'))
      .toContain('apertus-8b-instruct')
    // A control-plane report names the node it was about through the request body, so
    // this branch is reachable without the report itself being a node report.
    // The node opens the Servers page searched for it, by the name the page shows.
    expect(JSON.parse(objects.get('[data-testid="involved-inference_node_id"]').attributes('data-to')!))
      .toEqual({ name: 'servers', query: { search: 'gpu-host-01' } })
    expect(JSON.parse(wrapper.get('[data-testid="error-report-inference-node-link"]').attributes('data-to')!))
      .toEqual({ name: 'servers', query: { search: 'gpu-host-01' } })
    expect(objects.text()).toContain('inference_service_replica_id')
    expect(objects.text()).toContain('replica-1')
    expect(wrapper.get('[data-testid="error-report-inference-node-link"]').text())
      .toContain('gpu-host-01')
  })

  it('lists every package file with what is in it and how big it is', async () => {
    const wrapper = mountPage()
    await settle()
    const card = wrapper.get('[data-testid="error-report-package-card"]')
    expect(card.text()).toContain('Ready')
    // formatSize(12_400_000) rounds to no decimals once the integer part reaches two
    // digits (see utils/formatSize.ts and its "prints no decimals from two digits"
    // test), so the total reads "12 MB", not "12.4 MB".
    expect(card.text()).toContain('12 MB')
    expect(card.text()).toContain('stack_trace.txt')
    expect(card.text()).toContain('Stack trace with the local variables of every frame, redacted')
    expect(card.text()).toContain('48 kB')
    expect(card.text()).toContain('log_tail.txt')
  })

  it('offers the package as a download while the bytes are on the control plane', async () => {
    const wrapper = mountPage()
    await settle()
    const link = wrapper.get('[data-testid="download-package"]')
    expect(link.attributes('href')).toBe(
      `/api/v1/error-reports/download-package?error_report_id=${ERROR_REPORT_ID}`,
    )
    expect(link.attributes('download')).toBe(`error-report-${ERROR_REPORT_ID}.zip`)
  })

  it('asks the inference node for the package', async () => {
    publish(nodeReport())
    const wrapper = mountPage()
    await settle()
    const button = wrapper.get('[data-testid="retrieve-package"]')
    expect(button.attributes('disabled')).toBeUndefined()

    await button.trigger('click')
    await settle()

    expect(retrieveErrorReportPackage).toHaveBeenCalledWith(ERROR_REPORT_ID)
    expect(wrapper.find('[data-testid="retrieve-package-error"]').exists()).toBe(false)
  })

  it('shows "Retrieving from node" from the channel and asks only once', async () => {
    publish(nodeReport())
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="retrieve-package"]').trigger('click')
    await settle()

    // The channel is up to two seconds behind the 202, and the row still says AVAILABLE.
    // Without a latch the button comes back to life in that gap and a second click asks
    // for the same package again, superseding the transfer that is already running.
    expect(wrapper.get('[data-testid="retrieve-package"]').attributes('disabled')).toBeDefined()

    publish(nodeReport({ package_state: 'RETRIEVING' }))
    await settle()

    expect(wrapper.get('[data-testid="error-report-package-card"]').text())
      .toContain('Retrieving from node')
    expect(wrapper.get('[data-testid="retrieve-package"]').attributes('disabled')).toBeDefined()
  })

  it('offers the download once the package has been retrieved', async () => {
    publish(nodeReport())
    const wrapper = mountPage()
    await settle()

    publish(nodeReport({ package_location: 'CONTROL_PLANE', package_state: 'RETRIEVED' }))
    await settle()

    expect(wrapper.get('[data-testid="download-package"]').attributes('href')).toBe(
      `/api/v1/error-reports/download-package?error_report_id=${ERROR_REPORT_ID}`,
    )
    expect(wrapper.find('[data-testid="retrieve-package"]').exists()).toBe(false)
  })

  it('renders a refusal from the control plane inline and in full', async () => {
    const detail = 'The inference node that holds this error report package is not '
      + 'connected to this control plane, so it cannot be asked for it. Retry once the '
      + 'node is connected again.'
    vi.mocked(retrieveErrorReportPackage).mockRejectedValue({
      isAxiosError: true,
      response: { status: 409, data: { detail } },
    })
    publish(nodeReport())
    const wrapper = mountPage()
    await settle()

    await wrapper.get('[data-testid="retrieve-package"]').trigger('click')
    await settle()

    expect(wrapper.get('[data-testid="retrieve-package-error"]').text()).toBe(detail)
  })

  it('copies the control plane\'s support text as it comes', async () => {
    const wrapper = mountPage()
    await settle()
    const button = wrapper.get('[data-testid="copy-support-text"]')
    expect(button.text()).toContain('Copy to Clipboard')
    await button.trigger('click')
    expect(vi.mocked(copyToClipboard).mock.calls[0][0]).toBe(SUPPORT_TEXT)
  })

  it('keeps Copy to Clipboard drawn and disabled with the reason when get fails', async () => {
    vi.mocked(getErrorReport).mockRejectedValue(new Error('control plane unreachable'))
    liveStats.errorReportInventory = errorReportInventoryFixture([errorReportViewFixture()])
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="copy-support-text"]').attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="support-text-unavailable"]').text()).toContain('nothing to copy')
    expect(wrapper.find('[data-testid="copy-summary"]').exists()).toBe(false)
  })

  it('follows the channel when the package finishes being collected', async () => {
    vi.mocked(getErrorReport).mockResolvedValue({
      error_report: errorReportViewFixture({ package_state: 'PENDING' }),
      stack_trace: STACK_TRACE,
      stack_trace_absent_reason: null,
      support_text: SUPPORT_TEXT,
      support_text_cropped: false,
      context_labels: {},
    })
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({ package_state: 'PENDING' }),
    ])
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="error-report-package-card"]').text()).toContain('Collecting')
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({ package_state: 'AVAILABLE' }),
    ])
    await settle()
    expect(wrapper.get('[data-testid="error-report-package-card"]').text()).toContain('Ready')
  })

  it('renders a report older than the newest 200 from the control plane alone', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([])
    vi.mocked(getErrorReport).mockResolvedValue({
      error_report: errorReportViewFixture({ error_report_id: 'ancient' }),
      stack_trace: null,
      stack_trace_absent_reason: null,
      support_text: SUPPORT_TEXT,
      support_text_cropped: false,
      context_labels: {},
    })
    const wrapper = mountPage('ancient')
    await settle()
    expect(getErrorReport).toHaveBeenCalledWith('ancient')
    expect(wrapper.get('[data-testid="error-report-header"]').text()).toContain('ancient')
    expect(wrapper.find('[data-testid="error-report-stack-trace"]').exists()).toBe(false)
  })

  it('clears the previous report on a route-param change, so it never shows while the next one is pending', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([])
    let resolveSecond: ((value: GetErrorReportResult) => void) | null = null
    vi.mocked(getErrorReport).mockImplementation((id: string) => {
      if (id === ERROR_REPORT_ID) {
        return Promise.resolve({
          error_report: errorReportViewFixture(),
          stack_trace: STACK_TRACE,
          stack_trace_absent_reason: null,
          support_text: SUPPORT_TEXT,
          support_text_cropped: false,
          context_labels: {},
        })
      }
      return new Promise<GetErrorReportResult>((resolve) => { resolveSecond = resolve })
    })
    const wrapper = mountPage(ERROR_REPORT_ID)
    await settle()
    expect(wrapper.get('[data-testid="error-report-header"]').text()).toContain(ERROR_REPORT_ID)

    await wrapper.setProps({ errorReportId: 'ancient-2' })
    await settle()
    expect(wrapper.text()).not.toContain(ERROR_REPORT_ID)
    expect(wrapper.find('[data-testid="error-report-header"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="error-report-stack-trace"]').exists()).toBe(false)

    resolveSecond!({
      error_report: errorReportViewFixture({ error_report_id: 'ancient-2' }),
      stack_trace: null,
      stack_trace_absent_reason: null,
      support_text: SUPPORT_TEXT,
      support_text_cropped: false,
      context_labels: {},
    })
    await settle()
    expect(wrapper.get('[data-testid="error-report-header"]').text()).toContain('ancient-2')
  })

  it('shows the get refusal in full while the channel copy of the report still renders', async () => {
    const detail = 'gpu-host-01 is not connected to the control plane'
    vi.mocked(getErrorReport).mockRejectedValue({
      response: { status: 409, data: { detail } },
    })
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="error-report-load-error-banner"]').text()).toBe(detail)
    expect(wrapper.get('[data-testid="error-report-load-error-banner"]').classes())
      .toEqual(expect.arrayContaining(['select-text', 'whitespace-pre-wrap', 'break-words']))
    expect(wrapper.get('[data-testid="error-report-header"]').text()).toContain(ERROR_REPORT_ID)
    expect(wrapper.find('[data-testid="error-report-error-card"]').exists()).toBe(true)
  })

  it('treats a whitespace-only stack trace as absent, not an empty block', async () => {
    const reason =
      'The error report package was removed to stay under the storage limit on 2026-09-06.'
    vi.mocked(getErrorReport).mockResolvedValue({
      error_report: errorReportViewFixture({
        package_state: 'EVICTED',
        package_state_reason: reason,
      }),
      stack_trace: '   \n\t  ',
      stack_trace_absent_reason: reason,
      support_text: SUPPORT_TEXT,
      support_text_cropped: false,
      context_labels: {},
    })
    liveStats.errorReportInventory = errorReportInventoryFixture([])
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="error-report-stack-trace-absent"]').text()).toBe(reason)
    expect(wrapper.find('[data-testid="error-report-stack-trace"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="copy-stack-trace"]').exists()).toBe(false)
  })

  it('shows a locale-formatted time with the ISO string in the title, and × instead of x for repeats', async () => {
    vi.mocked(getErrorReport).mockResolvedValue({
      error_report: errorReportViewFixture({
        occurrence_count: 3,
        last_occurred_at: '2026-09-06T09:10:00Z',
      }),
      stack_trace: STACK_TRACE,
      stack_trace_absent_reason: null,
      support_text: SUPPORT_TEXT,
      support_text_cropped: false,
      context_labels: {},
    })
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({ occurrence_count: 3, last_occurred_at: '2026-09-06T09:10:00Z' }),
    ])
    const wrapper = mountPage()
    await settle()

    const header = wrapper.get('[data-testid="error-report-header"]')
    expect(header.text()).toContain('×3')
    expect(header.text()).not.toMatch(/(?<!×)x3/)

    const occurredAt = wrapper.get('[data-testid="error-report-occurred-at"]')
    expect(occurredAt.attributes('title')).toBe('2026-09-06T09:05:00Z')
    expect(occurredAt.text()).toBe(new Date('2026-09-06T09:05:00Z').toLocaleString())

    const lastOccurredAt = wrapper.get('[data-testid="error-report-last-occurred-at"]')
    expect(lastOccurredAt.attributes('title')).toBe('2026-09-06T09:10:00Z')
    expect(lastOccurredAt.text()).toBe(new Date('2026-09-06T09:10:00Z').toLocaleString())
  })
})
