/**
 * The deploy page's notice for a named revision: which revision the form deploys, and
 * "Move to this revision" for each running service of the profile on another one.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'

const liveStats = reactive({
  inferenceServiceInventory: null as unknown,
  subscriptionRefusals: {} as Record<string, string>,
})
vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn(), dismiss: vi.fn() } }))
vi.mock('@/utils/deployProfileRevisions', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/deployProfileRevisions')>()),
  fetchDeployProfileRevisions: vi.fn(),
}))
vi.mock('@/utils/inferenceServiceCommands', () => ({
  redeployInferenceService: vi.fn(async () => ({ warnings: [] })),
}))

import DeployRevisionNotice from '@/components/DeployRevisionNotice.vue'
import { fetchDeployProfileRevisions, type DeployProfileRevisionList } from '@/utils/deployProfileRevisions'
import { redeployInferenceService } from '@/utils/inferenceServiceCommands'

const X3 = '3'.repeat(40)
const X2 = '2'.repeat(40)
const BETWEEN = 'b'.repeat(40)

function listOf(overrides: Partial<DeployProfileRevisionList> = {}): DeployProfileRevisionList {
  const row = (id: string, text: string) => ({
    model_catalog_revision_id: id,
    committed_at: '2026-12-01T09:00:00+00:00',
    subject: text,
    change_type: null,
    scope: null,
    breaking: false,
    text,
    pull_request_number: null,
    commit_url: null,
    pull_request_url: null,
    applied: true,
  })
  return {
    revisions: [row(X3, 'Tune the batch size'), row(X2, 'Story descriptions')],
    read_at_model_catalog_revision_id: X3,
    catalog_current_model_catalog_revision_id: X3,
    current_revision_id: X3,
    deployed_revisions: [],
    history_url: null,
    next_cursor: null,
    ...overrides,
  }
}

/** One running service as the control plane's list answers it. */
function deployed(service: string, revision: string, shownOn: string | null, extra: Record<string, unknown> = {}) {
  return {
    inference_service_id: service,
    routing_model_id: service === 'service-b' ? 'model-b' : 'model-x',
    model_catalog_revision_id: revision,
    shown_on_revision_id: shownOn,
    replica_count: 1,
    deploy_profile_edited: false,
    redeploy_unavailable_reason: null,
    ...extra,
  }
}

function inventoryOf(...replicas: Array<{ id: string; service: string; revision: string; reason?: string | null }>) {
  return {
    generated_at: '2026-12-04T10:00:00Z',
    routing_models_by_id: {},
    inference_nodes_by_id: {
      'node-a': {
        inference_node_id: 'node-a',
        display_name: 'node-a',
        inference_service_replicas_by_id: Object.fromEntries(replicas.map((entry) => [entry.id, {
          inference_service_replica_id: entry.id,
          inference_service_id: entry.service,
          model_catalog_id: 'catalog-a',
          deploy_profile_path: 'gpu-a/model-x',
          model_catalog_revision_id: entry.revision,
          routing_model_id: entry.service === 'service-b' ? 'model-b' : 'model-x',
          deploy_profile_edited: entry.reason != null,
          redeploy_unavailable_reason: entry.reason ?? null,
          removal_requested_at: null,
        }])),
      },
    },
  }
}

let wrapper: VueWrapper | null = null

async function mountNotice(modelCatalogRevisionId = X2) {
  wrapper = mount(DeployRevisionNotice, {
    props: { modelCatalogId: 'catalog-a', deployProfilePath: 'gpu-a/model-x', modelCatalogRevisionId },
    global: { stubs: { InfoHint: { props: ['text'], template: '<span data-testid="info-hint">{{ text }}</span>' } } },
    attachTo: document.body,
  })
  await flushPromises()
  return wrapper
}

const inBody = <T extends HTMLElement = HTMLElement>(testId: string): T | null =>
  document.body.querySelector<T>(`[data-testid="${testId}"]`)

