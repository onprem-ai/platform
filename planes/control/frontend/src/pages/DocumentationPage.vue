<template>
  <div class="documentation-page space-y-6">
    <!-- The page's own header and its controls never print (print:hidden): the
         printed page is the document alone, and it carries its own title
         (doc-title below). On the title's line, at the right: the group
         tabs, then the page's one action. On a narrow screen that group wraps
         below the title. -->
    <div class="doc-page-header flex flex-wrap items-center gap-2 print:hidden">
      <BookOpen class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Documentation</h1>
      <div class="ml-auto flex items-center gap-3">
        <!-- One tab per documentation group the control plane serves (Guides,
             Concepts, API Reference). A tab opens its group's first page; the
             index on the right of the text lists that group's pages. The strip
             is always drawn; until the index answers it holds a spinner. -->
        <Tabs
          :model-value="activeCategoryGroup?.group"
          @update:model-value="(value) => openGroup(String(value))"
        >
          <TabsList data-testid="documentation-group-tabs">
            <Loader2
              v-if="loading"
              class="mx-3 h-3.5 w-3.5 animate-spin text-muted-foreground"
              data-testid="documentation-group-tabs-loading"
            />
            <template v-else>
              <TabsTrigger
                v-for="group in categoryGroups"
                :key="group.group"
                :value="group.group"
                :data-testid="`documentation-group-tab-${group.group}`"
              >
                {{ group.category }}
              </TabsTrigger>
            </template>
          </TabsList>
        </Tabs>

        <!-- Save the page on screen as a PDF, through the browser's own print
             engine (no PDF library): the dialog it opens offers "Save as PDF"
             as the destination. The button is always drawn; while the page's
             text is on its way it waits disabled with a spinner, and when
             there is no text to save it is disabled and its info icon says
             why. Icon-only, the printer: its accessible name is the
             aria-label, and the hover title says where the PDF comes from. -->
        <div class="flex items-center gap-1.5">
          <Button
            variant="outline"
            size="icon-sm"
            :disabled="!pageReadyForPdf"
            :title="saveAsPdfTitle"
            aria-label="Save as PDF"
            data-testid="documentation-save-as-pdf"
            @click="savePageAsPdf"
          >
            <Loader2
              v-if="documentationBusy"
              class="animate-spin"
              data-testid="documentation-save-as-pdf-loading"
            />
            <Printer v-else />
          </Button>
          <Tooltip v-if="!pageReadyForPdf && !documentationBusy">
            <TooltipTrigger as-child>
              <span
                class="inline-flex cursor-help text-muted-foreground"
                :aria-label="saveAsPdfUnavailableReason"
                data-testid="documentation-save-as-pdf-unavailable"
              >
                <Info class="h-4 w-4" />
              </span>
            </TooltipTrigger>
            <TooltipContent class="max-w-xs">{{ saveAsPdfUnavailableReason }}</TooltipContent>
          </Tooltip>
        </div>
      </div>
    </div>

    <div class="flex gap-8">
      <!-- The page's text -- a failure, the selector, the markdown -- in one column
           of about 80 characters per line, a width that reads comfortably, aligned on
           the left with the page title like every other page. The width is set at the
           text's size (text-sm), so `ch` counts the text's characters. The live view
           a page names is a table, drawn below the text at the full width. -->
      <div class="min-w-0 flex-1">
        <div class="max-w-[80ch] text-sm">
          <div
            v-if="loadError"
            class="rounded-lg border border-destructive/50 bg-destructive/10 px-4 py-3 text-sm text-destructive mb-6"
          >
            <div class="font-medium mb-1">Failed to load documentation</div>
            <pre class="whitespace-pre-wrap break-words font-mono text-xs">{{ loadError }}</pre>
          </div>

          <div v-if="loading" class="text-center py-8 text-muted-foreground animate-pulse">
            Loading documentation...
          </div>

          <div
            v-else-if="pages.length === 0 && !loadError"
            class="text-center py-8 text-muted-foreground"
          >
            No documentation pages found.
          </div>

          <template v-else-if="pages.length > 0">
            <!-- Mobile page selector -->
            <div class="lg:hidden mb-4 w-full print:hidden">
              <select
                aria-label="Page"
                :value="activePageSlug"
                class="w-full rounded-md border border-border bg-background px-3 py-2 text-sm"
                @change="openPage(($event.target as HTMLSelectElement).value)"
              >
                <template
                  v-for="topic in activeCategoryGroup?.topics ?? []"
                  :key="topic.topic ?? ''"
                >
                  <optgroup v-if="topic.label !== null" :label="topic.label">
                    <option v-for="page in topic.pages" :key="page.slug" :value="page.slug">
                      {{ page.title }}
                    </option>
                  </optgroup>
                  <template v-else>
                    <option v-for="page in topic.pages" :key="page.slug" :value="page.slug">
                      {{ page.title }}
                    </option>
                  </template>
                </template>
              </select>
            </div>

            <!-- The printed page's header: which control plane printed it (the
                 same number the sidebar shows, asked of the control plane
                 itself) and the day of printing, above the document's title.
                 Drawn only in print. -->
            <p class="doc-print-header hidden print:block" data-testid="documentation-print-header">
              onprem.ai control plane {{ printedControlPlaneVersion }}, printed {{ printedOn }}
            </p>

            <!-- The document's own title, above its text: the large letters
                 that name what this page holds, on screen and in the printed
                 PDF (the print rules give it a separating line there). -->
            <h1 class="doc-title text-2xl font-semibold mb-6" data-testid="documentation-title">
              {{ activePage?.title }}
            </h1>

            <!-- The page's markdown, and below it the live view a page names, built
                 from the running control plane. -->
            <div
              class="doc-content prose prose-sm dark:prose-invert max-w-none"
              v-html="renderedHtml"
              @click="onContentClick"
            />
          </template>
        </div>
        <OperatorSurfacesTable
          v-if="!loading && activeLiveView === 'operator-surfaces'"
          class="mt-4"
          data-testid="documentation-live-operator-surfaces"
        />
      </div>

      <!-- The index, on the right of the page's text. A page with a live view gives
           its table the full width and draws no index. -->
      <nav
        v-if="!loading && pages.length > 0 && activeLiveView === null"
        class="hidden lg:block w-56 shrink-0"
        data-testid="documentation-index-column"
      >
        <div class="sticky top-8">
          <template v-if="activeCategoryGroup">
            <!-- A group with topics (the guides) lists each topic as a heading that
                 opens and closes its pages. The topic of the page on screen is
                 always open; the others open on a click and stay open. A group
                 without topics lists its pages directly. -->
            <ul class="space-y-0.5 mb-2" data-testid="documentation-index">
              <template v-for="topic in activeCategoryGroup.topics" :key="topic.topic ?? ''">
                <li v-if="topic.topic !== null">
                  <button
                    type="button"
                    class="doc-toc-topic"
                    :aria-expanded="isTopicOpen(topic)"
                    :data-testid="`documentation-index-topic-${topic.topic}`"
                    @click="toggleTopic(topic)"
                  >
                    <ChevronRight
                      class="h-3.5 w-3.5 shrink-0 transition-transform"
                      :class="{ 'rotate-90': isTopicOpen(topic) }"
                      aria-hidden="true"
                    />
                    {{ topic.label }}
                  </button>
                </li>
                <template v-if="isTopicOpen(topic)">
                  <template v-for="page in topic.pages" :key="page.slug">
                    <li>
                      <a
                        href="#"
                        class="doc-toc-link doc-toc-page"
                        :class="{ 'doc-toc-active': page.slug === activePageSlug && !activeHeadingId }"
                        @click.prevent="openPage(page.slug)"
                      >
                        {{ page.title }}
                      </a>
                    </li>
                    <!-- Headings — only shown for active page -->
                    <template v-if="page.slug === activePageSlug">
                      <li v-for="heading in page.headings" :key="heading.id">
                        <a
                          :href="`/docs/${page.slug}#${heading.id}`"
                          class="doc-toc-link doc-toc-heading"
                          :class="[
                            { 'doc-toc-active': activeHeadingId === heading.id },
                            heading.level === 3 ? 'doc-toc-heading-sub' : '',
                          ]"
                          @click.prevent="openPage(page.slug, heading.id)"
                        >
                          {{ heading.text }}
                        </a>
                      </li>
                    </template>
                  </template>
                </template>
              </template>
            </ul>
          </template>
        </div>
      </nav>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { toast } from 'vue-sonner'
