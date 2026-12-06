import { ref, computed, watch, nextTick, onBeforeUnmount } from 'vue'
import axios from 'axios'
import type { RouteLocationRaw } from 'vue-router'
import { RouteNames } from '@/router/route-names'
import { renderMarkdown } from '@/composables/useMarkdown'
import { formatApiErrorWithReport } from '@/utils/error'

// --- Types ---

export interface DocumentationHeading {
  id: string
  text: string
  level: number
}

export interface DocumentationPage {
  slug: string
  title: string
  order: number
  category: string
  /** API group name, e.g. 'guides' */
  group: string
  /** API file name, e.g. 'inference-node-container-detection.md' */
  file: string
  description: string
  /** The directory name of the page's topic, e.g. 'installation', a part of the
   * page's address; null for a page that stands in its group itself. */
  topic: string | null
  headings: DocumentationHeading[]
  /** Fetched lazily from /api/docs/content on first view */
  rawContent: string | null
  /** The live view drawn below the markdown, built from the running control plane;
   * null for a plain document. */
  live: DocumentationLiveView | null
}

/** The live views the control plane's documents may name (docs_content.LIVE_VIEWS). */
export type DocumentationLiveView = 'operator-surfaces'


/** The pages of a group that stand under one topic, in the group's order. */
export interface DocumentationTopic {
  /** The topic's directory name; null for the pages that stand in the group itself. */
  topic: string | null
  /** The topic's heading, e.g. 'Installation'; null where `topic` is null. */
  label: string | null
  pages: DocumentationPage[]
}

export interface DocumentationCategoryGroup {
  /** API group name, e.g. 'guides' */
  group: string
  category: string
  pages: DocumentationPage[]
  /** The same pages as the index draws them: under their topics, in order. */
  topics: DocumentationTopic[]
}

// API response shapes -- mirror control_plane/docs_content.py models.
// Docs live in the backend (single source shared with the DevOps agent) and
// are fetched via /api/docs instead of being bundled into the frontend.
interface ApiDocumentSummary {
  file: string
  title: string
  order: number
  description: string
  live: DocumentationLiveView | null
  topic: string | null
}

interface ApiDocsTopic {
  name: string
  label: string
  order: number
}

interface ApiDocsGroup {
  name: string
  label: string
  order: number
  description: string
  topics: ApiDocsTopic[]
  documents: ApiDocumentSummary[]
}

interface ApiDocumentContent {
  group: string
  file: string
  title: string
  description: string
  content: string
}

// --- Page addresses ---

/**
 * The Documentation page's address of one page: /docs/<group>/<topic>/<page>, or
 * /docs/<group>/<page> for a page without a topic, from the page's slug
 * '<group>/<topic>/<file without .md>' (e.g. 'guides/inference-api/chat-completions').
 * Every link into the documentation goes through here, so the address has one shape.
 */
export function documentationPageLocation(slug: string): RouteLocationRaw {
  const [group, ...rest] = slug.split('/')
  return { name: RouteNames.Docs, params: { group, page: rest } }
}

// --- Topics ---

/** A group's pages under their topics. The control plane answers the pages in
 * order, with one topic's pages together (first the pages of the group itself),
 * so each run of pages with the same topic is one entry here, under the heading
 * the control plane gives that topic. */
function pagesByTopic(
  groupPages: DocumentationPage[],
  groupTopics: ApiDocsTopic[],
): DocumentationTopic[] {
  const labels = new Map(groupTopics.map((topic) => [topic.name, topic.label]))
  const topics: DocumentationTopic[] = []
  for (const page of groupPages) {
    const last = topics[topics.length - 1]
    if (last && last.topic === page.topic) last.pages.push(page)
    else {
      topics.push({
        topic: page.topic,
        label: page.topic === null ? null : (labels.get(page.topic) ?? page.topic),
        pages: [page],
      })
    }
  }
  return topics
}

// --- Heading parsing ---

function slugify(text: string): string {
  return text
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/(^-|-$)/g, '')
}

/** The text a browser shows for a rendered heading's HTML: its tags dropped and
 * the entities the markdown renderer writes decoded. */
function headingText(headingHtml: string): string {
  return headingHtml
    .replace(/<[^>]*>/g, '')
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&amp;/g, '&')
    .trim()
}

// The link icon (lucide "link") drawn after a heading's text.
const HEADING_LINK_ICON =
  '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" '
  + 'stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">'
  + '<path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71"/>'
  + '<path d="M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71"/></svg>'

/**
 * Gives every h2 and h3 of a rendered page its id -- the #<slug> of its address --
 * and a link icon that copies that address. The page's index is read from the
 * same pass, so the index, the ids and the addresses always agree. Two headings
 * with the same text get distinct ids: the second is '<slug>-1', the third
 * '<slug>-2', as on GitHub.
 */
