import { afterEach, describe, expect, it, vi } from 'vitest'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

import axios from 'axios'
import type { InferenceServiceInventorySnapshot } from '@/stores/liveStats'
import {
  changeTypeLabel,
  deployedGroups,
  deploymentsSignal,
  fetchDeployProfileRevisions,
  localDate,
  shortRevision,
} from '@/utils/deployProfileRevisions'

const X1 = '1'.repeat(40)
const X2 = '2'.repeat(40)
const BETWEEN = 'b'.repeat(40)

function replica(id: string, service: string, revision: string | null, extra: Record<string, unknown> = {}) {
  return {
    inference_service_replica_id: id,
    inference_service_id: service,
    model_catalog_id: 'catalog-a',
    deploy_profile_path: 'gpu-a/model-x',
    model_catalog_revision_id: revision,
    routing_model_id: service === 'service-b' ? 'model-b' : 'model-a',
    deploy_profile_edited: false,
    redeploy_unavailable_reason: null,
    removal_requested_at: null,
    ...extra,
  }
}

function snapshot(...replicas: ReturnType<typeof replica>[]): InferenceServiceInventorySnapshot {
  return {
    generated_at: '2026-12-04T10:00:00Z',
    routing_models_by_id: {},
    inference_nodes_by_id: {
      'node-a': {
        inference_node_id: 'node-a',
        display_name: 'node-a',
        inference_service_replicas_by_id: Object.fromEntries(
          replicas.map((entry) => [entry.inference_service_replica_id, entry]),
        ),
      },
    },
  } as unknown as InferenceServiceInventorySnapshot
}

afterEach(() => {
  vi.mocked(axios.get).mockReset()
})

describe('changeTypeLabel', () => {
  it('names the types a person reads, and groups the housekeeping ones', () => {
    expect(changeTypeLabel('feat')).toBe('Feature')
    expect(changeTypeLabel('fix')).toBe('Fix')
    expect(changeTypeLabel('perf')).toBe('Performance')
    expect(changeTypeLabel('docs')).toBe('Docs')
    expect(changeTypeLabel('journal')).toBe('Journal')
    for (const type of ['chore', 'refactor', 'style', 'build', 'ci']) {
      expect(changeTypeLabel(type)).toBe('Maintenance')
    }
  })

  it('keeps a type it has no word for as written, and no type as none', () => {
    expect(changeTypeLabel('tune')).toBe('tune')
    expect(changeTypeLabel(null)).toBeNull()
  })
})

describe('deployedGroups', () => {
  it("is the control plane's answer per running service, under the page's names", () => {
    const groups = deployedGroups([
      {
        inference_service_id: 'service-a',
        routing_model_id: 'model-a',
        model_catalog_revision_id: BETWEEN,
        shown_on_revision_id: X2,
        replica_count: 2,
        deploy_profile_edited: true,
        redeploy_unavailable_reason: 'It runs an edited profile.',
      },
    ])

    expect(groups).toEqual([
      {
        inferenceServiceId: 'service-a',
        routingModelId: 'model-a',
        modelCatalogRevisionId: BETWEEN,
        shownOnRevisionId: X2,
        replicaCount: 2,
        edited: true,
        redeployUnavailableReason: 'It runs an edited profile.',
      },
    ])
  })

  it('shows a commit date as the local calendar date', () => {
    const local = new Date(2026, 11, 3, 23, 30)

    expect(localDate(local.toISOString())).toBe('2026-12-03')
  })
})

describe('deploymentsSignal', () => {
  const signal = (...replicas: ReturnType<typeof replica>[]) =>
    deploymentsSignal(snapshot(...replicas), 'catalog-a', 'gpu-a/model-x')

  it('changes when a replica is added, removed or moved to another commit', () => {
    const one = signal(replica('r1', 'service-a', X1))

    expect(signal(replica('r1', 'service-a', X1), replica('r2', 'service-a', X1))).not.toBe(one)
    expect(signal(replica('r1', 'service-a', BETWEEN))).not.toBe(one)
    expect(signal(replica('r1', 'service-a', X1, { removal_requested_at: '2026-12-04T09:00:00Z' }))).not.toBe(one)
  })

  it('does not change with other profiles, other catalogs or the order of the replicas', () => {
    const one = signal(replica('r1', 'service-a', X1), replica('r2', 'service-b', X1))

    expect(
      signal(
        replica('r2', 'service-b', X1),
        replica('r1', 'service-a', X1),
        replica('r3', 'service-c', X1, { deploy_profile_path: 'gpu-a/model-y' }),
        replica('r4', 'service-c', X1, { model_catalog_id: 'catalog-b' }),
      ),
    ).toBe(one)
  })
})

describe('fetchDeployProfileRevisions', () => {
  it('reads every page and answers the rows as one list', async () => {
    const page = (revisions: string[], nextCursor: string | null) => ({
      data: {
        revisions: revisions.map((id) => ({ model_catalog_revision_id: id })),
        read_at_model_catalog_revision_id: X2,
        catalog_current_model_catalog_revision_id: X2,
        current_revision_id: X2,
        deployed_revisions: [],
        history_url: null,
        next_cursor: nextCursor,
      },
    })
    vi.mocked(axios.get).mockResolvedValueOnce(page([X2], X2)).mockResolvedValueOnce(page([X1], null))

    const answer = await fetchDeployProfileRevisions('catalog-a', 'gpu-a/model-x')

    expect(answer.revisions.map((row) => row.model_catalog_revision_id)).toEqual([X2, X1])
    expect(answer.next_cursor).toBeNull()
    expect(vi.mocked(axios.get).mock.calls.map(([, config]) => config?.params)).toEqual([
      { model_catalog_id: 'catalog-a', deploy_profile_path: 'gpu-a/model-x', limit: 200 },
      { model_catalog_id: 'catalog-a', deploy_profile_path: 'gpu-a/model-x', limit: 200, cursor: X2 },
    ])
  })
})

describe('shortRevision', () => {
  it('is the first seven characters of the commit', () => {
    expect(shortRevision('5418bca0123456789')).toBe('5418bca')
  })
})
