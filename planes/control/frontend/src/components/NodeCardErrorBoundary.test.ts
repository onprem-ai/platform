import { beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h } from 'vue'
import { mount } from '@vue/test-utils'
import NodeCardErrorBoundary from '@/components/NodeCardErrorBoundary.vue'
import { useCrashReporter } from '@/utils/crashHandlers'
import { CrashReporter, type CrashReport } from '@/utils/crashReports'

vi.mock('vue-sonner', () => ({ toast: { error: vi.fn(() => 'toast-1') } }))
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: vi.fn(), currentRoute: { value: { path: '/servers' } } }),
}))

const BrokenCard = defineComponent({
  setup() {
    return () => {
      throw new TypeError("___probe___ Cannot read properties of undefined (reading 'connection_status')")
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

describe('a server card that cannot be drawn', () => {
  it('keeps its place, shows the reason and writes an error report naming the node', async () => {
    const wrapper = mount(NodeCardErrorBoundary, {
      props: { inferenceNodeId: '___probe___-node', inferenceNodeDisplayName: 'gpu-a' },
      slots: { default: () => h(BrokenCard) },
    })
    await reporter.settled()
    await wrapper.vm.$nextTick()

    const card = wrapper.find('[data-testid="node-card-error-___probe___-node"]')
    expect(card.text()).toContain("reading 'connection_status'")
    expect(submitted).toHaveLength(1)
    expect(submitted[0].error_context.component).toContain('___probe___-node')
    expect(card.text()).toContain(submitted[0].error_report_id)
  })
})
