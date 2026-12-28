/**
 * The segment detail dialog: a reported failure carries its report, and a failed GPU
 * readings lookup shows the control plane's own sentence.
 *
 * Assertions go through `document.body` because the dialog teleports out of the mount point.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import EventSegmentDetailDialog from '@/components/EventSegmentDetailDialog.vue'
import type { TimelineAuditDetails, TimelineEvent } from '@/composables/useStatus'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

const REPORT_ID = '01a0e222-9320-7fbf-b09c-3ec52167e64b'
const INFERENCE_NODE_ID = '395e6528-3469-4f5c-b5c0-88145b71bac4'
const GPU_UUID = 'GPU-1729481e-2dcd-cffc-5447-0d8eb3055c29'

function event(overrides: Partial<TimelineEvent> = {}): TimelineEvent {
  return {
    event_id: 'event-1',
    occurred_at: '2026-09-27T09:11:51Z',
    lane_ids: ['gpu'],
    date: '2026-09-27',
    segment_index: 55,
    title: 'GPU temperature critical',
    severity: 'critical',
    message: 'GPU 0 reached 94 °C.',
    routing_model_id: null,
    inference_node_id: INFERENCE_NODE_ID,
    inference_node_display_name: '___probe___-node',
    gpu_uuid: GPU_UUID,
    error_report_id: null,
    audit: null,
    failed_replica: null,
    ...overrides,
  }
}

let wrapper: VueWrapper | null = null

function mountDialog(events: TimelineEvent[]) {
  wrapper = mount(EventSegmentDetailDialog, {
    props: { open: true, title: 'Events: GPU', description: '27 Sep', events },
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
  return wrapper
}

beforeEach(() => {
  vi.mocked(axios.get).mockReset()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

describe('EventSegmentDetailDialog', () => {
  it('links a failed replica to its deploy profile at the commit and to the files it ran', async () => {
    const replica = {
      inference_service_replica_id: 'replica-1',
      model_catalog_id: 'onprem-ai',
      deploy_profile_path: 'rtx6k/qwen38-27b',
      model_catalog_revision_id: 'c'.repeat(40),
    }
    const dialog = mountDialog([event({ title: 'Model failed', failed_replica: replica })])
    await flushPromises()
    expect(dialog.findAllComponents(RouterLinkStub).map((link) => link.props('to'))).toEqual([
      expect.objectContaining({ name: 'deploy-profile', query: { revision: 'c'.repeat(40) } }),
      { name: 'deployed-profile', params: { deployedProfile: 'replica-1' } },
    ])
  })

  it('says N/A for a failed replica whose deploy no record names', async () => {
    const replica = {
      inference_service_replica_id: 'replica-1',
      model_catalog_id: null,
      deploy_profile_path: null,
      model_catalog_revision_id: null,
    }
    const dialog = mountDialog([event({ failed_replica: replica })])
    await flushPromises()
    expect(dialog.findAllComponents(RouterLinkStub)).toHaveLength(0)
    expect(document.body.querySelector('[data-testid="timeline-event-failed-replica-event-1"]')?.textContent)
      .toMatch(/Deploy profile\s*N\/A\s*Files as deployed\s*N\/A/)
  })

  it('links the error report an event wrote', async () => {
    const dialog = mountDialog([event({ error_report_id: REPORT_ID })])
    await flushPromises()

    const line = document.body.querySelector('[data-testid="timeline-event-error-report-event-1"]')
    expect(line?.textContent).toContain(`Error report: ${REPORT_ID}`)
    const link = dialog.findComponent(RouterLinkStub)
    expect(link.props('to')).toBe(`/error-reports/${REPORT_ID}`)
  })

  it('draws the error report line with N/A on a critical event without a report', async () => {
    mountDialog([event()])
    await flushPromises()

    const line = document.body.querySelector('[data-testid="timeline-event-error-report-event-1"]')
    expect(line?.textContent).toContain('N/A')
  })

  it('shows the control plane\'s detail when the GPU readings cannot be read', async () => {
    const detail = 'No metrics store is configured, so GPU readings are not recorded. Configure one under Configuration, then retry.'
    vi.mocked(axios.get).mockRejectedValue({ response: { status: 503, data: { detail } } })
    mountDialog([event()])
    await flushPromises()

    const button = [...document.body.querySelectorAll('button')].find(
      (element) => (element.textContent ?? '').trim() === 'Show GPU readings',
    )
    expect(button).toBeDefined()
    button!.click()
    await flushPromises()

    expect(vi.mocked(axios.get)).toHaveBeenCalledWith('/api/v1/service-uptime/timeline/gpu-sensors', {
      params: { inference_node_id: INFERENCE_NODE_ID, gpu_uuid: GPU_UUID, at: '2026-09-27T09:11:51Z' },
    })
    const error = document.body.querySelector('[data-testid="timeline-event-gpu-error-event-1"]')
    expect(error?.textContent).toContain(detail)
  })

  it('renders the readings with N/A for a missing value', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: {
        at: '2026-09-27T09:11:51Z',
        inference_node_id: INFERENCE_NODE_ID,
        gpu_uuid: GPU_UUID,
        readings: [
          { label: 'Temperature', value: 94, unit: '°C', verdict: 'critical' },
          { label: 'Memory row remap pending', value: false, unit: null, verdict: 'normal' },
          { label: 'Power', value: null, unit: 'W', verdict: null },
        ],
      },
    })
    mountDialog([event()])
    await flushPromises()
    ;[...document.body.querySelectorAll('button')]
      .find((element) => (element.textContent ?? '').trim() === 'Show GPU readings')!
      .click()
    await flushPromises()

    const grid = document.body.querySelector('[data-testid="timeline-event-gpu-readings-event-1"]')
    expect(grid?.textContent).toContain('94 °C')
    expect(grid?.textContent).toContain('N/A')
    expect(grid?.textContent).toMatch(/remap pending\s*no/)
    expect(grid?.querySelector('.text-red-500')?.textContent).toBe('94 °C')
  })
})


function audit(overrides: Partial<TimelineAuditDetails> = {}): TimelineAuditDetails {
  return {
    audit_log_id: 'a0d1e2f3-0000-4000-8000-000000000001',
    actor_kind: 'user',
    actor_username: '___probe___-operator',
    client_ip: '192.0.2.10',
    outcome: 'succeeded',
    outcome_reason: null,
    deploy_profile_path: 'rtx6k/qwen38-27b',
    model_catalog_id: 'onprem-ai',
    model_catalog_revision_id: 'c'.repeat(40),
    deployed_profile_snapshot_digest: 'tree-___probe___',
    inference_service_id: 'svc-1',
    replicas: [
      {
        inference_service_replica_id: 'replica-1',
        inference_node_id: INFERENCE_NODE_ID,
        inference_node_display_name: '___probe___-node',
        gpu_uuids: [GPU_UUID],
      },
    ],
    ...overrides,
  }
}

describe('EventSegmentDetailDialog audit details', () => {
  it('shows who deployed, from where, the profile, the placements, and links the record', async () => {
    const dialog = mountDialog([
      event({ title: 'Deployed', severity: 'action', gpu_uuid: null, audit: audit() }),
    ])
    await flushPromises()

    const details = document.body.querySelector('[data-testid="timeline-event-audit-event-1"]')
    expect(details?.textContent).toContain('___probe___-operator')
    expect(details?.textContent).toContain('192.0.2.10')
    expect(details?.textContent).toContain('succeeded')
    // The profile is the shared mention: its path, linked to its overview by the pair.
    expect(details?.textContent).toContain('rtx6k/qwen38-27b')
    const profileLink = dialog
      .findAllComponents(RouterLinkStub)
      .find((link) => (link.props('to') as { name?: string }).name === 'deploy-profile')
    expect(profileLink?.props('to')).toEqual({
      name: 'deploy-profile',
      params: { modelCatalogId: 'onprem-ai', deployProfilePath: ['rtx6k', 'qwen38-27b'] },
      query: { revision: 'c'.repeat(40) },
    })
    expect(details?.textContent).toContain(`___probe___-node: ${GPU_UUID}`)
    const recordLink = dialog
      .findAllComponents(RouterLinkStub)
      .find((link) => typeof link.props('to') === 'object' && 'path' in (link.props('to') as object))
    expect(recordLink?.props('to')).toEqual({
      path: '/audit',
      query: { audit_log_id: 'a0d1e2f3-0000-4000-8000-000000000001' },
    })
  })

  it('names a refusal with its reason, and N/A where the record holds nothing', async () => {
    mountDialog([
      event({
        title: 'Undeploy refused',
        severity: 'warning',
        gpu_uuid: null,
        audit: audit({
          outcome: 'refused',
          outcome_reason: 'The inference node is not connected.',
          client_ip: null,
          deploy_profile_path: null,
          model_catalog_id: null,
          replicas: [],
        }),
      }),
    ])
    await flushPromises()

    const details = document.body.querySelector('[data-testid="timeline-event-audit-event-1"]')
    expect(details?.textContent).toContain('refused')
    expect(details?.textContent).toContain('(The inference node is not connected.)')
    const replicas = document.body.querySelector('[data-testid="timeline-event-audit-replicas-event-1"]')
    expect(replicas?.textContent?.trim()).toBe('N/A')
  })

  it('names the control plane when it acted on its own', async () => {
    mountDialog([
      event({ gpu_uuid: null, audit: audit({ actor_kind: 'system', actor_username: null }) }),
    ])
    await flushPromises()

    const details = document.body.querySelector('[data-testid="timeline-event-audit-event-1"]')
    expect(details?.textContent).toContain('The control plane')
  })

  it('draws the audit line with N/A on an event that is not an operator action', async () => {
    mountDialog([event()])
    await flushPromises()

    const line = document.body.querySelector('[data-testid="timeline-event-audit-event-1"]')
    expect(line?.textContent).toContain('Audit record: N/A')
  })
})
