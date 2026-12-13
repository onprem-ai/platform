import { describe, expect, it, vi, beforeEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'

import type {
  ModelCatalogCheckAllUpdatesResult,
  ModelCatalogView,
} from '@/utils/modelCatalogSources'

const liveStats = reactive({ modelCatalogInventory: null as unknown })
vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))

const push = vi.fn()
vi.mock('vue-router', () => ({ useRouter: () => ({ push }) }))

const fetchModelCatalogs = vi.fn<() => Promise<ModelCatalogView[]>>()
const checkAllModelCatalogUpdates = vi.fn<
  (options: { force?: boolean }) => Promise<ModelCatalogCheckAllUpdatesResult>
>()
vi.mock('@/utils/modelCatalogSources', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogSources')>()),
  fetchModelCatalogGitAccess: async (modelCatalogId: string) => ({
    model_catalog_id: modelCatalogId,
    git_clone_url: `https://192.0.2.10:3443/git/catalogs/${modelCatalogId}.git`,
    git_branch: 'main',
    git_clone_command: `git clone --branch main https://192.0.2.10:3443/git/catalogs/${modelCatalogId}.git`,
    git_push_command: 'git push origin HEAD:main',
    git_push_accepted: true,
    git_push_refused_reason: null,
  }),
  fetchModelCatalogs: () => fetchModelCatalogs(),
  checkAllModelCatalogUpdates: (options: { force?: boolean }) => checkAllModelCatalogUpdates(options),
}))

import ModelCatalogsSettings from './ModelCatalogsSettings.vue'

function mountSettings() {
  return mount(ModelCatalogsSettings, {
    attachTo: document.body,
    global: {
      stubs: {
        // The app's TooltipProvider lives in App.vue, outside this component.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span><slot /></span>' },
      },
    },
  })
}

function byTestId(testId: string): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
}

/** Open a catalog's actions menu from the keyboard (the test window has no PointerEvent). */
async function openActions(modelCatalogId: string): Promise<void> {
  byTestId(`catalog-actions-${modelCatalogId}`)!.dispatchEvent(
    new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }),
  )
  await new Promise((resolve) => setTimeout(resolve, 0))
  await flushPromises()
}

/** Test catalog ids, in the form the control plane generates. */
const ACME = '0199e1a2-0000-7000-8000-0000000ac3e0'
const OFF = '0199e1a2-0000-7000-8000-00000000f0ff'
const OFFICIAL = '0199e1a2-0000-7000-8000-0000000000a1'

function catalogView(overrides: Partial<ModelCatalogView> = {}): ModelCatalogView {
  return {
    model_catalog_id: ACME,
    name: 'acme',
    draft_of_model_catalog_id: null,
    source_location: 'https://10.0.4.12/acme/catalog.git',
    git_ref: 'main',
    git_subdirectory: null,
    enabled: true,
    is_official: false,
    credential_configured: false,
    retained_revisions: 3,
    current_model_catalog_revision_id: '1'.repeat(40),
    deploy_profile_count: 1,
    invalid_deploy_profile_count: 0,
    import_started_at: null,
    last_fetch_started_at: null,
    last_fetch_finished_at: null,
    last_fetch_status: 'ok',
    last_fetch_reason: null,
    available_model_catalog_revision_id: null,
    available_checked_at: null,
    update_available: false,
    last_check_status: null,
    last_check_reason: null,
    ...overrides,
  }
}

