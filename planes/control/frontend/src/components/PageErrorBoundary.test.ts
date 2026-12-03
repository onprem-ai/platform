import { beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h } from 'vue'
import { mount, RouterLinkStub } from '@vue/test-utils'
import PageErrorBoundary from '@/components/PageErrorBoundary.vue'
import { useCrashReporter } from '@/utils/crashHandlers'
import { CrashReporter, type CrashReport } from '@/utils/crashReports'

vi.mock('vue-sonner', () => ({ toast: { error: vi.fn(() => 'toast-1') } }))
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: vi.fn(), currentRoute: { value: { path: '/servers' } } }),
}))

const Broken = defineComponent({
  name: 'BrokenPage',
  setup() {
    return () => {
      throw new TypeError("___probe___ Cannot read properties of undefined (reading 'gpus')")
    }
  },
})

let submitted: CrashReport[]
let reporter: CrashReporter

beforeEach(() => {
  submitted = []
  reporter = new CrashReporter(async (report) => {
    submitted.push(report)
  })
  useCrashReporter(reporter)
  vi.spyOn(console, 'error').mockImplementation(() => undefined)
  vi.spyOn(console, 'warn').mockImplementation(() => undefined)
})

describe('the page error boundary', () => {
  it('draws the failure and its report id in place of the page that could not render', async () => {
    const wrapper = mount(PageErrorBoundary, {
      slots: { default: () => h(Broken) },
      global: { stubs: { RouterLink: RouterLinkStub } },
    })
    await reporter.settled()
    await wrapper.vm.$nextTick()

    expect(wrapper.find('[data-testid="page-error-boundary"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="page-error-message"]').text()).toContain("reading 'gpus'")
    expect(submitted).toHaveLength(1)
    expect(submitted[0].operation).toBe('render /servers')
    expect(wrapper.find('[data-testid="page-error-report-id"]').text()).toContain(submitted[0].error_report_id)
    expect(wrapper.find('[data-testid="page-error-report-state"]').text()).toContain('saved')
  })

  it("drops the failure when another page is shown, and draws that page", async () => {
    let broken = true
    const wrapper = mount(PageErrorBoundary, {
      props: { pageKey: 'servers' },
      slots: { default: () => (broken ? h(Broken) : h('p', 'the next page')) },
      global: { stubs: { RouterLink: RouterLinkStub } },
    })
    await reporter.settled()
    await wrapper.vm.$nextTick()
    expect(wrapper.find('[data-testid="page-error-boundary"]').exists()).toBe(true)

    broken = false
    await wrapper.setProps({ pageKey: 'models' })

    expect(wrapper.find('[data-testid="page-error-boundary"]').exists()).toBe(false)
    expect(wrapper.text()).toBe('the next page')
  })

  it('draws the page itself when it renders', () => {
    const wrapper = mount(PageErrorBoundary, { slots: { default: () => h('p', 'the page') } })
    expect(wrapper.text()).toBe('the page')
  })
})
