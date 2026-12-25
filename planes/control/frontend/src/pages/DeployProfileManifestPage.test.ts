import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter, RouterView, type Router } from 'vue-router'
import { createPinia, setActivePinia } from 'pinia'
import { useDeployProfilesStore } from '@/stores/deployProfiles'
import type { ModelCatalogBuildStatus } from '@/utils/modelCatalogDeployProfiles'
import DeployProfileManifestPage from '@/pages/DeployProfileManifestPage.vue'
import { RouteNames } from '@/router/route-names'
import { joinedPath } from '@/router/deploy-profile-routes'
import {
  findDeployProfileByPath,
  listDeployProfileFiles,
  readDeployProfileFile,
  type DeployProfileFileNode,
  type DeployProfileFiles,
} from '@/utils/deployProfileFileCommands'

// The profile's record (`deploy-profiles/get`): the checker's counts and stored result,
// what the download names, and the benchmark files in short.
const STORED_REPORT = { deploy_profile_path: 'rtx6k/converted', problems: [], passed: [], not_checked: [] }
const RECORD = {
  deploy_profile_path: 'rtx6k/converted',
  model_catalog_id: 'builtin',
  display: { name: 'Converted Model', subtitle: null },
  check_errors: 0,
  check_warnings: 2,
  stored_check_result: STORED_REPORT,
  checked_at: '2026-11-08T10:00:00Z',
  benchmark_files: [],
}
const fetchDeployProfileRecord = vi.fn(async (_modelCatalogId: string, _deployProfilePath: string) => RECORD as never)
// The shared deploy profile list: the page reads its catalog's build status from it.
const CURRENT_STATUS: ModelCatalogBuildStatus = {
  model_catalog_id: 'builtin',
  status: 'current',
  rows_from_revision_id: 'a'.repeat(40),
  updating_to_revision_id: null,
  updating_since: null,
  updating_progress: null,
  failure: null,
}
const fetchModelCatalogDeployProfiles = vi.fn(async () => ({
  deployProfiles: [],
  errors: [],
  catalogs: [CURRENT_STATUS],
  filterOptions: {} as never,
}))
vi.mock('@/utils/modelCatalogDeployProfiles', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogDeployProfiles')>()),
  fetchDeployProfileRecord: (modelCatalogId: string, deployProfilePath: string) =>
    fetchDeployProfileRecord(modelCatalogId, deployProfilePath),
  fetchModelCatalogDeployProfiles: () => fetchModelCatalogDeployProfiles(),
}))
// The profile's catalog and the repository it follows.
// The profile's catalog: follows the official upstream unless a test says otherwise.
const catalogUpstream = { value: 'https://github.com/onprem-ai/deployment-catalog' as string | null }
vi.mock('@/utils/modelCatalogSources', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/modelCatalogSources')>()),
  fetchModelCatalogs: async () => [
    {
      model_catalog_id: 'builtin',
      name: 'onprem-ai',
      draft_of_model_catalog_id: null,
      source_location: catalogUpstream.value,
      git_ref: 'main',
      git_subdirectory: 'profiles',
      is_official: catalogUpstream.value !== null,
    },
  ],
}))
// A save is one commit; the page names its base revision and repository paths.
const commitRepositoryFiles = vi.fn(async (change: { model_catalog_id: string }) => ({
  model_catalog_revision_id: 'b'.repeat(40),
  import_finished: true,
  model_catalog: {
    model_catalog_id: change.model_catalog_id,
    name: 'drafts',
    draft_of_model_catalog_id: null,
    source_location: null,
    git_ref: 'main',
    git_subdirectory: null,
    is_official: false,
    last_fetch_status: 'ok',
    last_fetch_reason: null,
  },
  import_pending_reason: null,
}))
vi.mock('@/utils/catalogRepositoryFiles', async (original) => ({
  ...(await original<typeof import('@/utils/catalogRepositoryFiles')>()),
  commitRepositoryFiles: (change: { model_catalog_id: string }) => commitRepositoryFiles(change),
  listRepositoryFiles: vi.fn(),
  duplicateDeployProfile: vi.fn(),
}))
// The dialogs the actions open; each has its own tests.
const InferenceNodeTargetDialogStub = {
  props: ['open', 'config'],
  template: '<div data-testid="download-dialog" :data-open="open" :data-profile="config?.deploy_profile_path ?? \'\'" />',
}
const DeployProfileCheckDialogStub = {
  props: ['open', 'modelCatalogId', 'deployProfilePath', 'profileName', 'storedCheck'],
  template: '<div data-testid="check-dialog" :data-open="open" :data-stored="JSON.stringify(storedCheck)" />',
}