import { BookOpen, ChevronRight, Info, Loader2, Printer } from 'lucide-vue-next'
import OperatorSurfacesTable from '@/components/OperatorSurfacesTable.vue'
import { Button } from '@/components/ui/button'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import {
  documentationPageLocation,
  useDocumentation,
  type DocumentationTopic,
} from '@/composables/useDocumentation'
import { copyToClipboard } from '@/utils/clipboard'
import { controlPlaneVersionLabel } from '@/utils/controlPlaneVersion'

const {
  pages,
  categoryGroups,
  activeCategoryGroup,
  loading,
  rendering,
  loadError,
  activePage,
  activePageSlug,
  activeHeadingId,
  activeLiveView,
  renderedHtml,
  selectPage,
  firstPageSlugOfGroup,
  scrollToHeading,
} = useDocumentation()

const router = useRouter()
const currentRoute = useRoute()

// --- The index's topics ---
// A topic is open when it holds the page on screen, or when the reader opened it.
// A group without topics has one entry with no heading, which is always open.

const topicsOpenedByReader = ref(new Set<string>())

function isTopicOpen(topic: DocumentationTopic): boolean {
  if (topic.topic === null) return true
  if (topic.pages.some((page) => page.slug === activePageSlug.value)) return true
  return topicsOpenedByReader.value.has(topic.topic)
}