beforeEach(() => {
  liveStats.inferenceServiceInventory = inventoryOf()
  vi.mocked(fetchDeployProfileRevisions).mockReset().mockResolvedValue(listOf())
  vi.mocked(redeployInferenceService).mockClear()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

describe('the deploy page revision notice', () => {
  it('shows a spinner until the control plane answered, and no revision line', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockReturnValue(new Promise(() => {}))
    await mountNotice()

    expect(inBody('deploy-revision-loading')).not.toBeNull()
    expect(inBody('deploy-revision-line')).toBeNull()
  })

  it('names the revision with its date and text, and says it is not the current one', async () => {
    await mountNotice(X2)

    const line = inBody('deploy-revision-line')!.textContent!.replace(/\s+/g, ' ').trim()
    expect(line).toContain('Revision 2222222 of 2026-12-01: Story descriptions')
    expect(inBody('deploy-revision-currency')!.textContent).toContain("This is not the catalog's current revision.")
  })

  it("says so when the revision is the catalog's current one", async () => {
    await mountNotice(X3)

    expect(inBody('deploy-revision-currency')!.textContent).toContain("This is the catalog's current revision.")
  })

  it("says so for the catalog's own commit when it did not change the profile", async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ catalog_current_model_catalog_revision_id: BETWEEN }))
    await mountNotice(BETWEEN)

    expect(inBody('deploy-revision-currency')!.textContent).toContain("This is the catalog's current revision.")
  })

  it('says what a commit that did not change the profile deploys', async () => {
    await mountNotice(BETWEEN)

    const line = inBody('deploy-revision-line')!.textContent!.replace(/\s+/g, ' ')
    expect(line).toContain('is not one of the changes of this profile')
    expect(line).toContain('The control plane checks the revision when you deploy')
  })

  it('offers Move to this revision for a running service on another revision, and moves it after the dialog confirms', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [deployed('service-a', X3, X3, { replica_count: 2 })],
    }))
    await mountNotice(X2)

    expect(inBody('deploy-revision-service-service-a')!.textContent!.replace(/\s+/g, ' ')).toContain('model-x, 2 replicas at revision 3333333')
    inBody<HTMLButtonElement>('deploy-revision-move-service-a')!.click()
    await flushPromises()
    expect(redeployInferenceService).not.toHaveBeenCalled()
    expect(inBody('deploy-revision-move-scope')!.textContent).toContain('revision 2222222')
    expect(inBody('deploy-revision-move-scope')!.textContent).toContain('serves nothing while its new one loads')

    inBody<HTMLButtonElement>('deploy-revision-move-confirm')!.click()
    await flushPromises()

    expect(redeployInferenceService).toHaveBeenCalledWith('service-a', X2)
    expect(inBody('deploy-revision-move-scope')).toBeNull()
  })

  it('does not offer a move for a service already on the revision, by its row or by its own commit', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [deployed('service-a', BETWEEN, X2), deployed('service-b', X2, X2)],
    }))
    await mountNotice(X2)

    expect(inBody('deploy-revision-none-to-move')).not.toBeNull()
    expect(inBody('deploy-revision-move-service-a')).toBeNull()
  })

  it('keeps the move drawn and disabled with the reason for a service that cannot be redeployed', async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [
        deployed('service-a', X3, X3, {
          deploy_profile_edited: true,
          redeploy_unavailable_reason: 'It runs a deploy profile edited at deploy.',
        }),
      ],
    }))
    await mountNotice(X2)

    expect(inBody<HTMLButtonElement>('deploy-revision-move-service-a')!.disabled).toBe(true)
    expect(inBody('deploy-revision-move-unavailable-service-a')!.textContent).toContain('edited at deploy')
  })

  it("keeps the dialog open with the control plane's reason when the move is refused", async () => {
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({
      deployed_revisions: [deployed('service-a', X3, X3)],
    }))
    vi.mocked(redeployInferenceService).mockRejectedValueOnce(
      Object.assign(new Error('refused'), {
        isAxiosError: true,
        response: { status: 422, data: { detail: 'The catalog has not been updated to that revision.' } },
      }),
    )
    await mountNotice(X2)
    inBody<HTMLButtonElement>('deploy-revision-move-service-a')!.click()
    await flushPromises()
    inBody<HTMLButtonElement>('deploy-revision-move-confirm')!.click()
    await flushPromises()

    expect(inBody('deploy-revision-move-error')!.textContent).toContain('The catalog has not been updated to that revision.')
  })

  it('shows the services without waiting for the live inventory, and says when they may not be read', async () => {
    liveStats.inferenceServiceInventory = null
    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ deployed_revisions: [deployed('service-a', X3, X3)] }))
    await mountNotice()
    expect(inBody('deploy-revision-move-service-a')).not.toBeNull()
    wrapper!.unmount()

    vi.mocked(fetchDeployProfileRevisions).mockResolvedValue(listOf({ deployed_revisions: null }))
    await mountNotice()
    expect(inBody('deploy-revision-no-deployments')!.textContent).toContain('cannot read inference services')
  })

  it("shows the control plane's reason when the read fails, and Retry reads again", async () => {
    vi.mocked(fetchDeployProfileRevisions).mockRejectedValueOnce(
      Object.assign(new Error('refused'), {
        isAxiosError: true,
        response: { status: 503, data: { detail: 'The catalog git server does not answer.' } },
      }),
    )
    await mountNotice()
    expect(inBody('deploy-revision-error')!.textContent).toContain('The catalog git server does not answer.')

    inBody<HTMLButtonElement>('deploy-revision-retry')!.click()
    await flushPromises()

    expect(inBody('deploy-revision-error')).toBeNull()
    expect(inBody('deploy-revision-line')).not.toBeNull()
  })
})

describe('the deploy page revision notice and the live inventory', () => {
  it('reads the list again when a replica of the profile changes, and not for the first answer', async () => {
    liveStats.inferenceServiceInventory = null
    await mountNotice()
    liveStats.inferenceServiceInventory = inventoryOf({ id: 'r1', service: 'service-a', revision: X3 })
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(1)

    liveStats.inferenceServiceInventory = inventoryOf({ id: 'r1', service: 'service-a', revision: X2 })
    await flushPromises()
    expect(fetchDeployProfileRevisions).toHaveBeenCalledTimes(2)
  })
})
