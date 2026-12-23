import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import { readdirSync, readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

// The node filter is always drawn (DEVELOPMENT.md, UI: no conditional
// elements): it lists every inference node from the node inventory, not only
// the nodes an alert happens to be firing on.
const liveStats = reactive({
  inferenceNodeInventory: null as null | { inference_nodes_by_id: Record<string, unknown> },
})
vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
  useLiveStatsStore: () => liveStats,
}))

const auth = reactive({
  permissions: ['alerts:read', 'alerts:write'] as string[],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
})
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

const alertGroups = vi.hoisted(() => ({ value: [] as unknown[] }))
const axiosPost = vi.hoisted(() => vi.fn(async () => ({ data: {} })))
vi.mock('axios', () => ({
  default: {
    get: vi.fn(async () => ({ data: { groups: alertGroups.value, notification_configured: true } })),
    post: axiosPost,
  },
}))
vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))

import AlertsPage from '@/pages/AlertsPage.vue'

function inventoryNode(inferenceNodeId: string, hostname: string) {
  return { inference_node_id: inferenceNodeId, overview: { hostname }, stats: null }
}

function mountPage() {
  return mount(AlertsPage, {
    attachTo: document.body,
    global: {
      stubs: {
        // The tooltip needs the provider the app mounts once at its root.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
      },
    },
  })
}

beforeEach(() => {
  liveStats.inferenceNodeInventory = null
  alertGroups.value = []
  auth.permissions = ['alerts:read', 'alerts:write']
  axiosPost.mockClear()
  document.body.innerHTML = ''
})

describe('AlertsPage node filter', () => {
  it('stays drawn and enabled when no alert fires on any node', async () => {
    liveStats.inferenceNodeInventory = {
      inference_nodes_by_id: {
        'node-a': inventoryNode('node-a', 'gpu-host-01'),
        'node-b': inventoryNode('node-b', 'gpu-host-02'),
      },
    }
    const wrapper = mountPage()
    await flushPromises()
    const trigger = wrapper.get('[data-testid="alerts-node-filter"]')
    expect(trigger.attributes('disabled')).toBeUndefined()
    expect(trigger.attributes('data-disabled')).toBeUndefined()
    expect(wrapper.find('[data-testid="alerts-node-filter-unavailable"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('is drawn disabled, with its reason, while no inference node is registered', async () => {
    liveStats.inferenceNodeInventory = { inference_nodes_by_id: {} }
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.find('[data-testid="alerts-node-filter"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="alerts-node-filter-unavailable"]').attributes('aria-label'))
      .toBe('No inference node is registered with this control plane yet. Add one on the Servers page.')
    wrapper.unmount()
  })

  it('says the list is loading before the node inventory arrives, still drawn', async () => {
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.find('[data-testid="alerts-node-filter"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="alerts-node-filter-unavailable"]').attributes('aria-label'))
      .toBe('The list of inference nodes is still loading.')
    wrapper.unmount()
  })
})

describe('the alert categories', () => {
  // The group names the control plane ships, read from its rule files, so a group
  // added there without a category fails here instead of landing in 'Other'.
  const alertRulesDirectory = join(dirname(fileURLToPath(import.meta.url)), '../../../alert-rules')
  const shippedGroupNames = readdirSync(alertRulesDirectory)
    .filter((file) => file.endsWith('.yaml'))
    .flatMap((file) => [...readFileSync(join(alertRulesDirectory, file), 'utf8').matchAll(/^ {2}- name: (\S+)$/gm)])
    .map((match) => match[1])

  it('puts every shipped alert group in a category, so none lands in Other', async () => {
    expect(shippedGroupNames.length).toBeGreaterThan(0)
    alertGroups.value = shippedGroupNames.map((name) => ({ name, rules: [] }))
    const wrapper = mountPage()
    await flushPromises()

    const headings = wrapper.findAll('h2').map((heading) => heading.text())
    expect(headings).toEqual(['GPUs', 'Models', 'Inference nodes', 'API gateway', 'Control plane'])
    expect(headings).not.toContain('Other')
    wrapper.unmount()
  })
})

function firingRule(name: string, severity: string | null) {
  return {
    name,
    state: 'firing',
    severity,
    is_expected: false,
    for_duration: '5m',
    description: '',
    summary: '',
    expression: '',
    active_alerts: [
      {
        state: 'firing',
        active_at: '2026-11-02T16:43:00Z',
        value: '1',
        labels: severity === null ? {} : { severity },
        annotations: {},
      },
    ],
  }
}

function inactiveRule(name: string) {
  return { ...firingRule(name, 'critical'), state: 'inactive', active_alerts: [] }
}

describe('AlertsPage state summary', () => {
  it('shows every state again when the OK count is clicked', async () => {
    const wrapper = mountPage()
    await flushPromises()
    const filter = () => wrapper.get('[data-testid="alerts-state-filter"]').text()
    expect(filter()).toBe('All states')
    ;(wrapper.vm as unknown as { alertListFilter: string }).alertListFilter = 'critical'
    await flushPromises()
    expect(filter()).toBe('Critical')

    await wrapper.get('[data-testid="alerts-count-ok"]').trigger('click')
    await flushPromises()
    expect(filter()).toBe('All states')
    wrapper.unmount()
  })
})