/** A click on a topic opens or closes its pages. The topic of the page on screen
 * stays open, also on a click: closing it would hide where the reader is. */
function toggleTopic(topic: DocumentationTopic) {
  if (topic.topic === null) return
  if (topic.pages.some((page) => page.slug === activePageSlug.value)) return
  const opened = new Set(topicsOpenedByReader.value)
  if (opened.has(topic.topic)) opened.delete(topic.topic)
  else opened.add(topic.topic)
  topicsOpenedByReader.value = opened
}

// --- The address: /docs/<group>/<page>#<heading> ---
// The address is the one source of the page on screen: a tab, an index entry, a
// link in a page's text all change the address, and the page follows it. /docs
// opens the first group's first page and /docs/<group> that group's first page,
// both by replacing the address, so the back button never lands on a bare /docs.
// An address naming no page opens the first page with a visible toast, never
// silently.

function routeParam(value: string | string[] | undefined): string {
  return (Array.isArray(value) ? value[0] : value) ?? ''
}

/** The address's part after the group: '<topic>/<page>' or '<page>'. */
function routePath(value: string | string[] | undefined): string {
  return (Array.isArray(value) ? value.join('/') : value) ?? ''
}

function showPageOfAddress(): void {
  if (loading.value || pages.value.length === 0) return
  const group = routeParam(currentRoute.params.group)
  const page = routePath(currentRoute.params.page)
  const slug = page ? `${group}/${page}` : group ? firstPageSlugOfGroup(group) : null
  if (slug && pages.value.some((candidate) => candidate.slug === slug)) {
    if (!page) {
      void router.replace(documentationPageLocation(slug))
      return
    }
    selectPage(slug, currentRoute.hash ? currentRoute.hash.slice(1) : undefined)
    return
  }
  if (group) toast.error(`Unknown documentation page: ${page ? `${group}/${page}` : group}`)
  void router.replace(documentationPageLocation(categoryGroups.value[0].pages[0].slug))
}

watch(
  [
    () => currentRoute.params.group,
    () => routePath(currentRoute.params.page),
    () => currentRoute.hash,
    loading,
  ],
  () => showPageOfAddress(),
  { immediate: true },
)

function openPage(slug: string, headingId?: string) {
  // The address the reader is already at changes nothing, so the page would not
  // follow it: a second click on the same section scrolls back to it here.
  if (headingId && slug === activePageSlug.value && currentRoute.hash === `#${headingId}`) {
    scrollToHeading(headingId)
    return
  }
  void router.push({
    ...(documentationPageLocation(slug) as object),
    hash: headingId ? `#${headingId}` : '',
  })
  if (!headingId) window.scrollTo({ top: 0, behavior: 'smooth' })
}

function openGroup(groupName: string) {
  const slug = firstPageSlugOfGroup(groupName)
  if (slug && groupName !== activeCategoryGroup.value?.group) openPage(slug)
}

// A heading's link icon: its address goes to the clipboard and into the address
// bar, the way a section link works on GitHub.
function copyHeadingLink(headingId: string) {
  const slug = activePageSlug.value
  const location = router.resolve({
    ...(documentationPageLocation(slug) as object),
    hash: `#${headingId}`,
  })
  void copyToClipboard(`${window.location.origin}${location.href}`, 'Link copied')
  openPage(slug, headingId)
}

