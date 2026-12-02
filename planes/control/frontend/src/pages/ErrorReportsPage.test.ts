import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { reactive } from 'vue'
import ErrorReportsPage from '@/pages/ErrorReportsPage.vue'
import { listErrorReports } from '@/utils/errorReportCommands'
import { errorReportInventoryFixture, errorReportViewFixture } from '@/testing/errorReportFixture'
import { inferenceNodeInventoryEntryFixture } from '@/testing/inferenceNodeInventoryFixture'
import { inferenceServiceInventoryFixture } from '@/testing/inferenceServiceInventoryFixture'
import { CONTROL_PLANE_PLANE, INFERENCE_NODE_PLANE } from '@/utils/errorReports'

const liveStats = reactive({
  errorReportInventory: null as unknown,
  inferenceNodeInventory: null as unknown,
  inferenceServiceInventory: null as unknown,
})

const route = reactive({ query: {} as Record<string, string> })
const routerReplace = vi.fn((location: { query: Record<string, string> }) => {
  route.query = location.query
  return Promise.resolve()
})
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => route,
  useRouter: () => ({ replace: routerReplace }),
}))

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
vi.mock('@/utils/errorReportCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/errorReportCommands')>()),
  listErrorReports: vi.fn(),
}))

const RouterLinkStub = { props: ['to'], template: '<a :href="to"><slot /></a>' }

const mounted: { unmount: () => void }[] = []

