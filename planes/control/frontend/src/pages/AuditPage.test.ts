import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub } from '@vue/test-utils'
import axios from 'axios'
import AuditPage from '@/pages/AuditPage.vue'

// The audit page's Error report column: always drawn (DEVELOPMENT.md, UI). A record
// that wrote a report links it; one that wrote none shows "-" with the control plane's
// reason, never a blank cell and never a reason the browser made up.
vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

const routeQuery: { audit_log_id?: string } = {}
const routerReplace = vi.fn()
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => ({ query: routeQuery }),
  useRouter: () => ({ replace: routerReplace }),
}))

const REPORT_ID = '01a0e222-9320-7fbf-b09c-3ec52167e64b'

function record(overrides: Record<string, unknown>) {
  return {
    audit_log_id: 'record-1',
    occurred_at: '2026-09-27T09:11:51Z',
    actor_kind: 'user',
    actor_user_id: '11111111-1111-1111-1111-111111111111',
    actor_username: '___probe___-admin',
    client_ip: null,
    action: 'inference-node.restart',
    trigger_kind: 'api',
    trigger: { method: 'POST', route: '/api/v1/inference-nodes/restart', request_id: 'r' },
    inference_node_id: null,
    routing_model_id: null,
    targets: [],
    parameters: null,
    outcome: 'refused',
    outcome_reason: 'InferenceNodeDidNotAnswer: no answer within 15s',
    error_report_id: null,
    error_report_absent_reason: null,
    ...overrides,
  }
}

function mountPage() {
  return mount(AuditPage, { global: { stubs: { RouterLink: RouterLinkStub } } })
}

const ACTIONS = ['auth.login', 'control-plane-api-key.create']

function answerGets(actions: Promise<unknown>) {
  vi.mocked(axios.get).mockReset().mockImplementation((url: string) =>
    url === '/api/v1/audit-log/list-actions'
      ? actions
      : Promise.resolve({ data: { inference_nodes: [] } }),
  )
}

beforeEach(() => {
  answerGets(Promise.resolve({ data: { actions: ACTIONS } }))
  vi.mocked(axios.post).mockReset().mockResolvedValue({ data: { records: [], next_cursor: null } })
})

afterEach(() => {
  document.body.innerHTML = ''
  delete routeQuery.audit_log_id
  routerReplace.mockReset()
})

describe('the audit page Error report column', () => {
  it('links the error report a refused attempt wrote', async () => {
    vi.mocked(axios.post).mockReset().mockResolvedValue({
      data: {
        records: [record({ error_report_id: REPORT_ID })],
        next_cursor: null,
      },
    })
    const wrapper = mountPage()
    await flushPromises()

    const cell = wrapper.get('[data-testid="audit-error-report-record-1"]')
    const link = cell.findComponent(RouterLinkStub)
    expect(link.exists()).toBe(true)
    expect(link.props('to')).toBe(`/error-reports/${REPORT_ID}`)
    // The short form a version 7 id is told apart by: its random tail.
    expect(cell.get('[data-testid="short-uuid"]').text()).toBe('2167e64b')
    expect(cell.get('[data-testid="short-uuid-copy"]').attributes('aria-label')).toBe(`Copy ${REPORT_ID}`)
  })

  it('shows "-" with the control plane\'s reason when no report is linked', async () => {
    const reason = 'The command succeeded; no error report is written for a success.'
    vi.mocked(axios.post).mockReset().mockResolvedValue({
      data: {
        records: [record({ outcome: 'succeeded', outcome_reason: null, error_report_absent_reason: reason })],
        next_cursor: null,
      },
    })
    const wrapper = mountPage()
    await flushPromises()

    const cell = wrapper.get('[data-testid="audit-error-report-record-1"]')
    expect(cell.findComponent(RouterLinkStub).exists()).toBe(false)
    expect(cell.text()).toBe('-')
    expect(cell.get('span').attributes('title')).toBe(reason)
  })
})

describe('the audit page outcome column', () => {
  it('shows the outcome inline and keeps its long reason behind the icon', async () => {
    vi.mocked(axios.post).mockReset().mockResolvedValue({ data: { records: [record({})], next_cursor: null } })
    const wrapper = mountPage()
    await flushPromises()

    const row = wrapper.get('[data-testid="audit-outcome-reason-record-1"]').element.closest('td')!
    expect(row.textContent).toContain('refused')
    // The reason is not printed in the row; the icon carries it.
    expect(row.textContent).not.toContain('InferenceNodeDidNotAnswer')
    const icon = wrapper.get('[data-testid="audit-outcome-reason-record-1"]')
    expect(icon.attributes('aria-label')).toBe('InferenceNodeDidNotAnswer: no answer within 15s')
    expect(icon.attributes('data-tone')).toBe('info')
  })

  it('draws no icon for an outcome without a reason', async () => {
    vi.mocked(axios.post).mockReset().mockResolvedValue({
      data: { records: [record({ outcome: 'succeeded', outcome_reason: null })], next_cursor: null },
    })
    const wrapper = mountPage()
    await flushPromises()

    expect(wrapper.find('[data-testid="audit-outcome-reason-record-1"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('succeeded')
  })
})

describe('the audit page action filter', () => {
  it('offers exactly the actions the control plane records', async () => {
    const wrapper = mountPage()
    await flushPromises()

    const select = wrapper.get('[data-testid="audit-filter-action"]')
    const offered = select.findAll('option').map((option) => option.attributes('value'))
    expect(offered).toEqual(['', ...ACTIONS])
    expect(select.attributes('disabled')).toBeUndefined()
  })

  it('stays drawn but disabled, with the reason, when the actions cannot be loaded', async () => {
    answerGets(Promise.reject(new Error('___probe___ the control plane is unreachable')))
    const wrapper = mountPage()
    await flushPromises()

    const select = wrapper.get('[data-testid="audit-filter-action"]')
    expect(select.attributes('disabled')).toBeDefined()
    expect(select.attributes('title')).toContain('___probe___ the control plane is unreachable')
  })
})


describe('the audit page Record filter', () => {
  it('shows every record when the address names none, with Clear disabled', async () => {
    const page = mountPage()
    await flushPromises()

    expect(page.get('[data-testid="audit-filter-record"]').text()).toBe('All records')
    expect(page.get('[data-testid="audit-filter-record-clear"]').attributes('disabled')).toBeDefined()
    expect(vi.mocked(axios.post).mock.calls[0][1]).not.toHaveProperty('audit_log_id')
  })

  it('asks for the one record a Status page link names and opens its detail', async () => {
    routeQuery.audit_log_id = 'record-7'
    vi.mocked(axios.post).mockReset().mockResolvedValue({
      data: { records: [record({ audit_log_id: 'record-7' })], next_cursor: null },
    })

    const page = mountPage()
    await flushPromises()

    expect(vi.mocked(axios.post).mock.calls[0][1]).toMatchObject({ audit_log_id: 'record-7' })
    expect(page.get('[data-testid="audit-filter-record"]').text()).toBe('record-7')
    expect(page.text()).toContain('/api/v1/inference-nodes/restart')

    await page.get('[data-testid="audit-filter-record-clear"]').trigger('click')
    await flushPromises()

    expect(routerReplace).toHaveBeenCalled()
    expect(vi.mocked(axios.post).mock.calls.at(-1)?.[1]).not.toHaveProperty('audit_log_id')
  })
})
