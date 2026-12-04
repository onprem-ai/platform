/**
 * The Revisions tab: one row per commit that changed the profile, the deployments on
 * the row they run, a Deploy per applied row, and its own loading, failure and retry.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'

const liveStats = reactive({
  inferenceServiceInventory: null as unknown,
  subscriptionRefusals: {} as Record<string, string>,
})
vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
const permissions = reactive({ granted: true })
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ can: () => permissions.granted }) }))
vi.mock('@/utils/deployProfileRevisions', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/deployProfileRevisions')>()),
  fetchDeployProfileRevisions: vi.fn(),
}))
vi.mock('@/utils/modelCatalogSources', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogSources')>()),
  fetchModelCatalogUpdates: vi.fn(async () => ({ last_fetch_status: 'ok', last_fetch_reason: null })),
}))

import DeployProfileRevisions from '@/components/DeployProfileRevisions.vue'
import { RouteNames } from '@/router/route-names'
import {
  fetchDeployProfileRevisions,
  type DeployProfileRevisionList,
  type DeployProfileRevisionRow,
} from '@/utils/deployProfileRevisions'
import { fetchModelCatalogUpdates } from '@/utils/modelCatalogSources'

const NEW = 'e'.repeat(40)
const X3 = '3'.repeat(40)
const X2 = '2'.repeat(40)
const X1 = '1'.repeat(40)
const BETWEEN = 'b'.repeat(40)
const LOST = '0'.repeat(40)
const REPOSITORY = 'https://github.com/acme/deployment-catalog'

function row(id: string, overrides: Partial<DeployProfileRevisionRow> = {}): DeployProfileRevisionRow {
  return {
    model_catalog_revision_id: id,
    committed_at: '2026-12-03T09:00:00+00:00',
    subject: 'fix(catalog): drop shm_size from model-x (#79)',
    change_type: 'fix',
    scope: null,
    breaking: false,
    text: 'Drop shm_size from model-x',
    pull_request_number: 79,
    commit_url: `${REPOSITORY}/commit/${id}`,
    pull_request_url: `${REPOSITORY}/pull/79`,
    applied: true,
    ...overrides,
  }
}

function listOf(overrides: Partial<DeployProfileRevisionList> = {}): DeployProfileRevisionList {
  return {
    revisions: [
      row(X3),
      row(X2, { change_type: 'docs', text: 'Story descriptions', subject: 'docs: story descriptions', pull_request_number: null, pull_request_url: null }),
      row(X1, { change_type: null, text: 'Update model-x by hand', subject: 'Update model-x by hand', pull_request_number: null, pull_request_url: null }),
    ],
    read_at_model_catalog_revision_id: X3,
    catalog_current_model_catalog_revision_id: X3,
    current_revision_id: X3,
    deployed_revisions: [],
    history_url: `${REPOSITORY}/commits/main/gpu-a/model-x`,
    next_cursor: null,
    ...overrides,
  }
}

/** One running service as the control plane's list answers it. */
function deployed(service: string, revision: string, shownOn: string | null, extra: Record<string, unknown> = {}) {
  return {
    inference_service_id: service,
    routing_model_id: 'model-x',
    model_catalog_revision_id: revision,
    shown_on_revision_id: shownOn,
    replica_count: 1,
    deploy_profile_edited: false,
    redeploy_unavailable_reason: null,
    ...extra,
  }
}

function replica(id: string, service: string, revision: string, extra: Record<string, unknown> = {}) {
  return {
    inference_service_replica_id: id,
    inference_service_id: service,
    model_catalog_id: 'catalog-a',
    deploy_profile_path: 'gpu-a/model-x',
    model_catalog_revision_id: revision,
    routing_model_id: 'model-x',
    deploy_profile_edited: false,
    redeploy_unavailable_reason: null,
    removal_requested_at: null,
    ...extra,
  }
}