function addHeadingAnchors(
  html: string,
  pageSlug: string,
): { html: string; headings: DocumentationHeading[] } {
  const headings: DocumentationHeading[] = []
  const usedIds = new Map<string, number>()
  const anchoredHtml = html.replace(
    /<(h[23])>([\s\S]*?)<\/h[23]>/g,
    (_match, tag: string, content: string) => {
      const text = headingText(content)
      const baseId = slugify(text) || 'section'
      const repeats = usedIds.get(baseId) ?? 0
      usedIds.set(baseId, repeats + 1)
      const id = repeats === 0 ? baseId : `${baseId}-${repeats}`
      headings.push({ id, text, level: Number(tag[1]) })
      const link =
        `<a href="/docs/${pageSlug}#${id}" class="doc-heading-link" data-heading-link="${id}"`
        + ` title="Copy link to this section" aria-label="Copy link to this section">${HEADING_LINK_ICON}</a>`
      return `<${tag} id="${id}" class="toc-section scroll-mt-6">${content}${link}</${tag}>`
    },
  )
  return { html: anchoredHtml, headings }
}

// --- Cross-guide link resolution (genuine relative-path resolution) ---

const DOCUMENTATION_LINK_BASE_ORIGIN = 'https://docs.internal'

/**
 * Resolves an href from a markdown link the same way a browser resolves
 * <a href> against the current document's URL -- via the URL constructor,
 * not basename-popping. This makes "../" traversal and same-directory
 * bare filenames behave exactly like relative paths in a git repo or on
 * the web, so moving a page to a new directory only requires updating its
 * own path, never every link that points at it.
 */
function resolveRelativeDocumentationSlug(currentPageSlug: string, hrefPath: string): string {
  const currentPageUrl = new URL(`${currentPageSlug}.md`, `${DOCUMENTATION_LINK_BASE_ORIGIN}/`)
  const resolvedUrl = new URL(hrefPath, currentPageUrl)
  return resolvedUrl.pathname.replace(/^\//, '').replace(/\.md$/, '')
}

/** An address that names its own site: one with a scheme ('https://...') or one
 * that starts with '//'. It is never a path between documents. */
const FULL_ADDRESS = /^(?:[a-z][a-z0-9+.-]*:|\/\/)/i

/**
 * Turns a relative link to a published document into the Documentation page's own
 * address of it. A relative link to a '.md' file that is no published document
 * becomes plain text: the documentation ships without the rest of the repository,
 * so the link would lead nowhere. A full address ('https://...') is left as it is,
 * also when it ends in '.md': it names a file on another site.
 */
function rewriteDocumentationLinks(
  html: string,
  knownSlugs: Set<string>,
  currentPageSlug: string,
): string {
  return html.replace(
    /<a href="([^"]+?\.md)(#[^"]*)?">([\s\S]*?)<\/a>/g,
    (match, hrefPath: string, hashFragment: string | undefined, linkText: string) => {
      if (FULL_ADDRESS.test(hrefPath)) {
        return match
      }
      const slug = resolveRelativeDocumentationSlug(currentPageSlug, hrefPath)
      if (!knownSlugs.has(slug)) {
        return linkText
      }
      const anchorAttr = hashFragment ? ` data-doc-anchor="${hashFragment.slice(1)}"` : ''
      return `<a href="/docs/${slug}${hashFragment ?? ''}" data-doc-slug="${slug}"${anchorAttr}>${linkText}</a>`
    },
  )
}

// --- Composable ---

