import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'
import DeploymentsPage from '@/pages/DeploymentsPage.vue'
import { setInferenceServiceReplicas, undeployInferenceService } from '@/utils/inferenceServiceCommands'

// The Deployments page draws the control plane's live inventory: a spinner until it
// answers, the deployments with their replicas once it has, and the reason when the
// channel is refused.
const liveStats = reactive({
  inferenceServiceInventory: null as unknown,
  subscriptionRefusals: {} as Record<string, string>,
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
  useLiveStatsStore: () => liveStats,
}))

vi.mock('@/utils/inferenceServiceCommands', () => ({
  undeployInferenceService: vi.fn(async () => undefined),
  setInferenceServiceReplicas: vi.fn(async () => ({})),
  redeployInferenceService: vi.fn(async () => ({ warnings: [] })),
}))

let wrapper: VueWrapper | null = null

function mountPage(): VueWrapper {
  wrapper = mount(DeploymentsPage, { global: { stubs: { RouterLink: RouterLinkStub } }, attachTo: document.body })
  return wrapper
}

beforeEach(() => {
  liveStats.inferenceServiceInventory = null
  liveStats.subscriptionRefusals = {}
  vi.mocked(undeployInferenceService).mockClear()
  vi.mocked(setInferenceServiceReplicas).mockClear()
})

/** One deployment with two replicas, on two servers. */
function twoReplicaSnapshot(removalRequestedAt: string | null = null) {
  const replica = SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1']
  return {
    ...SNAPSHOT,
    inference_nodes_by_id: {
      'node-a': {
        ...SNAPSHOT.inference_nodes_by_id['node-a'],
        inference_service_replicas_by_id: {
          'replica-1': { ...replica, removal_requested_at: removalRequestedAt },
        },
      },
      'node-b': {
        inference_node_id: 'node-b',
        display_name: 'ain-9zz',
        inference_service_replicas_by_id: {
          'replica-2': {
            ...replica,
            inference_service_replica_id: 'replica-2',
            desired_gpu_allocations: [{ gpu_uuid: 'GPU-3333', vram_allocated_bytes: 48 * 1024 ** 3 }],
            removal_requested_at: null,
          },
        },
      },
    },
  }
}

async function confirmInDialog(): Promise<void> {
  const confirm = document.body.querySelector<HTMLButtonElement>('[data-testid="undeploy-dialog-confirm"]')
  expect(confirm).not.toBeNull()
  confirm!.click()
  await flushPromises()
}

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
})

const SNAPSHOT = {
  generated_at: '2026-10-26T10:00:00Z',
  inference_nodes_by_id: {
    'node-a': {
      inference_node_id: 'node-a',
      display_name: 'host-c',
      inference_service_replicas_by_id: {
        'replica-1': {
          inference_service_replica_id: 'replica-1',
          inference_service_id: 'service-1',
          routing_model_id: 'qwen3.8-27b',
          model_catalog_id: 'catalog-a',
          deploy_profile_path: 'qwen3.8-27b--nvfp4',
          model_catalog_revision_id: '5418bca'.padEnd(40, '0'),
          deploy_profile_edited: false,
          redeploy_unavailable_reason: null,
          requested_at: '2026-10-20T10:00:00Z',
          desired_gpu_allocations: [{ gpu_uuid: 'GPU-1111-2222', vram_allocated_bytes: 48 * 1024 ** 3 }],
          deploy_stage: 'BLOCKED',
          deploy_stage_reason: '___probe___ Waiting for model weights',
          serving: false,
        },
      },
    },
  },
  routing_models_by_id: {
    'qwen3.8-27b': {
      routing_model_id: 'qwen3.8-27b', availability: 'NOT_SERVING', availability_reason: 'On host-c: waiting',
      serving_replica_count: 0, counted_replica_count: 1, replica_count: 1, inference_node_lost: false,
    },
  },
}

