import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import StatusPage from '@/pages/StatusPage.vue'

// The Status page renders what the control plane sends: the models in its order, its
// status label, its uptime, and N/A where it sent no value.
vi.mock('axios', () => ({ default: { get: vi.fn() } }))

const DATE = '2026-09-27'

function uptimeDays() {
  return [{
    date: DATE,
    start_segment: 0,
    segments: [
      { status: 'operational', uptime_percent: 100, average_latency_ms: 120, checks: 10, passed: 10, maintenance_checks: 0, message: null },
      { status: 'outage', uptime_percent: 0, average_latency_ms: null, checks: 10, passed: 0, maintenance_checks: 0, message: 'HTTP 503' },
    ],
  }]
}

function model(routingModelId: string, overrides: Record<string, unknown> = {}) {
  return {
    routing_model_id: routingModelId,
    inference_service_ids: ['svc-1'],
    current_status: 'operational',
    current_status_label: 'Operational',
    uptime_percent: 99.5,
    average_latency_ms: 120,
    max_context_tokens: 131072,
    kv_cache_capacity_tokens: 500000,
    surfaces: [{
      request_target: '/v1/chat/completions',
      label: 'Chat completions',
      sublabel: 'POST /v1/chat/completions',
      uptime_percent: 50,
      days: uptimeDays(),
    }],
    latency_days: [{
      date: DATE,
      start_segment: 0,
      segments: [
        { p50_ms: 100, p80_ms: 150, p95_ms: 200, samples: 10 },
        { p50_ms: null, p80_ms: null, p95_ms: null, samples: 0 },
      ],
    }],
    ...overrides,
  }
}

function laneDays(count = 0) {
  return [{
    date: DATE,
    start_segment: 0,
    segments: [
      { count, entries: count > 0 ? [{ title: 'Model unreachable', severity: 'critical', count }] : [] },
      { count: 0, entries: [] },
    ],
  }]
}

const INFERENCE_NODES_PARTIAL_REASON = 'One inference node did not report its events; its lane shows the others.'
const GPU_UNAVAILABLE_REASON = 'No metrics store is configured, so GPU events are not recorded.'

let uptimeResponse: Record<string, unknown>

function respond(url: string) {
  if (url.endsWith('/daily-uptime')) return Promise.resolve({ data: uptimeResponse })
  if (url.endsWith('/events')) {
    return Promise.resolve({
      data: {
        events: [{
          occurred_at: '2026-09-27T09:01:51Z',
          last_occurred_at: '2026-09-27T09:11:51Z',
          occurrence_count: 11,
          routing_model_id: 'model-b',
          inference_service_id: 'svc-1',
          request_target: '/v1/chat/completions',
          reason: 'model_not_available',
          status_code: 503,
          error_message: 'the model did not answer',
        }],
      },
    })
  }
  if (url.endsWith('/timeline')) {
    return Promise.resolve({
      data: {
        segment_minutes: 10,
        timezone: 'UTC',
        lanes: [
          { lane_id: 'inference', label: 'Inference', unavailable_reason: null, partial_reason: null, days: laneDays(1) },
          { lane_id: 'gpu', label: 'GPU', unavailable_reason: GPU_UNAVAILABLE_REASON, partial_reason: null, days: laneDays() },
          { lane_id: 'inference-nodes', label: 'Inference nodes', unavailable_reason: null, partial_reason: INFERENCE_NODES_PARTIAL_REASON, days: laneDays() },
          { lane_id: 'model:model-b', label: 'model-b', unavailable_reason: null, partial_reason: null, days: laneDays(1) },
        ],
        events: [],
      },
    })
  }
  return Promise.reject(new Error(`unexpected GET ${url}`))
}

let wrapper: VueWrapper | null = null

async function mountPage() {
  wrapper = mount(StatusPage, { attachTo: document.body, global: { stubs: { RouterLink: RouterLinkStub } } })
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  localStorage.clear()
  uptimeResponse = {
    segment_minutes: 10,
    timezone: 'UTC',
    kv_cache_capacity_unavailable_reason: null,
    maintenance_unavailable_reason: null,
    // The backend's order; the page must not re-sort it.
    models: [
      model('model-b', { current_status: 'outage', current_status_label: 'Outage since 09:10' }),
      model('model-a', { current_status: 'unchecked', current_status_label: 'Not checked recently' }),
    ],
  }
  vi.mocked(axios.get).mockReset().mockImplementation((url: string) => respond(url))
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
})