function mountPage() {
  const wrapper = mount(ErrorReportsPage, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
  mounted.push(wrapper)
  return wrapper
}

/** The "More filters" popover's content is rendered into the body once opened. */
async function openMoreFilters(wrapper: ReturnType<typeof mountPage>): Promise<void> {
  await wrapper.get('[data-testid="more-filters"]').trigger('click')
  await settle()
}

function inPopover(testId: string): HTMLInputElement | HTMLSelectElement {
  const element = document.body.querySelector(`[data-testid="${testId}"]`)
  if (element === null) throw new Error(`${testId} is not drawn`)
  return element as HTMLInputElement | HTMLSelectElement
}

async function setInPopover(testId: string, value: string): Promise<void> {
  const element = inPopover(testId)
  element.value = value
  element.dispatchEvent(new Event('input'))
  element.dispatchEvent(new Event('change'))
  await settle()
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

const nodeReport = errorReportViewFixture({
  error_report_id: 'node-report',
  occurred_at: '2026-09-06T08:00:00Z',
  last_occurred_at: '2026-09-06T08:30:00Z',
  occurrence_count: 3,
  plane: INFERENCE_NODE_PLANE,
  inference_node_id: 'node-1',
  domain: 'model-weights',
  operation: 'reconcile model weight download',
  error: {
    code: 'time-limit-exceeded',
    message: 'The download made no progress for 30 minutes\nLast byte at 08:00:12',
    retryable: true,
    context: {},
  },
  package_location: 'INFERENCE_NODE',
  package_state: 'AVAILABLE',
})

beforeEach(() => {
  liveStats.errorReportInventory = errorReportInventoryFixture([errorReportViewFixture(), nodeReport])
  liveStats.inferenceNodeInventory = {
    generated_at: '2026-09-06T09:05:01Z',
    inference_nodes_by_id: { 'node-1': inferenceNodeInventoryEntryFixture() },
  }
  liveStats.inferenceServiceInventory = null
  route.query = {}
  routerReplace.mockClear()
  vi.mocked(listErrorReports).mockReset().mockResolvedValue([])
})

afterEach(() => {
  // Every page shares the reactive route and channel mocks, so an earlier page left
  // mounted would answer the next test's changes too.
  for (const wrapper of mounted.splice(0)) wrapper.unmount()
  document.body.innerHTML = ''
})

describe('ErrorReportsPage', () => {
  it('tells "no snapshot yet" from "nothing has failed"', async () => {
    liveStats.errorReportInventory = null
    const loading = mountPage()
    expect(loading.find('[data-testid="error-reports-loading"]').exists()).toBe(true)
    expect(loading.find('[data-testid="error-reports-empty"]').exists()).toBe(false)
    loading.unmount()

    liveStats.errorReportInventory = errorReportInventoryFixture([])
    const empty = mountPage()
    await settle()
    expect(empty.find('[data-testid="error-reports-loading"]').exists()).toBe(false)
    expect(empty.find('[data-testid="error-reports-empty"]').text()).toContain(
      'No error reports',
    )
    empty.unmount()
  })

  it('shows when, which plane and node, the domain, the operation, and the message behind its icon', async () => {
    const wrapper = mountPage()
    await settle()
    const row = wrapper.get('[data-testid="error-report-row-node-report"]')
    expect(row.text()).toContain('Inference node')
    expect(row.text()).toContain('gpu-host-01')
    expect(row.text()).toContain('model-weights')
    expect(row.text()).toContain('reconcile model weight download')
    expect(row.text()).toContain('time-limit-exceeded')
    // The message is not printed in the row; its icon carries it whole.
    expect(row.text()).not.toContain('The download made no progress for 30 minutes')
    expect(row.get('[data-testid="error-report-message-node-report"]').attributes('aria-label')).toBe(
      'The download made no progress for 30 minutes\nLast byte at 08:00:12',
    )
    expect(row.find('a').attributes('href')).toBe('/error-reports/node-report')
    expect(wrapper.text()).not.toContain('ERROR_REPORT_PLANE_')
    // A single report wears the report icon in the chevron's slot, not indented.
    const icon = row.get('[data-testid="error-report-icon-node-report"]')
    expect(icon.classes()).not.toContain('ml-6')
  })

  it('counts repeats only when there were repeats', async () => {
    const wrapper = mountPage()
    await settle()
    expect(wrapper.get('[data-testid="error-report-row-node-report"]').text()).toContain('×3')
    expect(
      wrapper.get('[data-testid="error-report-occurrences-node-report"]').attributes('title'),
    ).toContain('2026-09-06T08:30:00Z')
    expect(wrapper.find('[data-testid="error-report-occurrences-0199c1a0-8e1f-7c3a-9b21-4d5e6f708190"]').exists()).toBe(false)
  })

  it('says the package state in operator words', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({ package_state: 'PENDING' }),
    ])
    const wrapper = mountPage()
    await settle()
    expect(wrapper.text()).toContain('Collecting')
    expect(wrapper.text()).not.toContain('PENDING')
  })

  it('offers a package download only where the control plane holds the package', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({ error_report_id: 'ready-report', operation: 'first' }),
      errorReportViewFixture({
        error_report_id: 'pending-report',
        operation: 'second',
        package_state: 'PENDING',
      }),
      nodeReport,
    ])
    const wrapper = mountPage()
    await settle()
    const link = wrapper.get('[data-testid="error-report-download-ready-report"]')
    expect(link.attributes('href')).toBe(
      '/api/v1/error-reports/download-package?error_report_id=ready-report',
    )
    expect(link.attributes('download')).toBe('error-report-ready-report.zip')
    expect(link.text()).toBe('')
    expect(wrapper.find('[data-testid="error-report-download-pending-report"]').exists()).toBe(false)
    // A package still on the inference node is retrieved from its detail page first.
    expect(wrapper.find('[data-testid="error-report-download-node-report"]').exists()).toBe(false)
  })

  it('keeps only the crashes when the operator asks for crashes only', async () => {
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="filter-crashes-only"]').setValue(true)
    expect(wrapper.find('[data-testid="error-report-row-node-report"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('unexpected-exception')
  })

  it('filters by plane', async () => {
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="filter-plane"]').setValue(CONTROL_PLANE_PLANE)
    expect(wrapper.find('[data-testid="error-report-row-node-report"]').exists()).toBe(false)
  })

  it('filters by inference node, and still offers one the control plane no longer knows', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture(),
      nodeReport,
      errorReportViewFixture({
        error_report_id: 'gone-report',
        plane: INFERENCE_NODE_PLANE,
        inference_node_id: 'node-gone',
      }),
    ])
    const wrapper = mountPage()
    await settle()
    const options = wrapper.get('[data-testid="filter-inference-node"]').findAll('option')
      .map((option) => option.attributes('value'))
    expect(options).toEqual(['', 'node-1', 'node-gone'])
    expect(wrapper.get('[data-testid="error-report-row-gone-report"]').text())
      .toContain('node-gone')
    await wrapper.get('[data-testid="filter-inference-node"]').setValue('node-1')
    expect(wrapper.findAll('[data-testid^="error-report-row-"]')).toHaveLength(1)
    expect(wrapper.find('[data-testid="error-report-row-node-report"]').exists()).toBe(true)
  })

  it('says when the control plane last sent the list', async () => {
    const wrapper = mountPage()
    await settle()
    // Behind the info icon beside the title, with the exact moment.
    const info = wrapper.get('[data-testid="error-reports-updated"]').attributes('aria-label')
    expect(info).toContain('Every unexpected failure')
    expect(info).toContain('Updated')
    expect(info).toContain('2026-09-06T09:05:01Z')
  })

  it('filters by domain, offering the domains it has actually seen', async () => {
    const wrapper = mountPage()
    await settle()
    const options = wrapper.get('[data-testid="filter-domain"]').findAll('option')
      .map((option) => option.attributes('value'))
    expect(options).toEqual(['', 'inference-services', 'model-weights'])
    await wrapper.get('[data-testid="filter-domain"]').setValue('model-weights')
    expect(wrapper.findAll('[data-testid^="error-report-row-"]')).toHaveLength(1)
  })

  it('asks the control plane for reports older than the oldest row, with the filters in force', async () => {
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="filter-crashes-only"]').setValue(true)
    await wrapper.get('[data-testid="show-older"]').trigger('click')
    await settle()
    expect(listErrorReports).toHaveBeenCalledWith({
      crashes_only: true,
      occurred_before: '2026-09-06T08:00:00Z',
      page_size: 200,
    })
    expect(wrapper.get('[data-testid="show-older"]').text()).toContain('No older error reports')
  })

  it('renders the control plane sentence inline when it refuses to page', async () => {
    vi.mocked(listErrorReports).mockRejectedValue({
      response: { status: 422, data: { detail: 'occurred_before is not a valid timestamp' } },
    })
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="show-older"]').trigger('click')
    await settle()
    expect(wrapper.get('[data-testid="show-older-error"]').text()).toBe(
      'occurred_before is not a valid timestamp',
    )
  })

  it('resets Show older when a filter changes, so the button works again with the new filter', async () => {
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="filter-crashes-only"]').setValue(true)
    vi.mocked(listErrorReports).mockResolvedValue([])
    await wrapper.get('[data-testid="show-older"]').trigger('click')
    await settle()
    expect(wrapper.get('[data-testid="show-older"]').text()).toContain('No older error reports')
    expect(wrapper.get('[data-testid="show-older"]').attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="filter-crashes-only"]').setValue(false)
    await settle()
    expect(wrapper.get('[data-testid="show-older"]').text()).toContain('Show older')
    expect(wrapper.get('[data-testid="show-older"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[data-testid="show-older-error"]').exists()).toBe(false)

    await wrapper.get('[data-testid="show-older"]').trigger('click')
    await settle()
    // Unfiltered, the oldest row currently shown is still the oldest live row: clearing
    // the filter did not smuggle a stale, filtered occurred_before into the next call.
    expect(listErrorReports).toHaveBeenLastCalledWith({
      occurred_before: '2026-09-06T08:00:00Z',
      page_size: 200,
    })
  })

  it('appends older rows and lets a channel row win over a paged duplicate', async () => {
    const wrapper = mountPage()
    await settle()
    const olderOnly = errorReportViewFixture({
      error_report_id: 'older-only',
      occurred_at: '2026-09-06T07:00:00Z',
    })
    // The control plane's page also repeats a row the channel already carries; the
    // channel's copy must still be the one rendered, and it must not duplicate.
    const duplicateOfLive = errorReportViewFixture({ occurred_at: '2026-09-06T06:00:00Z' })
    vi.mocked(listErrorReports).mockResolvedValue([olderOnly, duplicateOfLive])
    await wrapper.get('[data-testid="show-older"]').trigger('click')
    await settle()
    expect(wrapper.findAll('[data-testid^="error-report-row-"]')).toHaveLength(3)
    expect(wrapper.find('[data-testid="error-report-row-older-only"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="show-older"]').text()).toContain('Show older')
    expect(wrapper.get('[data-testid="show-older"]').attributes('disabled')).toBeUndefined()
  })

  it('collapses consecutive rows the operator cannot tell apart into one row with the total count', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({
        error_report_id: 'pull-newest',
        occurred_at: '2026-09-06T09:00:00Z',
        last_occurred_at: '2026-09-06T09:00:00Z',
        error: {
          code: 'model-image-pull-failed',
          message: 'Could not download the container image "registry/image:newest"',
          retryable: true,
          context: {},
        },
      }),
      errorReportViewFixture({
        error_report_id: 'pull-middle',
        occurred_at: '2026-09-06T08:00:00Z',
        error: {
          code: 'model-image-pull-failed',
          message: 'Could not download the container image "registry/image:middle"',
          retryable: true,
          context: {},
        },
      }),
      errorReportViewFixture({
        error_report_id: 'pull-oldest',
        occurred_at: '2026-09-06T07:00:00Z',
        error: {
          code: 'model-image-pull-failed',
          message: 'Could not download the container image "registry/image:oldest"',
          retryable: true,
          context: {},
        },
      }),
    ])
    const wrapper = mountPage()
    await settle()
    // One row where there were three, and the older two are behind it.
    expect(wrapper.findAll('[data-testid^="error-report-row-"]')).toHaveLength(0)
    const group = wrapper.get('[data-testid="error-report-group-pull-newest"]')
    expect(group.find('a').attributes('href')).toBe('/error-reports/pull-newest')
    // The row's icon carries the newest report's message, never an invented summary.
    const message = group.get('[data-testid="error-report-message-pull-newest"]').attributes('aria-label')
    expect(message).toContain('registry/image:newest')
    expect(message).not.toContain('registry/image:oldest')
    const badge = wrapper.get('[data-testid="error-report-group-occurrences-pull-newest"]')
    expect(badge.text()).toContain('×3')
    expect(badge.attributes('title')).toBe(
      '3 failures in 3 error reports, last at 2026-09-06T09:00:00Z',
    )
    const toggle = wrapper.get('[data-testid="error-report-group-toggle-pull-newest"]')
    expect(toggle.attributes('aria-expanded')).toBe('false')
    expect(toggle.attributes('title')).toContain('2 older error reports')
  })

  it('adds the coalesced repeats of every collapsed row into the count', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({
        error_report_id: 'repeated-newest',
        occurred_at: '2026-09-06T09:00:00Z',
        last_occurred_at: '2026-09-06T09:04:00Z',
        occurrence_count: 3,
      }),
      errorReportViewFixture({
        error_report_id: 'repeated-older',
        occurred_at: '2026-09-06T08:00:00Z',
      }),
    ])
    const wrapper = mountPage()
    await settle()
    const badge = wrapper.get('[data-testid="error-report-group-occurrences-repeated-newest"]')
    expect(badge.text()).toContain('×4')
    expect(badge.attributes('title')).toBe(
      '4 failures in 2 error reports, last at 2026-09-06T09:04:00Z',
    )
  })

  it('shows the older rows behind a collapsed row when it is opened, and folds them back', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({
        error_report_id: 'pull-newest',
        occurred_at: '2026-09-06T09:00:00Z',
        error: {
          code: 'model-image-pull-failed',
          message: 'Could not download the container image "registry/image:newest"',
          retryable: true,
          context: {},
        },
      }),
      errorReportViewFixture({
        error_report_id: 'pull-older',
        occurred_at: '2026-09-06T08:00:00Z',
        error: {
          code: 'model-image-pull-failed',
          message: 'Could not download the container image "registry/image:older"',
          retryable: true,
          context: {},
        },
      }),
    ])
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="error-report-group-toggle-pull-newest"]').trigger('click')
    const older = wrapper.get('[data-testid="error-report-row-pull-older"]')
    expect(older.find('a').attributes('href')).toBe('/error-reports/pull-older')
    expect(older.get('[data-testid="error-report-message-pull-older"]').attributes('aria-label')).toContain('registry/image:older')
    expect(older.text()).not.toContain('×') // its own count is 1, so no badge of its own
    // An older row of an opened run sits one step in, under the row that holds it.
    expect(older.get('[data-testid="error-report-icon-pull-older"]').classes()).toContain('ml-6')
    expect(wrapper.get('[data-testid="error-report-group-toggle-pull-newest"]').attributes('aria-expanded')).toBe('true')

    await wrapper.get('[data-testid="error-report-group-toggle-pull-newest"]').trigger('click')
    expect(wrapper.find('[data-testid="error-report-row-pull-older"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="error-report-group-toggle-pull-newest"]').attributes('aria-expanded')).toBe('false')
  })

  it('keeps a collapsed row open while the channel pushes newer rows into it', async () => {
    const pullError = {
      code: 'model-image-pull-failed',
      message: 'Could not download the container image "registry/image:newest"',
      retryable: true,
      context: {},
    }
    const newest = {
      error_report_id: 'pull-newest',
      occurred_at: '2026-09-06T09:00:00Z',
      error: pullError,
    }
    const older = {
      error_report_id: 'pull-older',
      occurred_at: '2026-09-06T08:00:00Z',
      error: pullError,
    }
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture(newest),
      errorReportViewFixture(older),
    ])
    const wrapper = mountPage()
    await settle()
    await wrapper.get('[data-testid="error-report-group-toggle-pull-newest"]').trigger('click')
    expect(wrapper.find('[data-testid="error-report-row-pull-older"]').exists()).toBe(true)

    // A newer report of the same failure arrives on the channel: the group is keyed
    // by what the rows say, not by which report happens to be newest, so it stays
    // open and the newest report becomes the row the operator reads.
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({
        ...newest,
        error_report_id: 'pull-even-newer',
        occurred_at: '2026-09-06T09:30:00Z',
      }),
      errorReportViewFixture(newest),
      errorReportViewFixture(older),
    ])
    await settle()
    expect(wrapper.find('[data-testid="error-report-group-pull-even-newer"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="error-report-group-occurrences-pull-even-newer"]').text())
      .toContain('×3')
    expect(wrapper.find('[data-testid="error-report-row-pull-older"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="error-report-row-pull-newest"]').exists()).toBe(true)
  })

  it('keeps rows apart when a different row sits between two of their kind', async () => {
    liveStats.errorReportInventory = errorReportInventoryFixture([
      errorReportViewFixture({ error_report_id: 'first', occurred_at: '2026-09-06T09:00:00Z' }),
      errorReportViewFixture({
        error_report_id: 'between',
        occurred_at: '2026-09-06T08:00:00Z',
        error: {
          code: 'unclean-shutdown',
          message: 'This inference node did not shut down cleanly',
          retryable: false,
          context: {},
        },
      }),
      errorReportViewFixture({ error_report_id: 'second', occurred_at: '2026-09-06T07:00:00Z' }),
    ])
    const wrapper = mountPage()
    await settle()
    expect(wrapper.findAll('[data-testid^="error-report-group-"]')).toHaveLength(0)
    expect(wrapper.findAll('[data-testid^="error-report-row-"]')).toHaveLength(3)
  })

  describe('More filters', () => {
    const replicaReport = errorReportViewFixture({
      error_report_id: 'replica-report',
      occurred_at: '2026-09-06T08:45:00Z',
      error: { code: 'gpu-vram-drain-timeout', message: 'drain', retryable: false, context: {} },
      involved_object_ids: {
        inference_service_id: 'service-1',
        inference_service_replica_id: 'replica-1',
      },
    })

    it('is always drawn with the count of the finer filters set, zero when none', async () => {
      const wrapper = mountPage()
      await settle()
      expect(wrapper.get('[data-testid="more-filters"]').text()).toContain('More filters')
      expect(wrapper.get('[data-testid="more-filters-count"]').text()).toBe('0')
      expect(listErrorReports).not.toHaveBeenCalled()
    })

    it('opens filtered from the page address and asks the control plane, not the browser', async () => {
      route.query = { inference_service_replica_id: 'replica-1', crashes_only: 'true' }
      vi.mocked(listErrorReports).mockResolvedValue([replicaReport])
      const wrapper = mountPage()
      await settle()
      expect(listErrorReports).toHaveBeenCalledWith({
        inference_service_replica_id: 'replica-1',
        crashes_only: true,
        page_size: 200,
      })
      expect(wrapper.get('[data-testid="more-filters-count"]').text()).toBe('1')
      // The control plane's answer is shown as it came: the browser does not filter it
      // again (the fixture is not a crash, and it still shows).
      const shown = wrapper.findAll('[data-testid^="error-report-row-"]')
      expect(shown).toHaveLength(1)
      expect(shown[0].attributes('data-testid')).toBe('error-report-row-replica-report')
    })

    it('pages the filtered answer with every filter in force', async () => {
      route.query = { error_code: 'gpu-vram-drain-timeout', occurred_after: '2026-09-01T00:00:00.000Z' }
      vi.mocked(listErrorReports).mockResolvedValue([replicaReport])
      const wrapper = mountPage()
      await settle()
      vi.mocked(listErrorReports).mockResolvedValue([])
      await wrapper.get('[data-testid="show-older"]').trigger('click')
      await settle()
      expect(listErrorReports).toHaveBeenLastCalledWith({
        error_code: 'gpu-vram-drain-timeout',
        occurred_after: '2026-09-01T00:00:00.000Z',
        occurred_before: '2026-09-06T08:45:00Z',
        page_size: 200,
      })
      expect(wrapper.get('[data-testid="show-older"]').text()).toContain('No older error reports')
    })

    it('writes a set filter into the page address and asks the control plane again', async () => {
      const wrapper = mountPage()
      await settle()
      await openMoreFilters(wrapper)
      await setInPopover('filter-error-code', 'gpu-vram-drain-timeout')
      expect(routerReplace).toHaveBeenLastCalledWith({ query: { error_code: 'gpu-vram-drain-timeout' } })
      expect(listErrorReports).toHaveBeenLastCalledWith({
        error_code: 'gpu-vram-drain-timeout',
        page_size: 200,
      })
      expect(wrapper.get('[data-testid="more-filters-count"]').text()).toBe('1')

      await wrapper.get('[data-testid="filter-crashes-only"]').setValue(true)
      await settle()
      expect(routerReplace).toHaveBeenLastCalledWith({
        query: { error_code: 'gpu-vram-drain-timeout', crashes_only: 'true' },
      })

      ;(inPopover('more-filters-clear') as unknown as HTMLButtonElement).click()
      await settle()
      expect(routerReplace).toHaveBeenLastCalledWith({ query: { crashes_only: 'true' } })
      expect(wrapper.get('[data-testid="more-filters-count"]').text()).toBe('0')
    })

    it('stores occurred after as the moment the operator picked, in ISO 8601', async () => {
      const wrapper = mountPage()
      await settle()
      await openMoreFilters(wrapper)
      await setInPopover('filter-occurred-after', '2026-09-06T08:00:00')
      const sent = vi.mocked(listErrorReports).mock.lastCall?.[0]
      expect(sent?.occurred_after).toBe(new Date('2026-09-06T08:00:00').toISOString())
      expect(route.query.occurred_after).toBe(sent?.occurred_after)
    })

    it('renders the control plane sentence inline when it refuses the filtered list', async () => {
      route.query = { occurred_after: 'not-a-time' }
      vi.mocked(listErrorReports).mockRejectedValue({
        response: { status: 422, data: { detail: '___probe___ occurred_after is not a date-time' } },
      })
      const wrapper = mountPage()
      await settle()
      expect(wrapper.get('[data-testid="filtered-list-error"]').text()).toBe(
        '___probe___ occurred_after is not a date-time',
      )
    })

    it('offers every deployed service and replica from the inventory, and a removed one a link names', async () => {
      liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture()
      route.query = { inference_service_replica_id: 'replica-gone' }
      const wrapper = mountPage()
      await settle()
      await openMoreFilters(wrapper)
      const services = inPopover('filter-inference-service') as HTMLSelectElement
      expect(services.disabled).toBe(false)
      expect([...services.options].map((option) => option.value)).toEqual(['', 'service-1'])
      const replicas = inPopover('filter-inference-service-replica') as HTMLSelectElement
      const replicaOptions = [...replicas.options]
      expect(replicaOptions.map((option) => option.value)).toEqual(['', 'replica-1', 'replica-gone'])
      expect(replicaOptions[1].textContent).toContain('gpu-host-01')
      expect(replicas.value).toBe('replica-gone')
      expect(document.body.querySelector('[data-testid="filter-inference-service-unavailable"]')).toBeNull()
    })

    it('draws the service and replica filters disabled with the reason when there is nothing to choose', async () => {
      const wrapper = mountPage()
      await settle()
      await openMoreFilters(wrapper)
      for (const name of ['inference-service', 'inference-service-replica']) {
        expect((inPopover(`filter-${name}`) as HTMLSelectElement).disabled).toBe(true)
        expect(inPopover(`filter-${name}-unavailable`).getAttribute('title')).toContain('still loading')
      }
      liveStats.inferenceServiceInventory = inferenceServiceInventoryFixture([])
      await settle()
      expect(inPopover('filter-inference-service-unavailable').getAttribute('title')).toContain(
        'Deploy a model',
      )
    })

    it('asks the control plane again when the channel shows a new or repeated report', async () => {
      route.query = { error_code: 'gpu-vram-drain-timeout' }
      mountPage()
      await settle()
      expect(listErrorReports).toHaveBeenCalledTimes(1)
      liveStats.errorReportInventory = errorReportInventoryFixture([
        errorReportViewFixture(), nodeReport, replicaReport,
      ])
      await settle()
      expect(listErrorReports).toHaveBeenCalledTimes(2)
    })
  })
})
