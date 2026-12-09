import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import DocumentationPage from '@/pages/DocumentationPage.vue'
import { resetControlPlaneFactsForTests } from '@/composables/useControlPlaneFacts'
import { RouteNames } from '@/router/route-names'

// A document that names a live view is drawn as its markdown and, below it, that
// view built from the running control plane; every other document is markdown only.
vi.mock('axios', () => ({ default: { get: vi.fn() } }))
// The markdown renderer is the page's own business; here it answers each block of
// the source at once -- '## ' and '### ' as headings, anything else as a paragraph --
// so the test knows exactly when a page has rendered.
vi.mock('@/composables/useMarkdown', () => ({
  renderMarkdown: (content: string) =>
    Promise.resolve(
      content
        .split('\n\n')
        .map((block) =>
          block.startsWith('### ')
            ? `<h3>${block.slice(4)}</h3>`
            : block.startsWith('## ')
              ? `<h2>${block.slice(3)}</h2>`
              : `<p>${block}</p>`,
        )
        .join(''),
    ),
}))
const copyToClipboard = vi.hoisted(() => vi.fn())
vi.mock('@/utils/clipboard', () => ({ copyToClipboard }))
const toastError = vi.hoisted(() => vi.fn())
vi.mock('vue-sonner', () => ({ toast: { error: toastError } }))

let router: Router

/** The page at an address, rendered through a RouterView with the app's docs route. */
async function mountPage(address = '/docs') {
  router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/docs/:group?/:page*', name: RouteNames.Docs, component: DocumentationPage }],
  })
  await router.push(address)
  return mount({ template: '<RouterView />' }, {
    attachTo: document.body,
    global: {
      plugins: [router],
      stubs: {
        // The table is its own component with its own tests; here it is a placeholder.
        OperatorSurfacesTable: { template: '<div />' },
        // The tooltip library needs a pointer; happy-dom has none (AlertsPage.test.ts
        // stubs it the same way). The reason's icon and aria-label sit in the
        // trigger's slot, so they render through the stub.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span><slot /></span>' },
      },
    },
  })
}

const INDEX = [
  {
    name: 'guides',
    label: 'Guides',
    order: 0,
    description: 'Task-oriented how-to.',
    topics: [{ name: 'models-and-deployments', label: 'Models', order: 1 }],
    documents: [
      {
        file: 'getting-started.md',
        title: 'Getting Started',
        order: 1,
        description: '',
        live: null,
        topic: null,
      },
      {
        file: 'deploying-models.md',
        title: 'Deploying models',
        order: 2,
        description: '',
        live: null,
        topic: 'models-and-deployments',
      },
      { file: 'catalogs.md', title: 'Catalogs', order: 3, description: '', live: null, topic: 'models-and-deployments' },
    ],
  },
  {
    name: 'concepts',
    label: 'Concepts',
    topics: [],
    order: 1,
    description: 'How the system works.',
    documents: [
      { file: 'architecture.md', title: 'Architecture', order: 1, description: '', live: null, topic: null },
      { file: 'replica-routing.md', title: 'Replica Routing', order: 3, description: '', live: null, topic: null },
    ],
  },
  {
    name: 'reference',
    label: 'API Reference',
    topics: [],
    order: 2,
    description: 'The HTTP interfaces you call.',
    documents: [
      {
        file: 'control-plane-operations.md',
        title: 'API Reference',
        order: 6,
        description: '',
        live: 'operator-surfaces',
        topic: null,
      },
    ],
  },
]

const GROUP_OF_FILE: Record<string, string> = Object.fromEntries(
  INDEX.flatMap((group) => group.documents.map((document) => [document.file, group.name])),
)

function answer(file: string) {
  return {
    data: {
      group: GROUP_OF_FILE[file],
      file,
      title: file,
      description: '',
      content:
        file === 'architecture.md'
          ? `# ${file}\n\nIntroduction.\n\n## Control plane\n\n### The API &amp; UI\n\n## Control plane`
          : `# ${file}\n\nIntroduction.`,
      live: file === 'control-plane-operations.md' ? 'operator-surfaces' : null,
    },
  }
}