describe('the Status page', () => {
  it('renders the model cards in the order the backend sends', async () => {
    const page = await mountPage()
    const ids = page.findAll('[data-testid="status-model-id"]').map((element) => element.text())
    expect(ids).toEqual(['model-b', 'model-a'])
  })

  it('shows the current status label the backend sends', async () => {
    const page = await mountPage()
    const badges = page.findAll('[data-testid="status-model-current-status"]')
    expect(badges[0].text()).toBe('Outage since 09:10')
    expect(badges[1].text()).toBe('Not checked recently')
  })

  it('shows the uptime and capacity the backend sends', async () => {
    const page = await mountPage()
    const card = page.findAll('[data-testid="status-model-card"]')[1]
    expect(card.get('[data-testid="status-model-uptime"]').text()).toBe('99.5% up')
    expect(card.get('[data-testid="status-model-max-context"]').text()).toBe('Max context: 131.1k')
    expect(card.get('[data-testid="status-model-kv-cache"]').text()).toBe('KV cache: 500.0k tokens')
    // The bar's footer shows the surface's uptime from the backend, not one it computed.
    expect(card.text()).toContain('50.00%')
  })

  it('says when planned maintenance cannot be shown, with the backend\'s reason', async () => {
    const reason = 'Deploys, restarts, and undeploys could not be read from the metrics store'
    uptimeResponse = { ...uptimeResponse, maintenance_unavailable_reason: reason }
    const page = await mountPage()
    const line = page.get('[data-testid="status-maintenance-availability"]')
    expect(line.text()).toContain('Planned maintenance is not shown')
    expect(line.get('[data-tone="alert"]').attributes('aria-label')).toBe(reason)
  })

  it('says nothing about planned maintenance while it is shown, as expected', async () => {
    const page = await mountPage()
    expect(page.find('[data-testid="status-maintenance-availability"]').exists()).toBe(false)
  })

  it('shows N/A for a null uptime, latency and capacity, with the backend\'s KV cache reason', async () => {
    const reason = 'The inference node has not reported the engine\'s KV cache yet.'
    uptimeResponse = {
      ...uptimeResponse,
      kv_cache_capacity_unavailable_reason: reason,
      models: [model('model-a', {
        uptime_percent: null,
        average_latency_ms: null,
        max_context_tokens: null,
        kv_cache_capacity_tokens: null,
      })],
    }
    const page = await mountPage()
    const card = page.get('[data-testid="status-model-card"]')
    expect(card.get('[data-testid="status-model-uptime"]').text()).toBe('N/A')
    expect(card.get('[data-testid="status-model-latency"]').text()).toBe('N/A')
    expect(card.get('[data-testid="status-model-max-context"]').text()).toBe('Max context: N/A')
    const kvCache = card.get('[data-testid="status-model-kv-cache"]')
    expect(kvCache.text()).toBe('KV cache: N/A tokens')
    expect(kvCache.attributes('title')).toBe(reason)
  })

  it('starts the failed-checks list collapsed and opens it on click', async () => {
    const page = await mountPage()
    const toggle = page.findAll('button').find((button) => button.text() === 'Failed checks')
    expect(toggle).toBeDefined()
    expect(toggle!.attributes('aria-expanded')).toBe('false')
    const detail = page.get('[data-testid="failed-check-error-open"]')
    expect(detail.isVisible()).toBe(false)

    await toggle!.trigger('click')
    expect(toggle!.attributes('aria-expanded')).toBe('true')
    expect(detail.isVisible()).toBe(true)
  })

  it('keeps a failed check\'s complete error behind its alert icon, in a dialog', async () => {
    const page = await mountPage()
    // The row carries the facts; the failure text is not a paragraph on it.
    expect(page.text()).not.toContain('the model did not answer')
    const icon = page.get('[data-testid="failed-check-error-open"]')
    expect(icon.attributes('aria-label')).toBe('the model did not answer')
    await icon.trigger('click')
    await flushPromises()
    const dialog = document.body.querySelector('[role="dialog"]')
    expect(dialog).not.toBeNull()
    expect(dialog!.textContent).toContain('the model did not answer')
    expect(dialog!.textContent).toContain('model_not_available')
  })

  it('shows each failure with its reason and how often it happened', async () => {
    const page = await mountPage()
    expect(page.text()).toContain('model_not_available')
    const occurrences = page.get('[data-testid="failed-check-occurrences"]')
    expect(occurrences.text()).toContain('11 times')
    expect(occurrences.text()).toContain('first at')
  })

  it('draws the three event lanes, the unavailable one with its reason in the title', async () => {
    const page = await mountPage()
    const labels = page.findAll('[data-testid="events-lane"]').map((lane) => lane.attributes('data-lane-label'))
    expect(labels.slice(0, 3)).toEqual(['Inference', 'GPU', 'Inference nodes'])
    const unavailable = page.findAll('[data-testid="events-lane-unavailable"]')
    expect(unavailable).toHaveLength(1)
    expect(unavailable[0].attributes('title')).toBe(GPU_UNAVAILABLE_REASON)
  })

  it('draws a lane with partial_reason normally, with a warning icon titled with the reason', async () => {
    const page = await mountPage()
    const lane = page.findAll('[data-testid="events-lane"]')
      .find((element) => element.attributes('data-lane-label') === 'Inference nodes')!
    expect(lane.find('[data-testid="events-lane-unavailable"]').exists()).toBe(false)
    expect(lane.get('[data-testid="events-lane-partial"]').attributes('title')).toBe(INFERENCE_NODES_PARTIAL_REASON)
    expect(lane.find('.opacity-40').exists()).toBe(false)
  })

  it('draws a model events lane with empty segments when the timeline has none for it', async () => {
    const page = await mountPage()
    const cards = page.findAll('[data-testid="status-model-card"]')
    const laneOfA = cards[1].get('[data-testid="events-lane"]')
    expect(laneOfA.attributes('data-lane-label')).toBe('Events')
    expect(laneOfA.findAll('[data-testid="events-segment"]')).toHaveLength(2)
  })
})
