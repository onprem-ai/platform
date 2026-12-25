import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter, RouterView, type Router } from 'vue-router'
import DeployedProfilePage from '@/pages/DeployedProfilePage.vue'
import { RouteNames } from '@/router/route-names'
import {
  listDeployedProfileFiles,
  readDeployedProfileFile,
  type DeployedProfileFileContent,
  type DeployedProfileFiles,
} from '@/utils/deployedProfileCommands'

vi.mock('@/utils/deployedProfileCommands', () => ({ listDeployedProfileFiles: vi.fn(), readDeployedProfileFile: vi.fn() }))

const CodeEditorStub = { props: ['modelValue', 'readonly'], template: '<pre data-testid="code-editor">{{ modelValue }}</pre>' }
const DIGEST = `tree-${'a'.repeat(64)}`
const COMMIT = 'c'.repeat(40)
const GONE = 'The catalog no longer holds the version that was deployed.'

const node = (path: string) => ({
  name: path, path, kind: 'file' as const, size_bytes: 10, language: 'yaml' as const, viewable: true, children: [],
})
const LISTING: DeployedProfileFiles = {
  deployed_profile_snapshot_digest: DIGEST,
  edited_at_deploy: true,
  not_compared_reason: null,
  changes: { 'compose.yaml': 'edited' },
  default_open_path: 'compose.yaml',
  files: [node('ai-deploy.yaml'), node('compose.yaml')],
  catalog_profile: {
    model_catalog_id: 'catalog-1',
    deploy_profile_path: '___probe___/model',
    model_catalog_revision_id: COMMIT,
    unavailable_reason: null,
  },
  deploys_of_these_files: [{
    deployed_at: '2026-01-01T00:00:00Z',
    inference_service_id: 'service-1',
    routing_model_id: '___probe___-model',
    model_catalog_id: 'catalog-1',
    deploy_profile_path: '___probe___/model',
    model_catalog_revision_id: COMMIT,
    removed: true,
  }],
  deploys_of_these_files_total: 1,
}
const content = (path: string, overrides: Partial<DeployedProfileFileContent> = {}): DeployedProfileFileContent => ({
  path, language: 'yaml', content: `content of ${path}`, change: null, diff: null, not_compared_reason: null, ...overrides,
})

let router: Router

async function mountPage(address: string) {
  router = createRouter({
    history: createMemoryHistory(),
    routes: [
      {
        path: '/deployed-profiles/:deployedProfile',
        name: RouteNames.DeployedProfile,
        component: DeployedProfilePage,
        props: (route) => ({ deployedProfile: route.params.deployedProfile, filePath: route.query.file ?? null }),
      },
      { path: '/models/:modelCatalogId/tree/:deployProfilePath+', name: RouteNames.DeployProfile, component: { template: '<div />' } },
    ],
  })
  await router.push(address)
  const page = mount(RouterView, { global: { plugins: [router], stubs: { CodeEditor: CodeEditorStub } } })
  await flushPromises()
  return page
}

beforeEach(() => {
  vi.mocked(listDeployedProfileFiles).mockReset().mockResolvedValue(LISTING)
  vi.mocked(readDeployedProfileFile).mockReset().mockImplementation(async (_digest, path) =>
    path === 'compose.yaml' ? content(path, { change: 'edited', diff: '@@ -1 +1 @@\n-old\n+new' }) : content(path))
})

describe('the files as deployed page', () => {
  it('opens the edited file on its changes, and the switch shows the whole file', async () => {
    const page = await mountPage(`/deployed-profiles/${DIGEST}`)
    expect(page.get('[data-path="compose.yaml"]').text()).toContain('edited')
    expect(page.get('[data-path="ai-deploy.yaml"]').text()).not.toContain('edited')
    expect(page.get('[data-testid="diff-view"]').text()).toContain('+new')

    await page.get('[data-testid="deployed-profile-view-file"]').trigger('mousedown', { button: 0 })
    expect(page.get('[data-testid="code-editor"]').text()).toBe('content of compose.yaml')
  })

  it('says that an unedited file has no changes', async () => {
    const page = await mountPage(`/deployed-profiles/${DIGEST}?file=ai-deploy.yaml`)
    expect(page.get('[data-testid="deployed-profile-no-changes"]').text()).toBe('No changes from the catalog.')
  })

  it('links the original deploy profile at the commit it was deployed from', async () => {
    const page = await mountPage(`/deployed-profiles/${DIGEST}`)
    expect(page.get('[data-testid="deploy-profile-mention"]').attributes('href'))
      .toBe(`/models/catalog-1/tree/___probe___/model?revision=${COMMIT}`)
  })

  it('says that the original was removed, and still shows the files', async () => {
    vi.mocked(listDeployedProfileFiles).mockResolvedValue({
      ...LISTING,
      not_compared_reason: GONE,
      changes: {},
      catalog_profile: { ...LISTING.catalog_profile!, unavailable_reason: 'Its model catalog was removed.' },
    })
    vi.mocked(readDeployedProfileFile).mockImplementation(async (_digest, path) => content(path, { not_compared_reason: GONE }))
    const page = await mountPage(`/deployed-profiles/${DIGEST}`)
    expect(page.get('[data-testid="deployed-profile-original-unavailable"]').text()).toBe('Its model catalog was removed.')
    expect(page.get('[data-testid="deployed-profile-original"]').text()).toContain('ccccccc')
    expect(page.find('[data-testid="deploy-profile-mention"]').exists()).toBe(false)
    expect(page.get('[data-testid="code-editor"]').text()).toBe('content of compose.yaml')

    await page.get('[data-testid="deployed-profile-view-changes"]').trigger('mousedown', { button: 0 })
    expect(page.get('[data-testid="deployed-profile-no-changes"]').text()).toContain(GONE)
  })

  it('takes the id of a replica, and puts the digest in the address without reading twice', async () => {
    await mountPage('/deployed-profiles/replica-1?file=ai-deploy.yaml')
    expect(router.currentRoute.value.fullPath).toBe(`/deployed-profiles/${DIGEST}?file=ai-deploy.yaml`)
    expect(vi.mocked(listDeployedProfileFiles).mock.calls).toEqual([['replica-1']])
    expect(vi.mocked(readDeployedProfileFile).mock.calls).toEqual([[DIGEST, 'ai-deploy.yaml']])
  })

  it('shows that it loads before the answer, and the refusal after', async () => {
    let refuse: (reason: Error) => void = () => {}
    vi.mocked(listDeployedProfileFiles).mockImplementation(() => new Promise((_resolve, reject) => { refuse = reject }))
    const page = await mountPage('/deployed-profiles/___probe___')
    expect(page.text()).not.toContain('N/A')
    expect(page.findAll('.animate-spin').length).toBeGreaterThan(0)
    refuse(new Error('___probe___ unreachable'))
    await flushPromises()
    expect(page.get('[data-testid="deployed-profile-error"]').text()).toContain('___probe___ unreachable')
  })
})