vi.mock('@/utils/deployProfileFileCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/deployProfileFileCommands')>()),
  findDeployProfileByPath: vi.fn(),
  listDeployProfileFiles: vi.fn(),
  readDeployProfileFile: vi.fn(),
}))

// CodeMirror needs a layout engine happy-dom does not have; the page's contract with
// the editor is the text and the language it hands over.
const CodeEditorStub = {
  props: ['modelValue', 'language', 'readonly'],
  emits: ['update:modelValue'],
  template: '<pre data-testid="code-editor" :data-language="language" :data-readonly="readonly">{{ modelValue }}</pre>',
}

function file(path: string, overrides: Partial<DeployProfileFileNode> = {}): DeployProfileFileNode {
  return {
    name: path.split('/').pop() ?? path,
    path,
    kind: 'file',
    size_bytes: 10,
    language: 'yaml',
    viewable: true,
    children: [],
    ...overrides,
  }
}

const LISTING: DeployProfileFiles = {
  model_catalog_id: 'builtin',
  deploy_profile_path: 'rtx6k/converted',
  deploy_profile_display_name: 'Test Model',
  deploy_profile_display_subtitle: '1M context · MTP',
  deploy_profile_display_logo_url: '/api/v1/model-catalog/deploy-profiles/read-logo?model_catalog_id=onprem-ai&deploy_profile_path=___probe___&model_catalog_revision_id=___probe___',
  marker_path: 'ai-deploy.yaml',
  model_catalog_revision_id: 'a'.repeat(40),
  // The control plane chooses the file opened first; the page follows it.
  default_open_path: 'README.md',
  files: [
    {
      name: 'journal',
      path: 'journal',
      kind: 'directory',
      size_bytes: null,
      language: null,
      viewable: false,
      children: [file('journal/notes.md', { language: 'markdown' })],
    },
    file('README.md', { language: 'markdown' }),
    file('ai-deploy.yaml'),
    file('chat_template.jinja', { language: null, viewable: false }),
  ],
}

let router: Router

// The overview has its own tests; the page's contract with it is the profile and its
// record.
const DeployProfileOverviewStub = {
  props: ['modelCatalogId', 'deployProfilePath', 'record', 'recordFailure'],
  template: '<div data-testid="overview-stub" :data-record="JSON.stringify(record)" :data-record-failure="JSON.stringify(recordFailure)" />',
}

// The revisions tab has its own tests; the page's contract with it is the profile, the
// revision its record was built from, and whether its catalog offers an update.
const DeployProfileRevisionsStub = {
  props: ['modelCatalogId', 'deployProfilePath', 'builtFromRevisionId', 'updateAvailable'],
  template: '<div data-testid="revisions-stub" :data-profile="deployProfilePath" :data-built-from="builtFromRevisionId ?? \'\'" :data-update-available="String(updateAvailable)" />',
}

/** Mount the page behind the router with the production routes' props: the overview
 * names the profile, the files view a path from the repository's root (the profile's
 * directory, or a file in it). */