function onContentClick(event: MouseEvent) {
  const headingLink = (event.target as HTMLElement).closest('[data-heading-link]') as HTMLElement | null
  if (headingLink) {
    event.preventDefault()
    if (headingLink.dataset.headingLink) copyHeadingLink(headingLink.dataset.headingLink)
    return
  }
  const target = (event.target as HTMLElement).closest('[data-doc-slug]') as HTMLElement | null
  if (!target) {
    followAppLink(event)
    return
  }
  event.preventDefault()
  const slug = target.dataset.docSlug
  if (!slug) return
  openPage(slug, target.dataset.docAnchor)
}

/** A link from a guide to one of the app's own pages (`/config/security#certificates`)
 * opens in the app, as a menu entry would, instead of loading the app again. A link
 * the app does not route (`/api/...`, another origin, a new tab) stays the browser's. */
function followAppLink(event: MouseEvent) {
  if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
  const anchor = (event.target as HTMLElement).closest('a') as HTMLAnchorElement | null
  const href = anchor?.getAttribute('href')
  if (!anchor || !href || !href.startsWith('/') || href.startsWith('//') || href.startsWith('/api/')) return
  if (anchor.target && anchor.target !== '_self') return
  event.preventDefault()
  void router.push(href)
}

// --- Save as PDF ---

/** The page on screen has text to save: it answered and rendered. */
const pageReadyForPdf = computed(
  () => !loading.value && !rendering.value && renderedHtml.value.length > 0,
)

/** The documentation is still on its way: the index, or the page's own text. */
const documentationBusy = computed(() => loading.value || rendering.value)

const saveAsPdfTitle =
  "Save this page as a PDF: the browser's print dialog opens, and you choose 'Save as PDF' as the destination"

const saveAsPdfUnavailableReason = computed(() => {
  if (loadError.value) {
    return 'Nothing to save as a PDF: the page\'s text did not load. The reason is shown on the page; open the page again, then save.'
  }
  return 'Nothing to save as a PDF: no documentation page is open.'
})

// The browser's own print engine renders the page through the print styles below
// and the app-wide ones in style.css; no PDF library is involved.
function savePageAsPdf() {
  window.print()
}

// --- The printed header ---

// Which control plane printed the page: the control plane's own answer
// (`GET /api/version`, one request per page load, shared with the sidebar's
// version), in the sidebar's vocabulary -- "Not reported" when it did not
// answer. A development checkout is named as one, so a printout from a
// development checkout is never mistaken for an installed release's.
const { reportedVersion, developmentCheckout } = useControlPlaneFacts()

const printedControlPlaneVersion = computed(() => {
  const label = controlPlaneVersionLabel(reportedVersion.value)
  return developmentCheckout.value ? `${label} (development checkout)` : label
})

// The day of the printout, in this browser's locale words.
const printedOn = new Date().toLocaleDateString(undefined, {
  day: 'numeric',
  month: 'short',
  year: 'numeric',
})
</script>

<style scoped>
/* A heading's link icon, after its text: drawn while the pointer is on the heading
   or the icon has keyboard focus, so it is there when wanted and quiet otherwise. */
.doc-content :deep(.doc-heading-link) {
  display: inline-flex;
  align-items: center;
  margin-left: 0.4em;
  vertical-align: middle;
  color: var(--muted-foreground);
  text-decoration: none;
  opacity: 0;
  transition: opacity 0.15s ease;
}

.doc-content :deep(h2:hover .doc-heading-link),
.doc-content :deep(h3:hover .doc-heading-link),
.doc-content :deep(.doc-heading-link:focus-visible) {
  opacity: 1;
}

.doc-content :deep(.doc-heading-link:hover) {
  color: var(--primary);
}

.doc-toc-link {
  display: block;
  padding: 4px 8px;
  border-left: 2px solid transparent;
  border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  text-decoration: none;
  transition: all 0.15s ease;
  cursor: pointer;
}

.doc-toc-topic {
  display: flex;
  width: 100%;
  align-items: center;
  gap: 0.25rem;
  padding: 0.375rem 0.25rem 0.25rem 0;
  font-size: 0.75rem;
  font-weight: 600;
  text-align: left;
  color: var(--muted-foreground);
  border-radius: 0.25rem;
}

.doc-toc-topic:hover {
  color: var(--primary);
}

.doc-toc-topic[aria-expanded='true'] {
  color: var(--foreground);
}