beforeEach(() => {
  toastError.mockReset()
  copyToClipboard.mockReset()
  // The version answer is shared per page load; every test is a fresh page load
  // (the printed footer asks it through the same composable as the sidebar).
  resetControlPlaneFactsForTests()
  Element.prototype.scrollIntoView = vi.fn()
  vi.stubGlobal('scrollTo', vi.fn())
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      observe() {}
      disconnect() {}
    },
  )
  vi.mocked(axios.get).mockReset().mockImplementation((url: string, config?: unknown) => {
    if (url === '/api/docs/index') return Promise.resolve({ data: INDEX })
    if (url === '/api/version') {
      return Promise.resolve({
        data: { control_plane_version: '5.5.0', development_checkout: false, features: {} },
      })
    }
    const file = (config as { params: { file: string } }).params.file
    return Promise.resolve(answer(file))
  })
})

afterEach(() => {
  document.body.innerHTML = ''
  vi.unstubAllGlobals()
})

async function openTab(wrapper: Awaited<ReturnType<typeof mountPage>>, group: string) {
  const tab = wrapper.find(`[data-testid="documentation-group-tab-${group}"]`)
  await tab.trigger('mousedown', { button: 0 })
  await tab.trigger('click')
  await flushPromises()
}

function indexEntries(wrapper: Awaited<ReturnType<typeof mountPage>>): string[] {
  return wrapper.findAll('a.doc-toc-page').map((link) => link.text())
}