async function mountPage(file: string | null = null, view: 'overview' | 'files' | 'revisions' = 'files') {
  router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/models', name: RouteNames.Models, component: { template: '<div />' } },
      { path: '/config/:tab?', name: RouteNames.Config, component: { template: '<div />' } },
      { path: '/deployment-catalogs/:modelCatalogId', name: RouteNames.ModelCatalog, component: { template: '<div />' } },
      {
        path: '/models/:modelCatalogId/tree/:deployProfilePath+',
        name: RouteNames.DeployProfile,
        component: DeployProfileManifestPage,
        props: (route) => ({
          modelCatalogId: route.params.modelCatalogId,
          deployProfilePath: joinedPath(route.params.deployProfilePath),
          view: route.query.tab === 'revisions' ? 'revisions' : route.query.revision ? 'files' : 'overview',
          modelCatalogRevisionId: (route.query.revision as string | undefined) ?? null,
        }),
      },
      {
        path: '/models/:modelCatalogId/blob/:repositoryPath+',
        name: RouteNames.DeployProfileFile,
        component: DeployProfileManifestPage,
        props: (route) => ({
          modelCatalogId: route.params.modelCatalogId,
          repositoryPath: joinedPath(route.params.repositoryPath),
          view: 'files',
          modelCatalogRevisionId: (route.query.revision as string | undefined) ?? null,
        }),
      },
    ],
  })
  const repositoryPath = file === null ? 'rtx6k/converted' : `rtx6k/converted/${file}`
  await router.push(
    view === 'files'
      ? `/models/builtin/blob/${repositoryPath}`
      : `/models/builtin/tree/rtx6k/converted${view === 'revisions' ? '?tab=revisions' : ''}`,
  )
  const pinia = createPinia()
  setActivePinia(pinia)
  const wrapper = mount(RouterView, {
    attachTo: document.body,
    global: {
      plugins: [router, pinia],
      stubs: {
        CodeEditor: CodeEditorStub,
        InferenceNodeTargetDialog: InferenceNodeTargetDialogStub,
        DeployProfileCheckDialog: DeployProfileCheckDialogStub,
        DeployProfileOverview: DeployProfileOverviewStub,
        DeployProfileRevisions: DeployProfileRevisionsStub,
      },
    },
  })
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  vi.mocked(listDeployProfileFiles).mockReset().mockResolvedValue(LISTING)
  // The control plane splits a repository path at the profile that holds it.
  vi.mocked(findDeployProfileByPath).mockReset().mockImplementation(async (modelCatalogId, path) => ({
    model_catalog_id: modelCatalogId,
    deploy_profile_path: 'rtx6k/converted',
    path_in_profile: path === 'rtx6k/converted' ? null : path.slice('rtx6k/converted/'.length),
  }))
  vi.mocked(readDeployProfileFile).mockReset().mockImplementation(async (_profile, path) => ({
    path,
    language: path.endsWith('.md') ? 'markdown' : 'yaml',
    content: `content of ${path}`,
  }))
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('the deploy profile manifest page', () => {
  it('shows the files at the commit its address names, read only, and keeps the commit from file to file', async () => {
    const commit = 'c'.repeat(40)
    const wrapper = await mountPage()
    await router.push(`/models/builtin/tree/rtx6k/converted?revision=${commit}`)
    await flushPromises()
    const pinned = { modelCatalogId: 'builtin', deployProfilePath: 'rtx6k/converted', modelCatalogRevisionId: commit }
    expect(vi.mocked(listDeployProfileFiles)).toHaveBeenLastCalledWith(pinned)
    expect(wrapper.get('[data-testid="deploy-profile-pinned-revision"]').text()).toContain('ccccccc')
    expect(wrapper.get('[data-testid="code-editor"]').attributes('data-readonly')).toBe('true')

    await wrapper.get('[data-path="ai-deploy.yaml"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe(`/models/builtin/blob/rtx6k/converted/ai-deploy.yaml?revision=${commit}`)
    expect(vi.mocked(readDeployProfileFile)).toHaveBeenLastCalledWith(pinned, 'ai-deploy.yaml')

    await wrapper.get('[data-testid="deploy-profile-open-current"]').trigger('click')
    await flushPromises()
    expect(vi.mocked(listDeployProfileFiles)).toHaveBeenLastCalledWith({ modelCatalogId: 'builtin', deployProfilePath: 'rtx6k/converted' })
    expect(wrapper.find('[data-testid="deploy-profile-pinned-revision"]').exists()).toBe(false)
  })

  it('lists the profile by the catalog and profile pair and opens the file the control plane chose', async () => {
    const wrapper = await mountPage()

    expect(findDeployProfileByPath).toHaveBeenCalledWith('builtin', 'rtx6k/converted')
    expect(listDeployProfileFiles).toHaveBeenCalledWith({
      modelCatalogId: 'builtin',
      deployProfilePath: 'rtx6k/converted',
    })
    expect(wrapper.get('[data-testid="deploy-profile-manifest-title"]').text()).toBe('Test Model')
    expect(wrapper.get('[data-testid="deploy-profile-manifest-subtitle"]').text()).toBe(
      '1M context · MTP',
    )
    const editor = wrapper.get('[data-testid="code-editor"]')
    expect(editor.text()).toBe('content of README.md')
    expect(editor.attributes('data-language')).toBe('markdown')
  })

  it("titles itself with the card's logo", async () => {
    const wrapper = await mountPage()
    expect(
      wrapper.get('[data-testid="deploy-profile-manifest-logo"] img').attributes('src'),
    ).toBe('/api/v1/model-catalog/deploy-profiles/read-logo?model_catalog_id=onprem-ai&deploy_profile_path=___probe___&model_catalog_revision_id=___probe___')
  })

  it('starts with every folder collapsed, and has no link back to Models', async () => {
    const wrapper = await mountPage()
    // The file opened first sits at the top level, so no folder holds it: every folder is closed.
    expect(wrapper.find('[data-path="journal"]').attributes('aria-expanded')).toBe('false')
    expect(wrapper.find('[data-path="journal/notes.md"]').exists()).toBe(false)
    // The sidebar names Models on every page; the page draws no link back of its own.
    expect(wrapper.findAll('a').some((link) => link.text() === 'Models')).toBe(false)
  })

  it('opens the folder that holds the file a link names', async () => {
    const wrapper = await mountPage('journal/notes.md')
    expect(wrapper.find('[data-path="journal"]').attributes('aria-expanded')).toBe('true')
    expect(wrapper.find('[data-path="journal/notes.md"]').exists()).toBe(true)
  })

  it('opens the file its address names, the profile split from it by the control plane', async () => {
    const wrapper = await mountPage('journal/notes.md')

    expect(findDeployProfileByPath).toHaveBeenCalledWith('builtin', 'rtx6k/converted/journal/notes.md')

    const editor = wrapper.get('[data-testid="code-editor"]')
    expect(editor.text()).toBe('content of journal/notes.md')
    expect(editor.attributes('data-language')).toBe('markdown')
  })

  it('opens a clicked file and records its repository path in the address without a history entry', async () => {
    const wrapper = await mountPage()
    const replace = vi.spyOn(router, 'replace')

    // The folder starts closed: open it, then pick the file in it.
    await wrapper.get('[data-path="journal"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-path="journal/notes.md"]').trigger('click')
    await flushPromises()

    expect(replace).toHaveBeenCalledWith({
      name: RouteNames.DeployProfileFile,
      params: { modelCatalogId: 'builtin', repositoryPath: ['rtx6k', 'converted', 'journal', 'notes.md'] },
    })
    expect(router.currentRoute.value.fullPath).toBe('/models/builtin/blob/rtx6k/converted/journal/notes.md')
    expect(joinedPath(router.currentRoute.value.params.repositoryPath)).toBe('rtx6k/converted/journal/notes.md')
    expect(wrapper.get('[data-testid="code-editor"]').text()).toBe('content of journal/notes.md')
  })

  it('never opens a file the control plane marked as not displayable', async () => {
    const wrapper = await mountPage()
    vi.mocked(readDeployProfileFile).mockClear()

    await wrapper.get('[data-path="chat_template.jinja"]').trigger('click')
    await flushPromises()

    expect(readDeployProfileFile).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="code-editor"]').text()).toBe('content of README.md')
  })

  it("shows the control plane's refusal of the listing verbatim", async () => {
    const detail =
      "Model catalog 'builtin' is disabled; enable it under Configuration → Catalogs first."
    vi.mocked(listDeployProfileFiles).mockRejectedValue({
      isAxiosError: true,
      response: { status: 422, data: { detail } },
    })
    const wrapper = await mountPage()

    expect(wrapper.get('[data-testid="deploy-profile-files-error"]').text()).toBe(detail)
    expect(readDeployProfileFile).not.toHaveBeenCalled()
  })

  it("shows the control plane's refusal of one file verbatim", async () => {
    const detail =
      "Deploy profile 'rtx6k/converted' holds no file 'gone.yaml'; the model catalog may " +
      'have been updated since the file list was shown. Reload the page to see the current ' +
      'files.'
    vi.mocked(readDeployProfileFile).mockRejectedValue({
      isAxiosError: true,
      response: { status: 404, data: { detail } },
    })
    const wrapper = await mountPage('gone.yaml')

    expect(wrapper.get('[data-testid="deploy-profile-file-error"]').text()).toBe(detail)
  })

  it('deploys from its Deploy button and downloads from its actions menu', async () => {
    const wrapper = await mountPage()
    router.addRoute({ path: '/deploy', name: RouteNames.Deploy, component: { template: '<div />' } })
    // The download dialog names the profile from its record; it reads the rest itself.
    expect(fetchDeployProfileRecord).toHaveBeenCalledWith('builtin', 'rtx6k/converted')
    expect(wrapper.get('[data-testid="download-dialog"]').attributes('data-profile')).toBe('rtx6k/converted')

    await wrapper.get('[data-testid="deploy-profile-deploy"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.name).toBe(RouteNames.Deploy)
    expect(router.currentRoute.value.query).toEqual({ catalog: 'builtin', profile: 'rtx6k/converted' })
    wrapper.unmount()
  })

  it('names the catalog and the repository the profile comes from', async () => {
    const wrapper = await mountPage()
    const source = wrapper.get('[data-testid="deploy-profile-source"]').text()
    expect(source).toContain('onprem-ai')
    expect(source).toContain('Official')
    const repository = wrapper.get('[data-testid="deploy-profile-repository"]')
    expect(repository.text()).toBe('github.com/onprem-ai/deployment-catalog')
    expect(repository.attributes('href')).toBe('https://github.com/onprem-ai/deployment-catalog')
    expect(source).toContain('main · profiles/')
    wrapper.unmount()
  })

  it('shows what the checker found beside Deploy, and opens the report', async () => {
    const wrapper = await mountPage()
    const status = wrapper.get('[data-testid="deploy-profile-check-status"]')
    expect(status.attributes('aria-label')).toContain('2 warnings')
    await status.trigger('click')
    const dialog = wrapper.get('[data-testid="check-dialog"]')
    expect(dialog.attributes('data-open')).toBe('true')
    // The dialog shows the stored result the record holds, with when it was made.
    expect(JSON.parse(dialog.attributes('data-stored') ?? 'null')).toEqual({
      report: STORED_REPORT,
      checkedAt: '2026-11-08T10:00:00Z',
      failure: null,
    })
    wrapper.unmount()
  })

  it("shows the record's failure on the check button and hands it to the check dialog", async () => {
    fetchDeployProfileRecord.mockRejectedValueOnce({
      isAxiosError: true,
      response: { status: 404, data: { detail: "Model catalog 'builtin' holds no deploy profile 'rtx6k/converted'" } },
    })
    const wrapper = await mountPage()
    const status = wrapper.get('[data-testid="deploy-profile-check-status"]')
    expect(status.attributes('aria-label')).toContain('open the full report')
    const stored = JSON.parse(wrapper.get('[data-testid="check-dialog"]').attributes('data-stored') ?? 'null')
    expect(stored.report).toBeNull()
    expect(stored.failure.message).toBeTruthy()
    wrapper.unmount()
  })

  it('keeps the profile of a catalog that follows an upstream read only, saying why', async () => {
    const wrapper = await mountPage()
    expect(wrapper.get('[data-testid="code-editor"]').attributes('data-readonly')).toBe('true')
    expect(wrapper.get('[data-testid="deploy-profile-read-only"]').html()).toContain('Duplicate the deploy profile')
    wrapper.unmount()
  })

  it('saves an edited file as one commit on the profile\'s repository path and base revision', async () => {
    catalogUpstream.value = null
    try {
      const wrapper = await mountPage()
      wrapper.findComponent(CodeEditorStub).vm.$emit('update:modelValue', '___probe___ new content')
      await flushPromises()
      await wrapper.get('[data-testid="deploy-profile-commit-message"]').setValue('___probe___ tune')
      await wrapper.get('[data-testid="deploy-profile-save-bar"]').trigger('submit')
      await flushPromises()
      expect(commitRepositoryFiles).toHaveBeenCalledWith({
        model_catalog_id: 'builtin',
        base_model_catalog_revision_id: 'a'.repeat(40),
        write_files: [{ path: 'rtx6k/converted/README.md', content: '___probe___ new content' }],
        delete_paths: [],
        message: '___probe___ tune',
      })
      wrapper.unmount()
    } finally {
      catalogUpstream.value = 'https://github.com/onprem-ai/deployment-catalog'
    }
  })

  it('uploads a chosen file as its bytes, under its own name unless a path is typed', async () => {
    catalogUpstream.value = null
    try {
      const wrapper = await mountPage()
      await wrapper.get('[data-testid="deploy-profile-actions"]').trigger('click')
      await flushPromises()
      document.body.querySelector<HTMLElement>('[data-testid="deploy-profile-new-file"]')!.click()
      await flushPromises()
      const chooser = document.body.querySelector<HTMLInputElement>('[data-testid="new-file-upload"]')!
      const logo = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0xff])], 'logo.png')
      Object.defineProperty(chooser, 'files', { value: [logo] })
      chooser.dispatchEvent(new Event('change'))
      await flushPromises()
      commitRepositoryFiles.mockClear()
      document.body.querySelector<HTMLButtonElement>('[data-testid="new-file-create"]')!.click()
      await vi.waitFor(() => expect(commitRepositoryFiles).toHaveBeenCalledWith({
        model_catalog_id: 'builtin',
        base_model_catalog_revision_id: 'a'.repeat(40),
        write_files: [{ path: 'rtx6k/converted/logo.png', content_base64: 'iVBOR/8=' }],
        delete_paths: [],
        message: 'Add logo.png',
      }))
      wrapper.unmount()
    } finally {
      catalogUpstream.value = 'https://github.com/onprem-ai/deployment-catalog'
    }
  })

  it('deletes the whole profile directory in one commit after the dialog confirms', async () => {
    catalogUpstream.value = null
    try {
      const wrapper = await mountPage()
      await wrapper.get('[data-testid="deploy-profile-actions"]').trigger('click')
      await flushPromises()
      document.body.querySelector<HTMLElement>('[data-testid="deploy-profile-delete"]')!.click()
      await flushPromises()
      expect(document.body.querySelector('[data-testid="delete-profile-scope"]')!.textContent).toContain('rtx6k/converted/')
      document.body.querySelector<HTMLButtonElement>('[data-testid="delete-profile-confirm"]')!.click()
      await flushPromises()
      expect(commitRepositoryFiles).toHaveBeenLastCalledWith({
        model_catalog_id: 'builtin',
        base_model_catalog_revision_id: 'a'.repeat(40),
        write_files: [],
        delete_paths: ['rtx6k/converted'],
        message: 'Delete deploy profile rtx6k/converted',
      })
      wrapper.unmount()
    } finally {
      catalogUpstream.value = 'https://github.com/onprem-ai/deployment-catalog'
    }
  })

  it("opens on the overview with the profile's record, and the Files tab opens the files", async () => {
    const shown = { kind: 'performance', path: 'benchmarks/2026-11-09-1000Z-llmperfbench.yaml', measured_on: '2026-11-09T10:00:00Z', gpu_product: null, gpu_count: null }
    fetchDeployProfileRecord.mockResolvedValueOnce({ ...RECORD, benchmark_files: [shown], shown_benchmark_file: shown } as never)
    const wrapper = await mountPage(null, 'overview')

    const overview = wrapper.get('[data-testid="overview-stub"]')
    const record = JSON.parse(overview.attributes('data-record') ?? 'null')
    expect(record.shown_benchmark_file.path).toBe('benchmarks/2026-11-09-1000Z-llmperfbench.yaml')
    expect(record.benchmark_files).toEqual([shown])
    expect(wrapper.find('[data-testid="deploy-profile-file-tree"]').exists()).toBe(false)

    await wrapper.get('[data-testid="deploy-profile-tab-files"]').trigger('mousedown', { button: 0 })
    await flushPromises()
    expect(router.currentRoute.value.name).toBe(RouteNames.DeployProfileFile)
    expect(router.currentRoute.value.fullPath).toBe('/models/builtin/blob/rtx6k/converted')
  })

  it('shows a spinner for the title until the profile is listed, never its path', async () => {
    let answer: (listing: DeployProfileFiles) => void = () => {}
    vi.mocked(listDeployProfileFiles).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = await mountPage()

    const title = wrapper.get('[data-testid="deploy-profile-manifest-title"]')
    expect(title.find('[data-testid="deploy-profile-manifest-title-loading"]').exists()).toBe(true)
    expect(title.text()).not.toContain('rtx6k/converted')

    answer(LISTING)
    await flushPromises()
    expect(wrapper.get('[data-testid="deploy-profile-manifest-title"]').text()).toBe('Test Model')
  })

  it('keeps the page and the overview mounted when switching between the views', async () => {
    const wrapper = await mountPage(null, 'overview')
    const overview = wrapper.get('[data-testid="overview-stub"]').element
    expect(listDeployProfileFiles).toHaveBeenCalledTimes(1)

    // The files view's address names the same profile as a repository path: the page
    // keeps the profile it shows and asks the control plane nothing.
    await router.push('/models/builtin/blob/rtx6k/converted')
    await flushPromises()
    expect(wrapper.find('[data-testid="deploy-profile-file-tree"]').exists()).toBe(true)
    expect(findDeployProfileByPath).not.toHaveBeenCalled()
    await router.push('/models/builtin/tree/rtx6k/converted')
    await flushPromises()

    expect(wrapper.get('[data-testid="overview-stub"]').element).toBe(overview)
    expect(listDeployProfileFiles).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="deploy-profile-manifest-title"]').text()).toBe('Test Model')
  })

  it("shows its catalog's build status, and reads the record again when the build finished", async () => {
    fetchDeployProfileRecord.mockClear()
    const wrapper = await mountPage(null, 'overview')
    const status = () => wrapper.get('[data-testid="deploy-profile-catalog-status"]')
    expect(status().text()).toContain('Current')
    expect(fetchDeployProfileRecord).toHaveBeenCalledTimes(1)

    // A new revision is being built: the page says so and keeps what it shows.
    const store = useDeployProfilesStore()
    store.catalogs = [{
      ...CURRENT_STATUS,
      status: 'updating',
      updating_to_revision_id: 'b'.repeat(40),
      updating_progress: { profiles_built: 1, profiles_total: 4 },
    }]
    await flushPromises()
    expect(status().text()).toContain('Updating 1/4')
    expect(status().find('svg.animate-spin').exists()).toBe(true)
    expect(fetchDeployProfileRecord).toHaveBeenCalledTimes(1)
    expect(wrapper.find('[data-testid="overview-stub"]').attributes('data-record')).not.toBe('null')

    // The build finished: the rows come from the new revision, and the record is read again.
    store.catalogs = [{ ...CURRENT_STATUS, rows_from_revision_id: 'b'.repeat(40) }]
    await flushPromises()
    expect(status().text()).toContain('Current')
    expect(fetchDeployProfileRecord).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it("names a failed build of its catalog with the reason and a link to the error report", async () => {
    fetchModelCatalogDeployProfiles.mockResolvedValueOnce({
      deployProfiles: [],
      errors: [],
      catalogs: [{ ...CURRENT_STATUS, status: 'failed', failure: { message: 'The repository could not be read', error_report_id: 'er-1' } }],
      filterOptions: {} as never,
    })
    const wrapper = await mountPage(null, 'overview')
    const status = wrapper.get('[data-testid="deploy-profile-catalog-status"]')
    expect(status.text()).toContain('Failed, showing the last good state')
    expect(status.attributes('title')).toContain('The repository could not be read')
    expect(status.get('[data-testid="deploy-profile-catalog-status-report"]').attributes('href')).toContain('er-1')
    wrapper.unmount()
  })

  it('keeps what it shows while the record is read again after a commit', async () => {
    const wrapper = await mountPage(null, 'overview')
    let answer: (value: never) => void = () => {}
    fetchDeployProfileRecord.mockReturnValueOnce(new Promise((resolve) => { answer = resolve }))
    const store = useDeployProfilesStore()
    store.catalogs = [{ ...CURRENT_STATUS, rows_from_revision_id: 'c'.repeat(40) }]
    await flushPromises()

    // Still reading: the overview keeps the record it had.
    expect(JSON.parse(wrapper.get('[data-testid="overview-stub"]').attributes('data-record') ?? 'null')).not.toBeNull()
    answer({ ...RECORD, built_from_revision_id: 'c'.repeat(40) } as never)
    await flushPromises()
    expect(JSON.parse(wrapper.get('[data-testid="overview-stub"]').attributes('data-record') ?? 'null').built_from_revision_id)
      .toBe('c'.repeat(40))
    wrapper.unmount()
  })

  it('opens its revisions from the Revisions tab, at an address of their own', async () => {
    fetchDeployProfileRecord.mockResolvedValueOnce({ ...RECORD, built_from_revision_id: 'a'.repeat(40) } as never)
    const wrapper = await mountPage(null, 'overview')
    // The tab reads from the moment the page opens, whichever view is shown.
    const revisions = wrapper.get('[data-testid="revisions-stub"]')
    expect(revisions.attributes('data-profile')).toBe('rtx6k/converted')
    expect(revisions.attributes('data-built-from')).toBe('a'.repeat(40))
    expect(revisions.isVisible()).toBe(false)

    await wrapper.get('[data-testid="deploy-profile-tab-revisions"]').trigger('mousedown', { button: 0 })
    await flushPromises()

    expect(router.currentRoute.value.fullPath).toBe('/models/builtin/tree/rtx6k/converted?tab=revisions')
    expect(wrapper.get('[data-testid="revisions-stub"]').isVisible()).toBe(true)
    expect(wrapper.get('[data-testid="revisions-stub"]').element).toBe(revisions.element)
    expect(wrapper.get('[data-testid="overview-stub"]').isVisible()).toBe(false)
    wrapper.unmount()
  })

  it('opens on its revisions from a link, and keeps them while the record cannot be read', async () => {
    fetchDeployProfileRecord.mockRejectedValueOnce(new Error('The deploy profile could not be read'))
    const wrapper = await mountPage(null, 'revisions')

    const revisions = wrapper.get('[data-testid="revisions-stub"]')
    expect(revisions.isVisible()).toBe(true)
    expect(revisions.attributes('data-profile')).toBe('rtx6k/converted')
    // The record's failure is the overview's to show; the revisions have their own read.
    expect(JSON.parse(wrapper.get('[data-testid="overview-stub"]').attributes('data-record-failure') ?? 'null')).not.toBeNull()
    wrapper.unmount()
  })
})