.doc-toc-page {
  font-size: 0.8125rem;
  font-weight: 600;
  color: var(--foreground);
}

.doc-toc-heading {
  font-size: 0.75rem;
  font-weight: 400;
  color: var(--muted-foreground);
  padding-left: 1.25rem;
}

.doc-toc-heading-sub {
  padding-left: 2rem;
}

.doc-toc-link:hover {
  color: var(--primary);
  background-color: var(--accent);
}

.doc-toc-active {
  border-left-color: var(--primary);
  color: var(--primary) !important;
  background-color: var(--accent);
}

/* --- Printing: Save as PDF --- */
/* The printed page is the document alone. The app's chrome is left out: the
   navigation menu and toasts by the app-wide rules in style.css, this page's
   own header, tab strip, page selector and index column by the rules here (the
   index column through an explicit rule because `lg:block` would draw it again
   on paper wider than its breakpoint). The text prints in black on white
   whatever the screen's theme: the tokens `.dark` redefines are back at their
   light values here (mirroring :root in style.css), so nothing depends on the
   browser's "background graphics" setting. The text keeps its reading width
   (80 characters), which matches the paper. */
@media print {
  .documentation-page {
    --foreground: oklch(0.145 0 0);
    --card: oklch(1 0 0);
    --card-foreground: oklch(0.145 0 0);
    --muted: oklch(0.967 0 0);
    --muted-foreground: oklch(0.551 0.023 264.4);
    --accent: oklch(0.977 0.011 176.8);
    --accent-foreground: oklch(0.145 0 0);
    --border: oklch(0.86 0.006 264.5);
    --input: oklch(0.60 0.006 264.5);
    --primary: oklch(0.615 0.119 170.4);
    --destructive: oklch(0.577 0.215 27.3);
    /* Every surface color in the printed region prints exactly -- the live
       view's cards, the code blocks -- not only when the operator turns
       "background graphics" on. */
    -webkit-print-color-adjust: exact;
    print-color-adjust: exact;
  }

  /* The page index never prints: the PDF holds one document, not the menu. */
  [data-testid='documentation-index-column'] {
    display: none !important;
  }

  /* The document's title: on paper it carries a separating line under it. Its
     size, weight and spacing are the screen's own utilities, which print as
     they draw; the text color follows the light tokens above. */
  .doc-title {
    padding-bottom: 0.5rem;
    border-bottom: 1px solid #d0d7de;
  }

  /* The printed header: which control plane printed the page and the day of
     printing, in small muted words above the document's title. The title's
     own separating line parts the two. */
  .doc-print-header {
    margin: 0 0 1rem;
    font-size: 0.75rem;
    color: #57606a;
  }

  /* The text prints in GitHub's print palette -- black on white -- whatever the
     screen's theme; `prose-invert`'s light values are overridden here. Code
     blocks keep Shiki's colors: they carry them inline with their own
     background, so they read on paper as they do on screen. */
  .doc-content {
    --tw-prose-body: #1f2328 !important;
    --tw-prose-headings: #1f2328 !important;
    --tw-prose-bold: #1f2328 !important;
    --tw-prose-counters: #57606a !important;
    --tw-prose-bullets: #57606a !important;
    --tw-prose-quotes: #57606a !important;
    --tw-prose-quote-borders: #d0d7de !important;
    --tw-prose-captions: #57606a !important;
    --tw-prose-code: #1f2328 !important;
    --tw-prose-code-bg: #eff2f5 !important;
    --tw-prose-pre-code: #adbac7 !important;
    --tw-prose-pre-bg: #22272e !important;
    --tw-prose-th-borders: #d0d7de !important;
    --tw-prose-td-borders: #d0d7de !important;
    --tw-prose-links: #0969da !important;
    color: #1f2328;
  }

  /* A code line wider than the paper wraps instead of being cut off at the
     paper's edge; a table row never splits across pages; a heading never ends
     a page alone. */
  .doc-content :deep(pre) {
    white-space: pre-wrap !important;
    overflow-wrap: anywhere !important;
  }
  .doc-content :deep(tr) {
    break-inside: avoid !important;
  }
  .doc-content :deep(h2),
  .doc-content :deep(h3) {
    break-after: avoid !important;
  }
  /* The link icon a heading shows on screen is a screen control; the printed
     heading carries no icon. */
  .doc-content :deep(.doc-heading-link) {
    display: none !important;
  }
}
</style>
