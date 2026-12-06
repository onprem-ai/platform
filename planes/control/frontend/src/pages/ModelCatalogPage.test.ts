import { afterEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'

import ModelCatalogPage from './ModelCatalogPage.vue'
import { RouteNames } from '@/router/route-names'
import type { ModelCatalogView } from '@/utils/modelCatalogSources'

const ACME = '0199e1a2-0000-7000-8000-0000000ac3e0'

function catalogView(overrides: Partial<ModelCatalogView> = {}): ModelCatalogView {
  return {
    model_catalog_id: ACME,
    name: 'acme',
    draft_of_model_catalog_id: null,
    source_location: 'https://10.0.4.12/acme/catalog.git',
    git_ref: 'main',
    git_subdirectory: 'profiles',
    enabled: true,
    is_official: false,
    credential_configured: false,
    retained_revisions: 3,
    current_model_catalog_revision_id: '1'.repeat(40),
    deploy_profile_count: 4,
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

const DRAFT = '0199e1a2-0000-7000-8000-0000000d4af7'
const fetchModelCatalogs = vi.fn(async () => [catalogView()])
const createDraft = vi.fn(async (_catalog: string, _name: string) => ({
  model_catalog: catalogView({ model_catalog_id: DRAFT }),
  import_finished: true,
  import_pending_reason: null,
}))
const updateModelCatalog = vi.fn(async (request: { model_catalog_id: string; name?: string }) =>
  catalogView({ name: request.name ?? 'acme' }),
)
vi.mock('@/utils/modelCatalogSources', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogSources')>()),
  fetchModelCatalogs: () => fetchModelCatalogs(),
  fetchModelCatalogGitAccess: async (modelCatalogId: string) => ({
    model_catalog_id: modelCatalogId,
    git_clone_url: `https://192.0.2.10:3443/git/catalogs/${modelCatalogId}.git`,
    git_branch: 'main',
    git_clone_command: `git clone --branch main https://192.0.2.10:3443/git/catalogs/${modelCatalogId}.git`,
    git_push_command: null,
    git_push_accepted: false,
    git_push_refused_reason: '___probe___ fork the catalog',
  }),
  updateModelCatalog: (request: { model_catalog_id: string; name?: string }) => updateModelCatalog(request),
  createDraft: (catalog: string, name: string) => createDraft(catalog, name),
}))

async function mountPage() {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/deployment-catalogs/:modelCatalogId', name: RouteNames.ModelCatalog, component: ModelCatalogPage, props: true },
      { path: '/config/:tab?', name: RouteNames.Config, component: { template: '<div />' } },
      { path: '/models', name: RouteNames.Models, component: { template: '<div />' } },
    ],
  })
  await router.push(`/deployment-catalogs/${ACME}`)
  const wrapper = mount(ModelCatalogPage, {
    props: { modelCatalogId: ACME },
    attachTo: document.body,
    global: { plugins: [router] },
  })
  await flushPromises()
  return wrapper
}

afterEach(() => {
  document.body.innerHTML = ''
  updateModelCatalog.mockClear()
})

describe('ModelCatalogPage', () => {
  it('shows the catalog, its repository and how to reach it with git', async () => {
    const wrapper = await mountPage()
    expect(wrapper.get('[data-testid="model-catalog-title"]').text()).toBe('acme')
    // Upstream and subdirectory appear once: in the editable settings.
    expect(wrapper.get('[data-testid="model-catalog-source"]').text()).not.toContain('https://10.0.4.12/acme/catalog.git')
    expect((wrapper.get('[data-testid="edit-catalog-upstream"]').element as HTMLInputElement).value).toBe('https://10.0.4.12/acme/catalog.git')
    expect((wrapper.get('[data-testid="edit-catalog-subdirectory"]').element as HTMLInputElement).value).toBe('profiles')
    expect(wrapper.get('[data-testid="edit-catalog-clone-url"]').text()).toContain(`git clone --branch main https://192.0.2.10:3443/git/catalogs/${ACME}.git`)
    // The push rule and its next step are behind the clone field's info icon.
    expect(wrapper.get('[data-testid="edit-catalog-clone-url-hint"]').attributes('aria-label')).toContain('Pushes are refused. ___probe___ fork the catalog')
    expect(wrapper.find('[data-testid="edit-catalog-clone-url-copy"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('saves only what changed, and Save waits for a change', async () => {
    const wrapper = await mountPage()
    expect((wrapper.get('[data-testid="edit-catalog-save"]').element as HTMLButtonElement).disabled).toBe(true)
    await new DOMWrapper(wrapper.get('[data-testid="edit-catalog-name"]').element).setValue('acme-models')
    await wrapper.get('[data-testid="model-catalog-settings"]').trigger('submit')
    await flushPromises()
    expect(updateModelCatalog).toHaveBeenCalledWith({ model_catalog_id: ACME, name: 'acme-models' })
    expect(wrapper.get('[data-testid="model-catalog-title"]').text()).toBe('acme-models')
    wrapper.unmount()
  })

  it('moves the catalog to another path, saying it imports again', async () => {
    const wrapper = await mountPage()
    expect(wrapper.find('[data-testid="edit-catalog-reimport-note"]').exists()).toBe(false)
    await new DOMWrapper(wrapper.get('[data-testid="edit-catalog-subdirectory"]').element).setValue('')
    expect(wrapper.find('[data-testid="edit-catalog-reimport-note"]').exists()).toBe(true)
    // Its own card saves it; the Settings card has nothing to save.
    expect((wrapper.get('[data-testid="edit-catalog-save"]').element as HTMLButtonElement).disabled).toBe(true)
    await wrapper.get('[data-testid="model-catalog-upstream"]').trigger('submit')
    await flushPromises()
    expect(updateModelCatalog).toHaveBeenCalledWith({ model_catalog_id: ACME, whole_repository: true })
    wrapper.unmount()
  })

  it('lists the catalog\'s drafts and starts a new one', async () => {
    fetchModelCatalogs.mockResolvedValueOnce([
      catalogView({ source_location: null }),
      catalogView({ model_catalog_id: DRAFT, name: null, draft_of_model_catalog_id: ACME, source_location: null, git_ref: 'drafts/tune-batch' }),
    ])
    const wrapper = await mountPage()
    expect(wrapper.get('[data-testid="model-catalog-draft-list"]').text()).toContain('tune-batch')
    await new DOMWrapper(wrapper.get('[data-testid="new-draft-name"]').element).setValue('try-fp8')
    await wrapper.get('[data-testid="new-draft-create"]').trigger('submit')
    await flushPromises()
    expect(createDraft).toHaveBeenCalledWith(ACME, 'try-fp8')
    wrapper.unmount()
  })
})