export function useDocumentation() {
  const pages = ref<DocumentationPage[]>([])
  const categoryGroups = ref<DocumentationCategoryGroup[]>([])
  const loading = ref(true)
  const loadError = ref<string | null>(null)
  /** True while the page on screen is being fetched and rendered; the reader
   * sees the previous page until the new one's text is ready. */
  const rendering = ref(false)
  const activePageSlug = ref('')
  const activeHeadingId = ref('')
  const renderedHtml = ref('')

  let intersectionObserver: IntersectionObserver | null = null

  const knownSlugs = computed(() => new Set(pages.value.map((page) => page.slug)))

  const activePage = computed(
    () => pages.value.find((page) => page.slug === activePageSlug.value) ?? null,
  )

  /** The group (a tab on the page) the page on screen belongs to. */
  const activeCategoryGroup = computed(
    () =>
      categoryGroups.value.find((group) => group.group === activePage.value?.group) ?? null,
  )

  /** The slug of a group's first page, the page its tab opens; null for no such group. */
  function firstPageSlugOfGroup(groupName: string): string | null {
    const group = categoryGroups.value.find((candidate) => candidate.group === groupName)
    return group ? group.pages[0].slug : null
  }

  /** The live view of the page on screen; null for a plain document. */
  const activeLiveView = computed(() => activePage.value?.live ?? null)

  async function loadDocumentationIndex() {
    loading.value = true
    loadError.value = null
    try {
      const { data } = await axios.get<ApiDocsGroup[]>('/api/docs/index')
      const loadedPages: DocumentationPage[] = []
      const loadedGroups: DocumentationCategoryGroup[] = []
      for (const group of data) {
        const groupPages: DocumentationPage[] = group.documents.map((doc) => ({
          slug: [group.name, ...(doc.topic === null ? [] : [doc.topic]), doc.file.replace(/\.md$/, '')].join('/'),
          title: doc.title,
          order: doc.order,
          category: group.label,
          group: group.name,
          file: doc.file,
          description: doc.description,
          topic: doc.topic,
          headings: [],
          rawContent: null,
          live: doc.live,
        }))
        loadedPages.push(...groupPages)
        if (groupPages.length > 0) {
          loadedGroups.push({
            group: group.name,
            category: group.label,
            pages: groupPages,
            topics: pagesByTopic(groupPages, group.topics),
          })
        }
      }
      pages.value = loadedPages
      categoryGroups.value = loadedGroups
    } catch (err: unknown) {
      loadError.value = formatApiErrorWithReport(err, 'Failed to load documentation index')
    } finally {
      loading.value = false
    }
  }

  async function fetchPageContent(page: DocumentationPage): Promise<string> {
    if (page.rawContent !== null) return page.rawContent
    const { data } = await axios.get<ApiDocumentContent>('/api/docs/content', {
      params: {
        group: page.group,
        file: page.file,
        ...(page.topic === null ? {} : { topic: page.topic }),
      },
    })
    page.rawContent = data.content
    return data.content
  }

  // The render under way is the last one started: an earlier render still
  // finishing while another page was selected never lands its text and never
  // turns the rendering state off (the same guarantee pendingHeading gives the
  // scroll target).
  let renderSequence = 0

  async function renderActivePage() {
    const page = activePage.value
    const sequence = ++renderSequence
    if (!page) {
      renderedHtml.value = ''
      rendering.value = false
      return
    }
    rendering.value = true
    try {
      const content = await fetchPageContent(page)
      const anchored = addHeadingAnchors(await renderMarkdown(content), page.slug)
      if (sequence !== renderSequence) return
      page.headings = anchored.headings
      renderedHtml.value = rewriteDocumentationLinks(anchored.html, knownSlugs.value, page.slug)
    } catch (err: unknown) {
      if (sequence !== renderSequence) return
      loadError.value = formatApiErrorWithReport(err, `Failed to load ${page.file}`)
      renderedHtml.value = ''
    } finally {
      if (sequence === renderSequence) rendering.value = false
    }
  }

  function setupIntersectionObserver() {
    cleanupIntersectionObserver()

    const visibleSections = new Map<string, number>()

    intersectionObserver = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) {
          const sectionId = entry.target.id
          if (entry.isIntersecting) {
            visibleSections.set(sectionId, entry.boundingClientRect.top)
          } else {
            visibleSections.delete(sectionId)
          }
        }

        if (visibleSections.size > 0) {
          let topMostId = ''
          let topMostY = Infinity
          for (const [sectionId, topValue] of visibleSections) {
            if (topValue < topMostY) {
              topMostY = topValue
              topMostId = sectionId
            }
          }
          if (topMostId) {
            activeHeadingId.value = topMostId
          }
        }
      },
      { rootMargin: '-10% 0px -60% 0px', threshold: 0 },
    )

    const sections = document.querySelectorAll('.doc-content .toc-section')
    for (const section of sections) {
      intersectionObserver.observe(section)
    }
  }

  function cleanupIntersectionObserver() {
    if (intersectionObserver) {
      intersectionObserver.disconnect()
      intersectionObserver = null
    }
  }

  // The section to scroll to once a page has rendered, with the page it belongs to:
  // a render of another page (an earlier one still finishing) never takes it.
  const pendingHeading = ref<{ pageSlug: string; headingId: string } | null>(null)

  function selectPage(slug: string, headingId?: string) {
    if (slug === activePageSlug.value) {
      if (headingId) scrollToHeading(headingId)
      return
    }
    pendingHeading.value = headingId ? { pageSlug: slug, headingId } : null
    activePageSlug.value = slug
    activeHeadingId.value = ''
  }

  function scrollToHeading(headingId: string) {
    const element = document.getElementById(headingId)
    if (element) {
      element.scrollIntoView({ behavior: 'smooth', block: 'start' })
      activeHeadingId.value = headingId
    }
  }

  watch(
    activePageSlug,
    async (renderedPageSlug) => {
      await renderActivePage()
      await nextTick()
      if (renderedPageSlug !== activePageSlug.value) return
      setupIntersectionObserver()
      const heading = pendingHeading.value
      if (heading && heading.pageSlug === renderedPageSlug) {
        pendingHeading.value = null
        scrollToHeading(heading.headingId)
      }
    },
    { immediate: true },
  )

  loadDocumentationIndex()

  onBeforeUnmount(() => {
    cleanupIntersectionObserver()
  })

  return {
    pages,
    categoryGroups,
    loading,
    rendering,
    loadError,
    activePage,
    activeCategoryGroup,
    activeLiveView,
    activePageSlug,
    activeHeadingId,
    renderedHtml,
    selectPage,
    firstPageSlugOfGroup,
    scrollToHeading,
  }
}
