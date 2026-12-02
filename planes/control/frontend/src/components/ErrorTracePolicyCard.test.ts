import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub } from '@vue/test-utils'
import axios from 'axios'
import { toast } from 'vue-sonner'
import ErrorTracePolicyCard from '@/components/ErrorTracePolicyCard.vue'
import type { ErrorTraceRuleView } from '@/utils/errorTracePolicyCommands'

vi.mock('axios', () => ({ default: { post: vi.fn() } }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
// The permissions the control plane computes for the Administrator role, as far as
// this component asks; an operator without them gets an empty list.
const ADMINISTRATOR_PERMISSIONS: string[] = ['settings:write']
const auth = {
  permissions: [...ADMINISTRATOR_PERMISSIONS],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
}
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

const GET_PATH = '/api/v1/settings/error-trace-policy/get'
const UPDATE_PATH = '/api/v1/settings/error-trace-policy/update'
const REPORT_ID = '01a0e193-2643-794a-bdfc-eff89004127e'

// Deliberately not a sentence the card could compose: it must show the control
// plane's warning exactly as it came.
const WARNING = '___probe___ warning the control plane computed for this rule'

function storedRule(position: number, overrides: Partial<ErrorTraceRuleView> = {}): ErrorTraceRuleView {
  return {
    position,
    source: 'stored',
    caller: 'ui',
    authentication: 'authenticated',
    status: '404',
    path: `/api/v1/stored-${position}/*`,
    error_report: false,
    audit: true,
    metric: true,
    log_level: 'info',
    warnings: [],
    ...overrides,
  }
}

function defaultRule(position: number, path: string): ErrorTraceRuleView {
  return {
    position,
    source: 'shipped_default',
    caller: '*',
    authentication: 'unauthenticated',
    status: '*',
    path,
    error_report: false,
    audit: true,
    metric: true,
    log_level: 'info',
    warnings: [],
  }
}

const DEFAULTS = (offset: number) => [
  defaultRule(offset + 1, '/default-a'),
  defaultRule(offset + 2, '/default-b'),
  defaultRule(offset + 3, '/default-c'),
  defaultRule(offset + 4, '/default-d'),
]

const POLICY = {
  rules: [
    storedRule(1, { warnings: [WARNING] }),
    storedRule(2, { caller: 'api', status: '4xx' }),
    ...DEFAULTS(2),
  ],
}

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
}

function mountCard() {
  return mount(ErrorTracePolicyCard, {
    attachTo: document.body,
    global: {
      stubs: {
        RouterLink: RouterLinkStub,
        // The app's TooltipProvider lives in App.vue, outside this card.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
      },
    },
  })
}

async function openEditor(): Promise<void> {
  byTestId('error-trace-policy-edit')!.click()
  await flushPromises()
}

function sentRules(): unknown[] {
  const call = vi.mocked(axios.post).mock.calls.find(([path]) => path === UPDATE_PATH)
  return (call?.[1] as { rules: unknown[] }).rules
}

beforeEach(() => {
  auth.permissions = [...ADMINISTRATOR_PERMISSIONS]
  vi.mocked(axios.post).mockReset().mockResolvedValue({ data: POLICY })
  vi.mocked(toast.success).mockReset()
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('ErrorTracePolicyCard', () => {
  it('shows a spinner row and a disabled Edit with a spinner until the control plane answers, and no fallback', async () => {
    let answer!: (value: unknown) => void
    vi.mocked(axios.post).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mountCard()
    await flushPromises()

    expect(axios.post).toHaveBeenCalledWith(GET_PATH, {})
    const loadingRow = byTestId('error-trace-policy-loading')!
    expect(loadingRow.querySelector('.animate-spin')).not.toBeNull()
    expect(loadingRow.textContent!.trim()).toBe('')
    expect(byTestId('error-trace-rule-1')).toBeNull()
    expect(wrapper.text()).not.toContain('N/A')
    expect(wrapper.text()).not.toMatch(/loading/i)
    const edit = byTestId('error-trace-policy-edit') as HTMLButtonElement
    expect(edit.disabled).toBe(true)
    expect(byTestId('error-trace-policy-edit-loading')).not.toBeNull()
    expect(byTestId('error-trace-policy-edit-reason')).toBeNull()

    answer({ data: POLICY })
    await flushPromises()
    expect(byTestId('error-trace-policy-loading')).toBeNull()
    expect((byTestId('error-trace-policy-edit') as HTMLButtonElement).disabled).toBe(false)
    wrapper.unmount()
  })

  it('lists every rule in order and labels the shipped defaults', async () => {
    const wrapper = mountCard()
    await flushPromises()

    const rows = [...document.body.querySelectorAll<HTMLElement>('[data-testid^="error-trace-rule-"]')]
      .filter((row) => /^error-trace-rule-\d+$/.test(row.dataset.testid!))
    expect(rows.map((row) => row.dataset.testid)).toEqual([
      'error-trace-rule-1', 'error-trace-rule-2', 'error-trace-rule-3',
      'error-trace-rule-4', 'error-trace-rule-5', 'error-trace-rule-6',
    ])
    expect(byTestId('error-trace-rule-1')!.textContent).toContain('/api/v1/stored-1/*')
    expect(byTestId('error-trace-rule-1')!.textContent).toContain('404')
    expect(byTestId('error-trace-rule-1-default')).toBeNull()
    expect(byTestId('error-trace-rule-2-default')).toBeNull()
    for (const position of [3, 4, 5, 6]) {
      expect(byTestId(`error-trace-rule-${position}-default`)!.textContent).toBe('Default')
    }
    wrapper.unmount()
  })

  it("shows each rule's warnings beside it with the control plane's sentence", async () => {
    const wrapper = mountCard()
    await flushPromises()

    const warnings = byTestId('error-trace-rule-1-warnings')!
    expect(warnings.textContent).toContain(WARNING)
    expect(warnings.querySelector('svg')).not.toBeNull()
    expect(byTestId('error-trace-rule-2-warnings')).toBeNull()
    wrapper.unmount()
  })

  it('shows a failed read with its reason and its error report, and disables Edit with why', async () => {
    vi.mocked(axios.post).mockRejectedValue({
      response: { status: 500, data: { detail: 'The rules could not be read from the database.', error_report_id: REPORT_ID } },
    })
    const wrapper = mountCard()
    await flushPromises()

    const failure = byTestId('error-trace-policy-load-error')!
    expect(failure.textContent).toContain('The rules could not be read from the database.')
    expect(failure.textContent).toContain(`Error report ${REPORT_ID}`)
    expect(wrapper.getComponent(RouterLinkStub).props('to')).toBe(`/error-reports/${REPORT_ID}`)
    expect(byTestId('error-trace-rule-1')).toBeNull()
    expect(wrapper.text()).not.toContain('N/A')
    expect((byTestId('error-trace-policy-edit') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('error-trace-policy-edit-reason')!.getAttribute('aria-label')).toContain(
      'could not be read',
    )
    wrapper.unmount()
  })

  it('disables Edit for a user who is not an administrator, and says why', async () => {
    auth.permissions = []
    const wrapper = mountCard()
    await flushPromises()

    expect((byTestId('error-trace-policy-edit') as HTMLButtonElement).disabled).toBe(true)
    expect(byTestId('error-trace-policy-edit-reason')!.getAttribute('aria-label')).toContain(
      'needs the permission settings:write',
    )
    expect(byTestId('error-trace-rule-1')).not.toBeNull()
    wrapper.unmount()
  })

  it('opens the editor with the stored rules editable and the defaults below them, read-only', async () => {
    const wrapper = mountCard()
    await flushPromises()
    await openEditor()

    expect(byTestId('error-trace-policy-editor')).not.toBeNull()
    expect((byTestId('error-trace-draft-0-path') as HTMLInputElement).value).toBe('/api/v1/stored-1/*')
    expect((byTestId('error-trace-draft-1-path') as HTMLInputElement).value).toBe('/api/v1/stored-2/*')
    expect(byTestId('error-trace-draft-2')).toBeNull()
    for (const index of [0, 1, 2, 3]) {
      const row = byTestId(`error-trace-draft-default-${index}`)!
      expect(row.textContent).toContain('Default')
      expect(row.querySelector('input')).toBeNull()
    }
    wrapper.unmount()
  })

  it('adds, removes, reorders and edits rules, and saves exactly the stored rules in order', async () => {
    const answer = {
      rules: [storedRule(1, { warnings: ['___probe___ fresh warning'] }), ...DEFAULTS(1)],
    }
    vi.mocked(axios.post).mockImplementation(async (path: string) =>
      ({ data: path === UPDATE_PATH ? answer : POLICY }))
    const wrapper = mountCard()
    await flushPromises()
    await openEditor()

    // Add a rule: it starts with values the administrator can see.
    byTestId('error-trace-policy-add')!.click()
    await flushPromises()
    expect((byTestId('error-trace-draft-2-status') as HTMLInputElement).value).toBe('4xx')
    expect((byTestId('error-trace-draft-2-path') as HTMLInputElement).value).toBe('*')

    // Edit it, move it to the top, and remove the old second rule.
    const status = byTestId('error-trace-draft-2-status') as HTMLInputElement
    status.value = '401,403'
    status.dispatchEvent(new Event('input'))
    byTestId('error-trace-draft-2-metric')!.click()
    await flushPromises()
    byTestId('error-trace-draft-2-up')!.click()
    await flushPromises()
    byTestId('error-trace-draft-1-up')!.click()
    await flushPromises()
    expect((byTestId('error-trace-draft-0-status') as HTMLInputElement).value).toBe('401,403')
    byTestId('error-trace-draft-2-remove')!.click()
    await flushPromises()
    expect(byTestId('error-trace-draft-2')).toBeNull()

    byTestId('error-trace-policy-save')!.click()
    await flushPromises()

    expect(sentRules()).toEqual([
      {
        caller: '*', authentication: 'authenticated', status: '401,403', path: '*',
        error_report: true, audit: true, metric: false, log_level: 'warning',
      },
      {
        caller: 'ui', authentication: 'authenticated', status: '404', path: '/api/v1/stored-1/*',
        error_report: false, audit: true, metric: true, log_level: 'info',
      },
    ])
    expect(byTestId('error-trace-policy-editor')).toBeNull()
    expect(toast.success).toHaveBeenCalled()
    // The table shows the answer, with the warnings the control plane computed.
    expect(byTestId('error-trace-rule-1-warnings')!.textContent).toContain('___probe___ fresh warning')
    expect(byTestId('error-trace-rule-2-default')).not.toBeNull()
    wrapper.unmount()
  })

  it('disables Save with a spinner while saving', async () => {
    const wrapper = mountCard()
    await flushPromises()
    await openEditor()
    vi.mocked(axios.post).mockReturnValue(new Promise(() => {}))
    byTestId('error-trace-policy-save')!.click()
    await flushPromises()
    const save = byTestId('error-trace-policy-save') as HTMLButtonElement
    expect(save.disabled).toBe(true)
    expect(save.querySelector('.animate-spin')).not.toBeNull()
    wrapper.unmount()
  })

  it('shows each 422 problem beside the rule it names and keeps the dialog open', async () => {
    const wrapper = mountCard()
    await flushPromises()
    await openEditor()
    vi.mocked(axios.post).mockRejectedValue({
      response: {
        status: 422,
        data: {
          detail: [
            { loc: ['body', 'rules', 1, 'status'], msg: '___probe___ status is not a code', type: 'value_error' },
            { loc: ['body', 'rules', 0], msg: '___probe___ covered by nothing', type: 'value_error' },
            { loc: ['body'], msg: '___probe___ whole list problem', type: 'value_error' },
          ],
          error_report_id: REPORT_ID,
        },
      },
    })
    byTestId('error-trace-policy-save')!.click()
    await flushPromises()

    expect(byTestId('error-trace-policy-editor')).not.toBeNull()
    expect(byTestId('error-trace-draft-1-problems')!.textContent).toContain(
      'Status: ___probe___ status is not a code',
    )
    expect(byTestId('error-trace-draft-0-problems')!.textContent).toContain('___probe___ covered by nothing')
    expect(byTestId('error-trace-draft-0-problems')!.textContent).not.toContain('status is not a code')
    expect(byTestId('error-trace-policy-problems')!.textContent).toContain('___probe___ whole list problem')
    expect(byTestId('error-trace-policy-save-error')!.textContent).toContain(`Error report ${REPORT_ID}`)
    expect((byTestId('error-trace-policy-save') as HTMLButtonElement).disabled).toBe(false)
    wrapper.unmount()
  })

  it('shows any other save failure in the dialog with its reason and error report', async () => {
    const wrapper = mountCard()
    await flushPromises()
    await openEditor()
    vi.mocked(axios.post).mockRejectedValue({
      response: { status: 403, data: { detail: '___probe___ only administrators', error_report_id: REPORT_ID } },
    })
    byTestId('error-trace-policy-save')!.click()
    await flushPromises()

    const failure = byTestId('error-trace-policy-save-error')!
    expect(failure.textContent).toContain('___probe___ only administrators')
    expect(failure.textContent).toContain(`Error report ${REPORT_ID}`)
    expect(byTestId('error-trace-policy-editor')).not.toBeNull()
    wrapper.unmount()
  })
})