describe('DeploymentsPage', () => {
  it('shows a spinner until the control plane answers, and no empty-list message', () => {
    const page = mountPage()
    expect(page.find('[aria-label="Loading"]').exists()).toBe(true)
    expect(page.find('[data-testid="deployments-empty"]').exists()).toBe(false)
  })

  it("shows the catalog revision a deployment runs, linking to the profile's Revisions tab", async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = SNAPSHOT
    await flushPromises()

    const revision = page.get('[data-testid="deployment-revision-service-1"]')
    expect(revision.text().replace(/\s+/g, ' ')).toBe('Revision5418bca')
    expect(revision.getComponent(RouterLinkStub).props('to')).toEqual({
      name: 'deploy-profile',
      params: { modelCatalogId: 'catalog-a', deployProfilePath: ['qwen3.8-27b--nvfp4'] },
      query: { tab: 'revisions' },
    })
  })

  it('marks a deployment made before revisions were recorded as N/A, with the reason', async () => {
    const page = mountPage()
    const replica = SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1']
    liveStats.inferenceServiceInventory = {
      ...SNAPSHOT,
      inference_nodes_by_id: {
        'node-a': {
          ...SNAPSHOT.inference_nodes_by_id['node-a'],
          inference_service_replicas_by_id: { 'replica-1': { ...replica, model_catalog_revision_id: null } },
        },
      },
    }
    await flushPromises()

    const revision = page.get('[data-testid="deployment-revision-service-1"]')
    expect(revision.text().replace(/\s+/g, ' ')).toBe('RevisionN/A')
    expect(revision.get('[title]').attributes('title')).toContain('before revisions were recorded')
  })

  it('says a deployment of a sent profile is in no catalog, and why it takes no replicas here', async () => {
    const page = mountPage()
    const replica = SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1']
    liveStats.inferenceServiceInventory = {
      ...SNAPSHOT,
      inference_nodes_by_id: {
        'node-a': {
          ...SNAPSHOT.inference_nodes_by_id['node-a'],
          inference_service_replicas_by_id: {
            'replica-1': { ...replica, model_catalog_id: null, model_catalog_revision_id: null },
          },
        },
      },
    }
    await flushPromises()

    const revision = page.get('[data-testid="deployment-revision-service-1"]')
    expect(revision.text()).toContain('N/A (in no catalog)')
    expect(page.get('[data-testid="deployment-add-replicas-service-1"]').attributes('disabled')).toBeDefined()
    expect(page.find('[data-testid="deployment-add-replicas-unavailable-service-1"]').exists()).toBe(true)
  })

  it('lists each deployment with its replicas, server, GPUs and stage', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = SNAPSHOT
    await flushPromises()

    const deployment = page.get('[data-testid="deployment-service-1"]')
    expect(deployment.text()).toContain('qwen3.8-27b')
    expect(deployment.text()).toContain('qwen3.8-27b--nvfp4')
    expect(deployment.text()).toContain('Not serving')
    expect(deployment.text()).toContain('0 of 1 serving')

    const replica = page.get('[data-testid="deployment-replica-replica-1"]')
    expect(replica.text()).toContain('host-c')
    expect(replica.text()).toContain('Blocked')
    expect(replica.text()).toContain('48')
    // The stage's reason is behind its icon, not printed in the row.
    expect(replica.text()).not.toContain('___probe___ Waiting for model weights')
    expect(replica.get('[data-testid="deployment-replica-reason-replica-1"]').attributes('aria-label'))
      .toBe('___probe___ Waiting for model weights')
  })

  it('links a replica\'s server to the Servers page, searched for that server', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = SNAPSHOT
    await flushPromises()

    const link = page.get('[data-testid="deployment-replica-replica-1"]').findComponent(RouterLinkStub)
    expect(link.props('to')).toEqual({ name: 'servers', query: { search: 'host-c' } })
  })

  it('links + to the Deploy page with the deployment\'s service preselected', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = {
      ...SNAPSHOT,
      inference_nodes_by_id: {
        'node-a': {
          ...SNAPSHOT.inference_nodes_by_id['node-a'],
          inference_service_replicas_by_id: {
            'replica-1': {
              ...SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1'],
              model_catalog_id: 'catalog-1',
            },
          },
        },
      },
    }
    await flushPromises()

    const link = page.findAllComponents(RouterLinkStub)
      .find((stub) => stub.attributes('aria-label') === 'Add replicas')
    expect(link).toBeDefined()
    expect(link!.props('to')).toEqual({
      name: 'deploy',
      query: { catalog: 'catalog-1', profile: 'qwen3.8-27b--nvfp4', service: 'service-1' },
    })
  })

  it('says nothing is deployed once the control plane answers with no deployment', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = { ...SNAPSHOT, inference_nodes_by_id: {}, routing_models_by_id: {} }
    await flushPromises()
    expect(page.get('[data-testid="deployments-empty"]').text()).toContain('Nothing is deployed yet')
  })

  it('undeploys the whole deployment after the confirmation', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = twoReplicaSnapshot()
    await flushPromises()

    await page.get('[data-testid="deployment-undeploy-service-1"]').trigger('click')
    await flushPromises()
    expect(document.body.textContent).toContain('Every replica of this deployment (2)')
    expect(undeployInferenceService).not.toHaveBeenCalled()
    await confirmInDialog()

    expect(undeployInferenceService).toHaveBeenCalledWith('service-1')
    expect(setInferenceServiceReplicas).not.toHaveBeenCalled()
  })

  it('undeploys one replica by keeping every other one', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = twoReplicaSnapshot()
    await flushPromises()

    await page.get('[data-testid="deployment-replica-undeploy-replica-1"]').trigger('click')
    await flushPromises()
    expect(document.body.textContent).toContain('The other replicas keep running')
    await confirmInDialog()

    expect(setInferenceServiceReplicas).toHaveBeenCalledWith({
      inference_service_id: 'service-1',
      replicas: [{ inference_node_id: 'node-b', gpu_uuids: ['GPU-3333'] }],
    })
    expect(undeployInferenceService).not.toHaveBeenCalled()
  })

  it('draws Undeploy disabled, with the reason, on a replica being removed', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = twoReplicaSnapshot('2026-10-26T10:00:00Z')
    await flushPromises()

    const button = page.get('[data-testid="deployment-replica-undeploy-replica-1"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(page.find('[data-testid="deployment-replica-undeploy-unavailable-replica-1"]').exists()).toBe(true)
    // The replica still wanted stays undeployable, and the deployment too.
    expect(page.get('[data-testid="deployment-replica-undeploy-replica-2"]').attributes('disabled')).toBeUndefined()
    expect(page.get('[data-testid="deployment-undeploy-service-1"]').attributes('disabled')).toBeUndefined()
  })

  it('shows a refused channel as its reason, never as loading', async () => {
    const page = mountPage()
    liveStats.subscriptionRefusals = { inference_service_inventory: '___probe___ no permission' }
    await flushPromises()
    expect(page.get('[data-testid="deployments-refused"]').text()).toBe('___probe___ no permission')
    expect(page.find('[aria-label="Loading"]').exists()).toBe(false)
  })

  it('marks Redeploy when the deploy profile changed since the deploy, and redeploys the service', async () => {
    const { redeployInferenceService } = await import('@/utils/inferenceServiceCommands')
    const page = mountPage()
    liveStats.inferenceServiceInventory = {
      ...SNAPSHOT,
      inference_nodes_by_id: {
        'node-a': {
          ...SNAPSHOT.inference_nodes_by_id['node-a'],
          inference_service_replicas_by_id: {
            'replica-1': {
              ...SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1'],
              removal_requested_at: null,
              deploy_profile_changed_since_deploy: true,
            },
          },
        },
      },
    }
    await flushPromises()
    const serviceId = SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1'].inference_service_id
    const button = page.get(`[data-testid="deployment-redeploy-${serviceId}"]`)
    expect(button.attributes('title')).toContain('changed since this was deployed')
    await button.trigger('click')
    await flushPromises()
    expect(document.body.querySelector('[data-testid="redeploy-dialog-scope"]')!.textContent).toContain('changed since this was deployed')
    document.body.querySelector<HTMLButtonElement>('[data-testid="redeploy-dialog-confirm"]')!.click()
    await flushPromises()
    expect(redeployInferenceService).toHaveBeenCalledWith(serviceId)
  })

  it('disables Redeploy for a model whose profile was edited at deploy, with the control plane\'s reason', async () => {
    const reason = 'Redeploy is not available: ___probe___ reason from the control plane.'
    const page = mountPage()
    liveStats.inferenceServiceInventory = {
      ...SNAPSHOT,
      inference_nodes_by_id: {
        'node-a': {
          ...SNAPSHOT.inference_nodes_by_id['node-a'],
          inference_service_replicas_by_id: {
            'replica-1': {
              ...SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1'],
              removal_requested_at: null,
              deploy_profile_changed_since_deploy: true,
              deploy_profile_edited: true,
              redeploy_unavailable_reason: reason,
            },
          },
        },
      },
    }
    await flushPromises()
    const serviceId = SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1'].inference_service_id
    const button = page.get(`[data-testid="deployment-redeploy-${serviceId}"]`)
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.attributes('title')).toBe(reason)
    // The catalog's newer version is still shown.
    expect(button.classes()).toContain('text-amber-600')
    expect(page.find(`[data-testid="deployment-redeploy-unavailable-${serviceId}"]`).exists()).toBe(true)
    expect(page.find(`[data-testid="deployment-profile-edited-${serviceId}"]`).exists()).toBe(true)
  })

  it('marks no unedited model as edited, and always offers its profile', async () => {
    const page = mountPage()
    liveStats.inferenceServiceInventory = SNAPSHOT
    await flushPromises()
    const serviceId = SNAPSHOT.inference_nodes_by_id['node-a'].inference_service_replicas_by_id['replica-1'].inference_service_id
    expect(page.find(`[data-testid="deployment-profile-edited-${serviceId}"]`).exists()).toBe(false)
    expect(page.find(`[data-testid="deployment-show-profile-${serviceId}"]`).exists()).toBe(true)
  })
})
