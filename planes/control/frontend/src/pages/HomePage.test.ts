import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'
import axios from 'axios'
import HomePage from '@/pages/HomePage.vue'
import { inferenceNodeInventoryEntryFixture } from '@/testing/inferenceNodeInventoryFixture'

// The home screen renders what the control plane already answers on other pages:
// each region shows a spinner until its own answer lands, and never an absence
// marker or a zero before it.
const liveStats = reactive({
  inferenceServiceInventory: null as unknown,
  inferenceNodeInventory: null as unknown,
  alertsSummary: null as unknown,
  subscriptionRefusals: {} as Record<string, string>,
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
  useLiveStatsStore: () => liveStats,
}))

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

let wrapper: VueWrapper | null = null

function mountPage(): VueWrapper {
  wrapper = mount(HomePage, {
    global: { stubs: { RouterLink: RouterLinkStub, TokenUsageBar: true, GpuPowerBar: true, EventSegmentDetailDialog: true } },
  })
  return wrapper
}

beforeEach(() => {
  liveStats.inferenceServiceInventory = null
  liveStats.inferenceNodeInventory = null
  liveStats.alertsSummary = null
  liveStats.subscriptionRefusals = {}
  // The reads never answer: every region is still waiting.
  vi.mocked(axios.get).mockReset().mockImplementation(() => new Promise(() => {}))
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
})

describe('HomePage', () => {
  it('shows a spinner in every region before its answer, and no value', () => {
    const page = mountPage()
    for (const region of ['home-status-models', 'home-status-servers', 'home-status-gpus', 'home-status-alerts', 'home-models', 'home-servers', 'home-events']) {
      const element = page.find(`[data-testid="${region}"]`)
      expect(element.find('[aria-label="Loading"]').exists(), region).toBe(true)
      expect(element.text(), region).not.toContain('N/A')
      expect(element.text(), region).not.toMatch(/No (model|server|events)/)
    }
  })

  it('fills each region from its own answer', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = {
      generated_at: '2026-10-26T10:00:00Z',
      inference_nodes_by_id: {
        'node-1': {
          inference_service_replicas_by_id: {
            // model-a: two replicas, 20 GiB booked each, both measured.
            'replica-a1': {
              routing_model_id: 'model-a',
              desired_gpu_allocations: [{ vram_allocated_bytes: 20 * 1024 ** 3, vram_used_bytes: 19 * 1024 ** 3 }],
            },
            'replica-a2': {
              routing_model_id: 'model-a',
              desired_gpu_allocations: [{ vram_allocated_bytes: 20 * 1024 ** 3, vram_used_bytes: 19 * 1024 ** 3 }],
            },
            // model-b: booked, not measured.
            'replica-b1': {
              routing_model_id: 'model-b',
              desired_gpu_allocations: [{ vram_allocated_bytes: 20 * 1024 ** 3, vram_used_bytes: null }],
            },
          },
        },
      },
      routing_models_by_id: {
        'model-a': {
          routing_model_id: 'model-a', availability: 'SERVING', availability_reason: null,
          serving_replica_count: 2, counted_replica_count: 2, replica_count: 2, inference_node_lost: false,
        },
        'model-b': {
          routing_model_id: 'model-b', availability: 'NOT_SERVING', availability_reason: 'The replica failed',
          serving_replica_count: 0, counted_replica_count: 1, replica_count: 1, inference_node_lost: false,
        },
      },
    }
    liveStats.alertsSummary = { total: 0, critical: 0, warning: 0, updated_at: '2026-10-26T10:00:00Z', evaluation_reachable: true }
    await flushPromises()

    const modelsTile = page.find('[data-testid="home-status-models"]')
    expect(modelsTile.text()).toContain('1')
    expect(modelsTile.text()).toContain('/ 2')
    expect(modelsTile.text()).toContain('1 not serving')
    expect(page.find('[data-testid="home-models"]').text()).toContain('model-b')
    expect(page.find('[data-testid="home-models"]').text()).toContain('Not serving')
    // VRAM in use, summed over the model's replicas; an unmeasured use is the
    // absence marker. The allocation is not shown.
    const models = page.find('[data-testid="home-models"]').text()
    expect(models).toContain('38 GiB')
    expect(models).toContain('N/A')
    expect(models).not.toContain('40 GiB')
    expect(models).not.toContain('20 GiB')
    expect(page.find('[data-testid="home-status-alerts"]').text()).toContain('No active alerts')
    // The node inventory has not answered: its regions still wait.
    expect(page.find('[data-testid="home-servers"] [aria-label="Loading"]').exists()).toBe(true)
  })

  it('shows a server\'s VRAM in use across its GPUs', async () => {
    const page = mountPage()
    const entry = inferenceNodeInventoryEntryFixture()
    liveStats.inferenceNodeInventory = { inference_nodes_by_id: { [entry.inference_node_id]: entry } }
    await flushPromises()
    // The fixture's one GPU uses 61 of 96 GiB.
    expect(page.find('[data-testid="home-servers"] tbody').text()).toContain('64%')
    expect(page.find('[data-testid="home-servers"]').text()).not.toContain('NaN')
  })

  it('shows a refused channel as the reason, never as loading', async () => {
    const page = mountPage()
    liveStats.subscriptionRefusals = { inference_node_inventory: 'Your account lacks the permission to view servers.' }
    await flushPromises()
    const servers = page.find('[data-testid="home-servers"]')
    expect(servers.text()).toContain('Your account lacks the permission to view servers.')
    expect(servers.find('[aria-label="Loading"]').exists()).toBe(false)
  })
})