describe('ModelCatalogsSettings', () => {
  beforeEach(() => {
    fetchModelCatalogs.mockReset()
    checkAllModelCatalogUpdates.mockReset()
  })

  it('keeps the update action drawn but disabled, saying why, while nothing newer was found', async () => {
    fetchModelCatalogs.mockResolvedValue([catalogView()])
    const wrapper = mountSettings()
    await flushPromises()

    await openActions(ACME)
    expect(byTestId(`catalog-fetch-${ACME}`)!.hasAttribute('data-disabled')).toBe(true)
    expect(byTestId(`catalog-fetch-reason-${ACME}`)!.getAttribute('aria-label')).toContain('Check for updates first')
    wrapper.unmount()
  })

  it('checks every catalog from the one button above the table, however recent the last check', async () => {
    const disabledCatalog = catalogView({ model_catalog_id: OFF, name: 'off', enabled: false })
    fetchModelCatalogs.mockResolvedValue([catalogView(), disabledCatalog])
    checkAllModelCatalogUpdates.mockResolvedValue({
      model_catalogs: [catalogView({ update_available: true, available_model_catalog_revision_id: '2'.repeat(40) }), disabledCatalog],
      check_ran: true,
      checked_model_catalog_ids: [ACME],
      every_catalog_checked_at: null,
    })
    const wrapper = mountSettings()
    await flushPromises()

    const checkAll = wrapper.get('[data-testid="catalog-check-all"]')
    expect(checkAll.attributes('disabled')).toBeUndefined()
    await checkAll.trigger('click')
    await flushPromises()

    expect(checkAllModelCatalogUpdates.mock.calls).toEqual([[{ force: true }]])
    // One status word per row, from the control plane's answer.
    expect(byTestId(`catalog-status-${ACME}`)!.textContent).toContain('Update available')
    expect(byTestId(`catalog-status-${OFF}`)!.textContent).toContain('Disabled')
    wrapper.unmount()
  })

  it('shows each catalog with its ref and subdirectory, so two from one repository differ', async () => {
    const part = catalogView({ model_catalog_id: OFF, name: null, git_ref: 'v1.4', git_subdirectory: 'profiles/rtx6k' })
    fetchModelCatalogs.mockResolvedValue([catalogView(), part])
    const wrapper = mountSettings()
    await flushPromises()

    expect(byTestId(`catalog-upstream-${ACME}`)!.textContent).toContain('10.0.4.12/acme/catalog')
    expect(byTestId(`catalog-upstream-${ACME}`)!.textContent).toContain('main · whole repository')
    expect(byTestId(`catalog-upstream-${OFF}`)!.textContent).toContain('v1.4 · profiles/rtx6k/')
    // A catalog without a name says so, and its id's start tells it apart.
    expect(byTestId(`catalog-${OFF}`)!.textContent).toContain('No name')
    expect(byTestId(`catalog-${OFF}`)!.textContent).toContain(OFF.slice(0, 8))
    wrapper.unmount()
  })

  it('marks official catalogs and shows the upstream host mark, and no default label', async () => {
    const official = catalogView({
      model_catalog_id: OFFICIAL,
      name: null,
      source_location: 'https://github.com/onprem-ai/deployment-catalog',
      git_subdirectory: 'profiles',
      is_official: true,
    })
    fetchModelCatalogs.mockResolvedValue([official, catalogView()])
    const wrapper = mountSettings()
    await flushPromises()
    expect(byTestId(`catalog-official-${OFFICIAL}`)).not.toBeNull()
    expect(byTestId(`catalog-official-${ACME}`)).toBeNull()
    // The row starts with where its commits come from.
    expect(byTestId(`catalog-icon-${OFFICIAL}`)!.querySelector('[aria-label="Upstream on GitHub"]')).not.toBeNull()
    expect(byTestId(`catalog-icon-${ACME}`)!.querySelector('[aria-label="Upstream on a git server"]')).not.toBeNull()
    expect(byTestId(`catalog-${OFFICIAL}`)!.textContent).not.toContain('default')
    // Every catalog can be removed, the official one too.
    await openActions(OFFICIAL)
    expect(byTestId(`catalog-remove-${OFFICIAL}`)!.hasAttribute('data-disabled')).toBe(false)
    wrapper.unmount()
  })

  it('draws one spinner row until the control plane answered, and no absence marker', async () => {
    fetchModelCatalogs.mockReturnValue(new Promise(() => {}))
    const wrapper = mountSettings()
    await flushPromises()
    expect(byTestId('catalogs-loading')).not.toBeNull()
    expect(byTestId('catalogs-empty')).toBeNull()
    wrapper.unmount()
  })

  it('opens the catalog page from a row, and the profile count opens the Models page', async () => {
    fetchModelCatalogs.mockResolvedValue([catalogView()])
    const wrapper = mountSettings()
    await flushPromises()
    byTestId(`catalog-profiles-${ACME}`)!.click()
    expect(push).toHaveBeenCalledWith({ name: 'models', query: { catalog: ACME } })
    byTestId(`catalog-${ACME}`)!.click()
    expect(push).toHaveBeenLastCalledWith({ name: 'model-catalog', params: { modelCatalogId: ACME } })
    wrapper.unmount()
  })

  it('shows a catalog without an upstream as None, with the git mark, and no update to check', async () => {
    const own = catalogView({ model_catalog_id: OFF, name: 'my-drafts', source_location: null })
    fetchModelCatalogs.mockResolvedValue([own])
    const wrapper = mountSettings()
    await flushPromises()
    expect(byTestId(`catalog-upstream-${OFF}`)!.textContent).toContain('None')
    expect(
      byTestId(`catalog-icon-${OFF}`)!.querySelector('[aria-label="No upstream: a git repository on this control plane"]'),
    ).not.toBeNull()
    expect(wrapper.get('[data-testid="catalog-check-all"]').attributes('disabled')).toBeDefined()
    await openActions(OFF)
    expect(byTestId(`catalog-check-${OFF}`)!.hasAttribute('data-disabled')).toBe(true)
    wrapper.unmount()
  })
})