describe('the Documentation page', () => {
  it('draws one tab per group and opens the first group at /docs/<group>/<page>', async () => {
    const wrapper = await mountPage()
    await flushPromises()
    const tabs = wrapper.findAll('[data-testid^="documentation-group-tab-"]')
    expect(tabs.map((tab) => tab.text())).toEqual(['Guides', 'Concepts', 'API Reference'])
    expect(router.currentRoute.value.fullPath).toBe('/docs/guides/getting-started')
    expect(wrapper.find('.doc-content').text()).toContain('getting-started.md')
    expect(indexEntries(wrapper)).toEqual(['Getting Started'])
    wrapper.unmount()
  })

  it('gives each tab its own address and lists only its pages', async () => {
    const wrapper = await mountPage()
    await flushPromises()
    await openTab(wrapper, 'concepts')
    expect(router.currentRoute.value.fullPath).toBe('/docs/concepts/architecture')
    expect(wrapper.find('.doc-content').text()).toContain('architecture.md')
    expect(indexEntries(wrapper)).toEqual(['Architecture', 'Replica Routing'])
    wrapper.unmount()
  })

  it('opens the page an address names, and its tab', async () => {
    const wrapper = await mountPage('/docs/concepts/replica-routing')
    await flushPromises()
    expect(wrapper.find('.doc-content').text()).toContain('replica-routing.md')
    expect(
      wrapper.get('[data-testid="documentation-group-tab-concepts"]').attributes('data-state'),
    ).toBe('active')
    wrapper.unmount()
  })

  it('opens a group address at its first page', async () => {
    const wrapper = await mountPage('/docs/concepts')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/docs/concepts/architecture')
    expect(wrapper.find('.doc-content').text()).toContain('architecture.md')
    wrapper.unmount()
  })

  it('puts the page an index entry opens in the address, and follows the back button', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    await wrapper.findAll('a.doc-toc-page').find((link) => link.text() === 'Replica Routing')!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/docs/concepts/replica-routing')
    expect(wrapper.find('.doc-content').text()).toContain('replica-routing.md')

    router.back()
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/docs/concepts/architecture')
    expect(wrapper.find('.doc-content').text()).toContain('architecture.md')
    wrapper.unmount()
  })

  it('says so when an address names no page, and opens the first page', async () => {
    const wrapper = await mountPage('/docs/concepts/no-such-page')
    await flushPromises()
    expect(toastError).toHaveBeenCalledWith('Unknown documentation page: concepts/no-such-page')
    expect(router.currentRoute.value.fullPath).toBe('/docs/guides/getting-started')
    wrapper.unmount()
  })

  it('draws a plain document as markdown with its index', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    expect(wrapper.find('.doc-content').text()).toContain('architecture.md')
    expect(wrapper.find('[data-testid="documentation-live-operator-surfaces"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="documentation-index-column"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('draws a live document at full width: its table below the text, and no index', async () => {
    const wrapper = await mountPage()
    await flushPromises()
    await openTab(wrapper, 'reference')
    expect(router.currentRoute.value.fullPath).toBe('/docs/reference/control-plane-operations')
    expect(wrapper.find('.doc-content').text()).toContain('control-plane-operations.md')
    const table = wrapper.get('[data-testid="documentation-live-operator-surfaces"]')
    // Outside the 80-character text column, so it takes the full width.
    expect(table.element.closest('.max-w-\\[80ch\\]')).toBeNull()
    expect(wrapper.find('[data-testid="documentation-index-column"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('the topics of the index', () => {
  function topicButton(wrapper: Awaited<ReturnType<typeof mountPage>>, topic: string) {
    return wrapper.find(`[data-testid="documentation-index-topic-${topic}"]`)
  }

  it('lists a page without a topic first, then every topic, closed', async () => {
    const wrapper = await mountPage('/docs/guides/getting-started')
    await flushPromises()
    expect(wrapper.findAll('button.doc-toc-topic').map((button) => button.text())).toEqual([
      'Models',
    ])
    expect(topicButton(wrapper, 'models-and-deployments').attributes('aria-expanded')).toBe('false')
    expect(indexEntries(wrapper)).toEqual(['Getting Started'])
    wrapper.unmount()
  })

  it('opens and closes a topic on a click, without leaving the page on screen', async () => {
    const wrapper = await mountPage('/docs/guides/getting-started')
    await flushPromises()
    await topicButton(wrapper, 'models-and-deployments').trigger('click')
    await flushPromises()
    expect(topicButton(wrapper, 'models-and-deployments').attributes('aria-expanded')).toBe('true')
    expect(indexEntries(wrapper)).toEqual(['Getting Started', 'Deploying models', 'Catalogs'])
    expect(wrapper.find('[data-testid="documentation-title"]').text()).toBe('Getting Started')

    await topicButton(wrapper, 'models-and-deployments').trigger('click')
    await flushPromises()
    expect(indexEntries(wrapper)).toEqual(['Getting Started'])
    wrapper.unmount()
  })

  it('keeps the topic of the page on screen open', async () => {
    const wrapper = await mountPage('/docs/guides/models-and-deployments/catalogs')
    await flushPromises()
    expect(indexEntries(wrapper)).toEqual(['Getting Started', 'Deploying models', 'Catalogs'])
    await topicButton(wrapper, 'models-and-deployments').trigger('click')
    await flushPromises()
    expect(indexEntries(wrapper)).toEqual(['Getting Started', 'Deploying models', 'Catalogs'])
    wrapper.unmount()
  })

  it('lists the pages of a group without topics directly, under no heading', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    expect(wrapper.findAll('button.doc-toc-topic')).toHaveLength(0)
    expect(indexEntries(wrapper)).toEqual(['Architecture', 'Replica Routing'])
    wrapper.unmount()
  })

  it('groups the page selector of a narrow screen by topic', async () => {
    const wrapper = await mountPage('/docs/guides/getting-started')
    await flushPromises()
    const groups = wrapper.findAll('select optgroup')
    expect(groups.map((group) => group.attributes('label'))).toEqual(['Models'])
    expect(groups[0].findAll('option').map((option) => option.text())).toEqual([
      'Deploying models',
      'Catalogs',
    ])
    wrapper.unmount()
  })
})

describe('the sections of a page', () => {
  it('gives every heading an id, distinct when two headings share their text', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    const ids = wrapper.findAll('.doc-content h2, .doc-content h3').map((heading) => heading.attributes('id'))
    expect(ids).toEqual(['control-plane', 'the-api-ui', 'control-plane-1'])
    const indexIds = wrapper.findAll('a.doc-toc-heading').map((link) => link.attributes('href'))
    expect(indexIds).toEqual([
      '/docs/concepts/architecture#control-plane',
      '/docs/concepts/architecture#the-api-ui',
      '/docs/concepts/architecture#control-plane-1',
    ])
    wrapper.unmount()
  })

  it('opens an address with #<slug> scrolled to that section', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture#the-api-ui')
    await flushPromises()
    const scrolled = vi.mocked(Element.prototype.scrollIntoView).mock.contexts as Element[]
    expect(scrolled.map((element) => element.id)).toContain('the-api-ui')
    wrapper.unmount()
  })

  it('copies the address of a section from the link icon next to its heading', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    const link = wrapper.get('#the-api-ui [data-heading-link]')
    expect(link.attributes('href')).toBe('/docs/concepts/architecture#the-api-ui')
    expect(link.attributes('aria-label')).toBe('Copy link to this section')
    await link.trigger('click')
    await flushPromises()
    expect(copyToClipboard).toHaveBeenCalledWith(
      `${window.location.origin}/docs/concepts/architecture#the-api-ui`,
      'Link copied',
    )
    expect(router.currentRoute.value.fullPath).toBe('/docs/concepts/architecture#the-api-ui')
    wrapper.unmount()
  })

  it('opens a link to one of the app\'s pages in the app, and leaves /api links to the browser', async () => {
    vi.mocked(axios.get).mockImplementation((url: string, config?: unknown) => {
      if (url === '/api/docs/index') return Promise.resolve({ data: INDEX })
      if (url === '/api/version') {
        return Promise.resolve({
          data: { control_plane_version: '5.5.0', development_checkout: false, features: {} },
        })
      }
      const file = (config as { params: { file: string } }).params.file
      const page = answer(file)
      page.data.content =
        `# ${file}\n\nOpen <a href="/config/security#certificates" data-testid="app-link">the certificates</a>`
        + ' or <a href="/api/certificates/ca.crt" data-testid="api-link">the file</a>.'
      return Promise.resolve(page)
    })
    const wrapper = await mountPage('/docs/guides/getting-started')
    router.addRoute({ path: '/config/:tab?', name: 'config-probe', component: { template: '<div />' } })
    await flushPromises()

    const apiClick = new MouseEvent('click', { bubbles: true, cancelable: true, button: 0 })
    wrapper.get('[data-testid="api-link"]').element.dispatchEvent(apiClick)
    expect(apiClick.defaultPrevented).toBe(false)

    await wrapper.get('[data-testid="app-link"]').trigger('click', { button: 0 })
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/config/security#certificates')
    wrapper.unmount()
  })

  it('keeps a full address that ends in .md as a link, and only a relative link to an unpublished file becomes text', async () => {
    vi.mocked(axios.get).mockImplementation((url: string, config?: unknown) => {
      if (url === '/api/docs/index') return Promise.resolve({ data: INDEX })
      if (url === '/api/version') {
        return Promise.resolve({
          data: { control_plane_version: '5.5.0', development_checkout: false, features: {} },
        })
      }
      const file = (config as { params: { file: string } }).params.file
      const page = answer(file)
      page.data.content =
        `# ${file}\n\nSee <a href="https://example.com/acme/blob/main/skills/probe/SKILL.md">the skill</a>,`
        + ' <a href="https://example.com/acme/blob/main/spec/format.md#the-marker">the format</a>,'
        + ' <a href="../concepts/architecture.md">the architecture</a>'
        + ' and <a href="../../planes/control/SKILL.md">the unpublished file</a>.'
      return Promise.resolve(page)
    })
    const wrapper = await mountPage('/docs/guides/getting-started')
    await flushPromises()

    const links = wrapper.findAll('.doc-content p a').map((link) => [link.text(), link.attributes('href')])
    expect(links).toEqual([
      ['the skill', 'https://example.com/acme/blob/main/skills/probe/SKILL.md'],
      ['the format', 'https://example.com/acme/blob/main/spec/format.md#the-marker'],
      ['the architecture', '/docs/concepts/architecture'],
    ])
    expect(wrapper.find('.doc-content').text()).toContain('the unpublished file')
    wrapper.unmount()
  })

  it('puts a section the index opens in the address', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    await wrapper.findAll('a.doc-toc-heading').find((link) => link.text() === 'The API & UI')!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/docs/concepts/architecture#the-api-ui')
    wrapper.unmount()
  })
})