describe('AlertsPage severity colors and filter', () => {
  beforeEach(() => {
    alertGroups.value = [
      { name: 'inference-node-events', rules: [firingRule('EventsDelayed', 'warning')] },
      {
        name: 'api-gateway-connection',
        rules: [firingRule('GatewayDisconnected', 'critical'), inactiveRule('GatewayHealthy')],
      },
    ]
  })

  it('colors a firing warning amber and a firing critical red, as the title does', async () => {
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="alerts-count-critical"]').classes()).toContain('text-red-500')
    expect(wrapper.get('[data-testid="alerts-count-warning"]').classes()).toContain('text-amber-500')

    const warningBadge = wrapper.get('[data-testid="alerts-category-count-warning"]')
    expect(warningBadge.text()).toBe('1 warning')
    expect(warningBadge.classes()).toContain('text-orange-500')
    const criticalBadge = wrapper.get('[data-testid="alerts-category-count-critical"]')
    expect(criticalBadge.text()).toBe('1 critical')
    expect(criticalBadge.classes()).toContain('text-destructive')
    expect(wrapper.text()).not.toContain('firing')
    wrapper.unmount()
  })

  it('shows only the warnings when the warning count is clicked', async () => {
    const wrapper = mountPage()
    await flushPromises()
    await wrapper.get('[data-testid="alerts-count-warning"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="alerts-state-filter"]').text()).toBe('Warning')
    expect(wrapper.text()).toContain('EventsDelayed')
    expect(wrapper.text()).not.toContain('GatewayDisconnected')
    expect(wrapper.text()).not.toContain('GatewayHealthy')
    wrapper.unmount()
  })

  it('shows only the criticals when the critical count is clicked', async () => {
    const wrapper = mountPage()
    await flushPromises()
    await wrapper.get('[data-testid="alerts-count-critical"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="alerts-state-filter"]').text()).toBe('Critical')
    expect(wrapper.text()).toContain('GatewayDisconnected')
    expect(wrapper.text()).not.toContain('EventsDelayed')
    wrapper.unmount()
  })

  it('puts a rule with no severity under Other, never under Critical or Warning', async () => {
    alertGroups.value = [{ name: 'alerting', rules: [firingRule('NoSeverityRule', null)] }]
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="alerts-count-other"]').text()).toBe('1 Other')
    await wrapper.get('[data-testid="alerts-count-other"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="alerts-state-filter"]').text()).toBe('Other')
    expect(wrapper.text()).toContain('NoSeverityRule')
    wrapper.unmount()
  })
})

describe('AlertsPage acknowledge and silence', () => {
  function acknowledgedRule(name: string) {
    const rule = firingRule(name, 'critical')
    rule.active_alerts[0] = {
      ...rule.active_alerts[0],
      silence: {
        silence_id: '7d1f0c1e-0000-4000-8000-000000000001',
        kind: 'acknowledged',
        created_by: 'dana',
        comment: 'fan swap booked',
        starts_at: '2026-11-02T16:50:00Z',
        ends_at: '2026-11-02T17:05:00Z',
      },
    } as (typeof rule.active_alerts)[0]
    return rule
  }

  it('leaves an acknowledged rule out of the error counts and says who acknowledged it', async () => {
    alertGroups.value = [
      { name: 'gpu-health', rules: [acknowledgedRule('GpuHot'), firingRule('GpuSlow', 'warning')] },
    ]
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.find('[data-testid="alerts-count-critical"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="alerts-count-held"]').text()).toBe('1 Acknowledged or silenced')
    expect(wrapper.get('[data-testid="alert-hold-state"]').text()).toBe('Acknowledged by dana')
    expect(wrapper.text()).toContain('ACKNOWLEDGED')
    expect(wrapper.text()).toContain('fan swap booked')
    wrapper.unmount()
  })

  it('ends an acknowledgement through end-silence', async () => {
    alertGroups.value = [{ name: 'gpu-health', rules: [acknowledgedRule('GpuHot')] }]
    const wrapper = mountPage()
    await flushPromises()
    await wrapper.get('[data-testid="alert-end-hold"]').trigger('click')
    await flushPromises()
    expect(axiosPost).toHaveBeenCalledWith('/api/v1/alerts/end-silence', {
      silence_id: '7d1f0c1e-0000-4000-8000-000000000001',
    })
    wrapper.unmount()
  })

  it('acknowledges an instance with its labels and the note', async () => {
    alertGroups.value = [{ name: 'gpu-health', rules: [firingRule('GpuHot', 'critical')] }]
    const wrapper = mountPage()
    await flushPromises()
    await wrapper.get('[data-testid="alert-acknowledge"]').trigger('click')
    await flushPromises()
    expect(document.querySelector('[data-testid="alert-hold-comment"]')).not.toBeNull()
    ;(wrapper.vm as unknown as { holdDialog: { comment: string } }).holdDialog.comment = 'on it'
    await flushPromises()
    ;(document.querySelector('[data-testid="alert-hold-confirm"]') as HTMLButtonElement).click()
    await flushPromises()
    expect(axiosPost).toHaveBeenCalledWith('/api/v1/alerts/acknowledge', {
      labels: { severity: 'critical' },
      comment: 'on it',
    })
    wrapper.unmount()
  })

  it('draws the buttons disabled, with the reason, without alerts:write', async () => {
    auth.permissions = ['alerts:read']
    alertGroups.value = [{ name: 'gpu-health', rules: [firingRule('GpuHot', 'critical')] }]
    const wrapper = mountPage()
    await flushPromises()
    const acknowledge = wrapper.get('[data-testid="alert-acknowledge"]')
    expect(acknowledge.attributes('disabled')).toBeDefined()
    expect(acknowledge.attributes('title')).toContain('alerts:write')
    wrapper.unmount()
  })
})