function inventoryOf(...replicas: ReturnType<typeof replica>[]) {
  return {
    generated_at: '2026-12-04T10:00:00Z',
    routing_models_by_id: {},
    inference_nodes_by_id: {
      'node-a': {
        inference_node_id: 'node-a',
        display_name: 'node-a',
        inference_service_replicas_by_id: Object.fromEntries(replicas.map((entry) => [entry.inference_service_replica_id, entry])),
      },
    },
  }
}

let wrapper: VueWrapper | null = null

async function mountTab(props: Partial<{ builtFromRevisionId: string | null; updateAvailable: boolean | null }> = {}) {
  wrapper = mount(DeployProfileRevisions, {
    props: {
      modelCatalogId: 'catalog-a',
      deployProfilePath: 'gpu-a/model-x',
      builtFromRevisionId: X3,
      updateAvailable: false,
      ...props,
    },
    global: { stubs: { RouterLink: RouterLinkStub, InfoHint: { props: ['text'], template: '<span data-testid="info-hint">{{ text }}</span>' } } },
    attachTo: document.body,
  })
  await flushPromises()
  return wrapper
}

function rowOf(id: string) {
  return wrapper!.get(`[data-testid="deploy-profile-revision-${id}"]`)
}

beforeEach(() => {
  liveStats.inferenceServiceInventory = inventoryOf()
  liveStats.subscriptionRefusals = {}
  permissions.granted = true
  vi.mocked(fetchDeployProfileRevisions).mockReset().mockResolvedValue(listOf())
  vi.mocked(fetchModelCatalogUpdates).mockClear()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

describe('the Revisions tab', () => {
  it('shows a spinner until the control plane answered, and no row, summary or absence marker', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockReturnValue(new Promise(() => {}))
    await mountTab()

    expect(wrapper!.find('[data-testid="deploy-profile-revisions-loading"]').exists()).toBe(true)
    expect(wrapper!.find('[data-testid="deploy-profile-revisions-summary-loading"]').exists()).toBe(true)
    expect(wrapper!.find('[data-testid="deploy-profile-revisions-available"]').exists()).toBe(false)
    expect(wrapper!.text()).not.toContain('N/A')
    expect(wrapper!.text()).not.toContain('Not deployed')
  })

  it('draws one row per revision, newest first, with its date, type, text, pull request and commit', async () => {
    await mountTab()

    expect(fetchDeployProfileRevisions).toHaveBeenCalledWith('catalog-a', 'gpu-a/model-x')
    const rows = wrapper!.findAll('[data-testid^="deploy-profile-revision-"][data-applied]')
    expect(rows.map((entry) => entry.attributes('data-testid'))).toEqual([X3, X2, X1].map((id) => `deploy-profile-revision-${id}`))
    const newest = rowOf(X3)
    expect(newest.text()).toContain('2026-12-03')
    expect(newest.get('[data-testid="deploy-profile-revision-type"]').text()).toBe('Fix')
    expect(newest.get('[data-testid="deploy-profile-revision-text"]').text()).toBe('Drop shm_size from model-x')
    expect(newest.get('[data-testid="deploy-profile-revision-pull-request"] a').attributes('href')).toBe(`${REPOSITORY}/pull/79`)
    const commit = newest.get('[data-testid="deploy-profile-revision-commit"] a')
    expect(commit.text()).toBe('3333333')
    expect(commit.attributes('href')).toBe(`${REPOSITORY}/commit/${X3}`)
    expect(rowOf(X2).get('[data-testid="deploy-profile-revision-type"]').text()).toBe('Docs')
  })

  it('marks what a row has not: no type and no pull request are N/A with the reason', async () => {
    await mountTab()

    const type = rowOf(X1).get('[data-testid="deploy-profile-revision-type"]')
    expect(type.text()).toBe('N/A')
    expect(type.attributes('title')).toContain('no change type')
    expect(rowOf(X1).get('[data-testid="deploy-profile-revision-pull-request"]').text()).toBe('N/A')
  })

  it('shows a commit and a pull request without a page as text, not as links', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      revisions: [row(X3, { commit_url: null, pull_request_url: null })],
      history_url: null,
    }))
    await mountTab()

    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-commit"]').text()).toBe('3333333')
    expect(rowOf(X3).find('[data-testid="deploy-profile-revision-commit"] a').exists()).toBe(false)
    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-pull-request"]').text()).toBe('#79')
    const history = wrapper!.get('[data-testid="deploy-profile-revisions-history"]')
    expect(history.attributes('aria-disabled')).toBe('true')
    expect(history.attributes('href')).toBeUndefined()
    expect(history.attributes('title')).toContain('no repository on github.com')
  })

  it('links the full history of a catalog that follows github.com', async () => {
    await mountTab()

    expect(wrapper!.get('[data-testid="deploy-profile-revisions-history"]').attributes('href'))
      .toBe(`${REPOSITORY}/commits/main/gpu-a/model-x`)
  })

  it("marks the catalog's current revision, and deploys it without naming a revision", async () => {
    await mountTab()

    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-status"]').text()).toContain("Catalog's current")
    expect(rowOf(X2).get('[data-testid="deploy-profile-revision-status"]').text()).not.toContain("Catalog's current")
    // The link is the child of an as-child button: found as the link, not as the button.
    const deployLinkOf = (revision: string) => wrapper!.findAllComponents(RouterLinkStub)
      .find((link) => link.attributes('data-testid') === `deploy-profile-revision-deploy-${revision}`)!
    const current = deployLinkOf(X3)
    expect(current.props('to')).toEqual({ name: RouteNames.Deploy, query: { catalog: 'catalog-a', profile: 'gpu-a/model-x' } })
    const older = deployLinkOf(X2)
    expect(older.props('to')).toEqual({
      name: RouteNames.Deploy,
      query: { catalog: 'catalog-a', profile: 'gpu-a/model-x', revision: X2 },
    })
  })

  it('lists changes not applied yet first, marked Available, with Deploy disabled and the reason', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      revisions: [row(NEW, { applied: false }), row(X3), row(X2)],
      read_at_model_catalog_revision_id: NEW,
    }))
    await mountTab({ updateAvailable: true })

    expect(wrapper!.get('[data-testid="deploy-profile-revisions-available"]').text()).toBe('1 change available, not applied yet.')
    const available = rowOf(NEW)
    expect(available.attributes('data-applied')).toBe('false')
    expect(available.get('[data-testid="deploy-profile-revision-status"]').text()).toContain('Available')
    expect(available.get(`[data-testid="deploy-profile-revision-deploy-${NEW}"]`).attributes('disabled')).toBeDefined()
    expect(available.get('[data-testid="info-hint"]').text()).toContain('Update the catalog first')
    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-status"]').text()).toContain("Catalog's current")
  })

  it('updates the catalog from the tab, tells the page, and reads the list again', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ revisions: [row(NEW, { applied: false }), row(X3)] }))
    await mountTab({ updateAvailable: true })
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(1)

    await wrapper!.get('[data-testid="deploy-profile-revisions-update"]').trigger('click')
    await flushPromises()

    expect(fetchModelCatalogUpdates).toHaveBeenCalledWith('catalog-a')
    expect(wrapper!.emitted('catalogUpdated')).toHaveLength(1)
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(2)
  })

  it('keeps Update catalog drawn and disabled with the reason when there is nothing to apply or no permission', async () => {
    await mountTab()
    const update = wrapper!.get('[data-testid="deploy-profile-revisions-update"]')
    expect(update.attributes('disabled')).toBeDefined()
    expect(update.attributes('title')).toBe('The catalog has no update to apply')
    expect(wrapper!.get('[data-testid="deploy-profile-revisions-available"]').text()).toBe('Every change is applied.')
    wrapper!.unmount()

    permissions.granted = false
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ revisions: [row(NEW, { applied: false }), row(X3)] }))
    await mountTab({ updateAvailable: true })
    const refused = wrapper!.get('[data-testid="deploy-profile-revisions-update"]')
    expect(refused.attributes('disabled')).toBeDefined()
    expect(refused.attributes('title')).toContain('model-catalog:write')
  })

  it('shows a deployment on the row it runs, with its replica count', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [deployed('service-a', X2, X2, { replica_count: 3 })],
    }))
    // The live inventory is not what the tab draws: it stays empty here.
    await mountTab()

    const marker = rowOf(X2).get('[data-testid="deploy-profile-revision-deployed-service-a"]')
    expect(marker.text().replace(/\s+/g, ' ')).toBe('Deployedmodel-x, 3 replicas')
    // On the row itself there is nothing to explain.
    expect(marker.find('[data-testid="info-hint"]').exists()).toBe(false)
    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-status"]').text()).toContain('Not deployed')
    expect(rowOf(X2).get('[data-testid="deploy-profile-revision-status"]').text()).not.toContain('Not deployed')
  })

  it('names the commit a deployment was made at when it is not the row itself', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [deployed('service-a', BETWEEN, X2, { deploy_profile_edited: true })],
    }))
    await mountTab()

    const marker = rowOf(X2).get('[data-testid="deploy-profile-revision-deployed-service-a"]')
    expect(marker.text()).toContain('Deployed')
    expect(marker.text()).toContain(', 1 replica')
    expect(marker.get('[data-testid="info-hint"]').text()).toBe(
      'Deployed at catalog commit bbbbbbb, which did not change this profile. The model runs the profile as this row holds it.',
    )
    expect(marker.text()).toContain('Edited')
  })

  it('shows two services of the profile, each on the row it runs', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [
        deployed('service-a', X2, X2),
        deployed('service-b', X3, X3, { routing_model_id: 'model-x-canary', replica_count: 2 }),
      ],
    }))
    await mountTab()

    expect(rowOf(X2).get('[data-testid="deploy-profile-revision-deployed-service-a"]').text()).toContain(', 1 replica')
    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-deployed-service-b"]').text()).toContain('model-x-canary')
    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-deployed-service-b"]').text()).toContain(', 2 replicas')
  })

  it('lists replicas at a commit the list does not hold under the table', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [deployed('service-a', LOST, null)],
    }))
    await mountTab()

    const unlisted = wrapper!.get('[data-testid="deploy-profile-revisions-unlisted"]')
    expect(unlisted.text()).toContain('model-x')
    expect(unlisted.text()).toContain('0000000')
  })

  it('draws only the services the control plane answered, whatever the live inventory holds', async () => {
    // The live inventory shows a deploy first; the list is read again right after.
    liveStats.inferenceServiceInventory = inventoryOf(replica('r1', 'service-a', BETWEEN))
    await mountTab()

    expect(wrapper!.find('[data-testid="deploy-profile-revisions-unlisted"]').exists()).toBe(false)
    expect(wrapper!.find('[data-testid="deploy-profile-revision-deployed-service-a"]').exists()).toBe(false)
  })

  it('shows the deployments without waiting for the live inventory', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ deployed_revisions: [deployed('service-a', X2, X2)] }))
    liveStats.inferenceServiceInventory = null
    await mountTab()

    expect(rowOf(X2).find('[data-testid="deploy-profile-revision-deployed-service-a"]').exists()).toBe(true)
    expect(rowOf(X3).text()).toContain('Not deployed')
  })

  it('says why Full history cannot open for a catalog that follows no github.com repository', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ history_url: null }))
    await mountTab()

    expect(wrapper!.get('[data-testid="deploy-profile-revisions-history-reason"]').text())
      .toContain('follows no repository on github.com')
  })

  it('says that deployments are not shown when the account cannot read inference services', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ deployed_revisions: null }))
    liveStats.inferenceServiceInventory = null
    await mountTab()

    expect(wrapper!.get('[data-testid="deploy-profile-revisions-no-deployments"]').text())
      .toBe('Deployments are not shown: your account cannot read inference services.')
    expect(rowOf(X3).get('[data-testid="deploy-profile-revision-status"]').text()).not.toContain('Not deployed')
    expect(rowOf(X3).find('[aria-label="Loading the deployments"]').exists()).toBe(false)
  })

  it('keeps the deployments drawn and says they do not update on their own when the live channel is refused', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ deployed_revisions: [deployed('service-a', X2, X2)] }))
    liveStats.subscriptionRefusals = { inference_service_inventory: 'Your account may not read the live inventory.' }
    liveStats.inferenceServiceInventory = null
    await mountTab()

    expect(rowOf(X2).find('[data-testid="deploy-profile-revision-deployed-service-a"]').exists()).toBe(true)
    expect(wrapper!.get('[data-testid="deploy-profile-revisions-inventory-refused"]').text()).toBe(
      'Deployments here do not update on their own: Your account may not read the live inventory. Reload the page to read them again.',
    )
  })

  it('shows no note about the live channel when it is not refused', async () => {
    await mountTab()

    expect(wrapper!.find('[data-testid="deploy-profile-revisions-inventory-refused"]').exists()).toBe(false)
  })

  it("shows the control plane's reason when the read fails, and Retry reads again", async () => {
    vi.mocked(fetchDeployProfileRevisions).mockRejectedValueOnce(
      Object.assign(new Error('refused'), {
        isAxiosError: true,
        response: { status: 503, data: { detail: 'The catalog git server does not answer.' } },
      }),
    )
    await mountTab()

    const failure = wrapper!.get('[data-testid="deploy-profile-revisions-error"]')
    expect(failure.text()).toContain('The catalog git server does not answer.')
    expect(wrapper!.find('[data-testid="deploy-profile-revisions-loading"]').exists()).toBe(false)

    await wrapper!.get('[data-testid="deploy-profile-revisions-retry"]').trigger('click')
    await flushPromises()

    expect(wrapper!.find('[data-testid="deploy-profile-revisions-error"]').exists()).toBe(false)
    expect(wrapper!.find(`[data-testid="deploy-profile-revision-${X3}"]`).exists()).toBe(true)
  })

  it('reads again when the profile was built from another revision, keeping what it shows meanwhile', async () => {
    await mountTab()
    vi.mocked(fetchDeployProfileRevisions).mockReturnValue(new Promise(() => {}))

    await wrapper!.setProps({ builtFromRevisionId: NEW })
    await flushPromises()

    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(2)
    expect(wrapper!.find(`[data-testid="deploy-profile-revision-${X3}"]`).exists()).toBe(true)
    expect(wrapper!.find('[data-testid="deploy-profile-revisions-loading"]').exists()).toBe(false)
  })

  it("reads again when the catalog's update state changes, and not for its first answer", async () => {
    await mountTab({ updateAvailable: null, builtFromRevisionId: null })
    await wrapper!.setProps({ updateAvailable: false, builtFromRevisionId: X3 })
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(1)

    await wrapper!.setProps({ updateAvailable: true })
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(2)
  })

  it("reads again when the profile's replicas change in the live inventory, and not for its first answer", async () => {
    liveStats.inferenceServiceInventory = null
    await mountTab()
    liveStats.inferenceServiceInventory = inventoryOf(replica('r1', 'service-a', X3))
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(1)

    // One more replica: the count on the row is the control plane's, so it is asked again.
    liveStats.inferenceServiceInventory = inventoryOf(replica('r1', 'service-a', X3), replica('r2', 'service-a', X3))
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(2)

    liveStats.inferenceServiceInventory = inventoryOf(replica('r1', 'service-a', X2), replica('r2', 'service-a', X2))
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(3)

    // A replica of another profile changes nothing here.
    liveStats.inferenceServiceInventory = inventoryOf(
      replica('r1', 'service-a', X2),
      replica('r2', 'service-a', X2),
      replica('r9', 'service-z', X2, { deploy_profile_path: 'gpu-a/model-y' }),
    )
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(3)
  })
})