describe('saving the page on screen as a PDF', () => {
  it('opens the browser print dialog once the page has rendered', async () => {
    const print = vi.fn()
    vi.stubGlobal('print', print)
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    // Icon-only, on the title's line with the group tabs: the button's name is
    // its aria-label, and the tabs sit beside it.
    const header = wrapper.get('.doc-page-header')
    expect(header.find('[data-testid="documentation-group-tabs"]').exists()).toBe(true)
    const button = wrapper.get('[data-testid="documentation-save-as-pdf"]')
    expect(header.find('[data-testid="documentation-save-as-pdf"]').exists()).toBe(true)
    expect(button.attributes('aria-label')).toBe('Save as PDF')
    expect(button.text()).toBe('')
    // The button and the tab bar share one height (32px: the button's size-8,
    // the bar's h-8), so the header line stays level.
    expect(button.classes()).toContain('size-8')
    expect(wrapper.get('[data-testid="documentation-group-tabs"]').classes()).toContain('h-8')
    expect(button.attributes('title')).toContain('print dialog')
    expect(button.attributes('disabled')).toBeUndefined()
    // Not unavailable-with-a-reason: the page's text is on screen.
    expect(wrapper.find('[data-testid="documentation-save-as-pdf-unavailable"]').exists()).toBe(false)
    await button.trigger('click')
    expect(print).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('waits disabled with a spinner while the page\'s text is on its way, then enables', async () => {
    let resolveContent: ((response: ReturnType<typeof answer>) => void) | null = null
    vi.mocked(axios.get).mockImplementation((url: string) => {
      if (url === '/api/docs/index') return Promise.resolve({ data: INDEX })
      return new Promise((resolve) => {
        resolveContent = resolve
      })
    })
    const wrapper = await mountPage()
    await flushPromises()
    const button = wrapper.get('[data-testid="documentation-save-as-pdf"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="documentation-save-as-pdf-loading"]').exists()).toBe(true)
    // A wait, not a refusal: no reason icon while the text is on its way.
    expect(wrapper.find('[data-testid="documentation-save-as-pdf-unavailable"]').exists()).toBe(false)
    resolveContent!(answer('getting-started.md'))
    await flushPromises()
    expect(button.attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[data-testid="documentation-save-as-pdf-loading"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('says why it is unavailable when the page\'s text did not load', async () => {
    vi.mocked(axios.get).mockImplementation(() => Promise.reject(new Error('network down')))
    const wrapper = await mountPage()
    await flushPromises()
    const button = wrapper.get('[data-testid="documentation-save-as-pdf"]')
    expect(button.attributes('disabled')).toBeDefined()
    const reason = wrapper.get('[data-testid="documentation-save-as-pdf-unavailable"]')
    expect(reason.attributes('aria-label')).toContain('did not load')
    wrapper.unmount()
  })

  it('shows the document under its own title, on screen and in the print', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    const title = wrapper.get('[data-testid="documentation-title"]')
    expect(title.element.tagName).toBe('H1')
    expect(title.text()).toBe('Architecture')
    // Drawn on screen: not a print-only element.
    expect(title.classes()).not.toContain('hidden')
    wrapper.unmount()
  })

  it('prints a header naming the control plane version and the day of printing', async () => {
    const wrapper = await mountPage('/docs/concepts/architecture')
    await flushPromises()
    const header = wrapper.get('[data-testid="documentation-print-header"]')
    expect(header.text()).toContain('onprem.ai control plane 5.5.0')
    expect(header.text()).toContain(
      new Date().toLocaleDateString(undefined, { day: 'numeric', month: 'short', year: 'numeric' }),
    )
    // Drawn only in print, never on screen, and above the document's title.
    expect(header.classes()).toContain('hidden')
    expect(header.classes()).toContain('print:block')
    const title = wrapper.get('[data-testid="documentation-title"]')
    expect(
      header.element.compareDocumentPosition(title.element) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy()
    wrapper.unmount()
  })

  it('names a development checkout in the printed header', async () => {
    vi.mocked(axios.get).mockImplementation((url: string, config?: unknown) => {
      if (url === '/api/docs/index') return Promise.resolve({ data: INDEX })
      if (url === '/api/version') {
        return Promise.resolve({
          data: { control_plane_version: '5.5.0', development_checkout: true, features: {} },
        })
      }
      const file = (config as { params: { file: string } }).params.file
      return Promise.resolve(answer(file))
    })
    const wrapper = await mountPage()
    await flushPromises()
    expect(wrapper.get('[data-testid="documentation-print-header"]').text()).toContain(
      'onprem.ai control plane 5.5.0 (development checkout)',
    )
    wrapper.unmount()
  })
})

describe('a page in a topic', () => {
  it('has the address /docs/<group>/<topic>/<page> and is read with its topic', async () => {
    const wrapper = await mountPage('/docs/guides/getting-started')
    await flushPromises()
    await wrapper
      .find('[data-testid="documentation-index-topic-models-and-deployments"]')
      .trigger('click')
    await flushPromises()
    const entry = wrapper
      .findAll('a.doc-toc-page')
      .find((candidate) => candidate.text() === 'Catalogs')
    expect(entry).toBeDefined()
    await entry!.trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/docs/guides/models-and-deployments/catalogs')
    expect(vi.mocked(axios.get)).toHaveBeenCalledWith('/api/docs/content', {
      params: { group: 'guides', file: 'catalogs.md', topic: 'models-and-deployments' },
    })
    expect(vi.mocked(axios.get)).toHaveBeenCalledWith('/api/docs/content', {
      params: { group: 'guides', file: 'getting-started.md' },
    })
    wrapper.unmount()
  })
})
