/**
 * Composable for rendering markdown with Shiki syntax highlighting.
 *
 * Initializes Shiki asynchronously on first use, falls back to plain
 * marked rendering until the highlighter is ready. Code blocks that
 * arrive while streaming get highlighted as soon as the fence closes.
 */
import { ref } from 'vue'
import { Marked } from 'marked'
import markedShiki from 'marked-shiki'
import { createHighlighter, type Highlighter } from 'shiki'

const highlighterPromise: Promise<Highlighter> = createHighlighter({
  themes: ['github-dark-dimmed', 'github-light'],
  langs: [
    'javascript', 'typescript', 'python', 'bash', 'shell',
    'yaml', 'json', 'html', 'css', 'sql', 'dockerfile',
    'markdown', 'go', 'rust', 'toml', 'ini', 'diff',
  ],
})

let markedInstance: Marked | null = null

async function getMarked(): Promise<Marked> {
  if (markedInstance) return markedInstance

  const highlighter = await highlighterPromise

  markedInstance = new Marked().use(
    markedShiki({
      highlight(code, lang) {
        const validLang = highlighter.getLoadedLanguages().includes(lang) ? lang : 'text'
        return highlighter.codeToHtml(code, {
          lang: validLang,
          theme: 'github-dark-dimmed',
        })
      },
    })
  )

  return markedInstance
}

// Pre-warm: start loading highlighter immediately on import. When it cannot be loaded,
// renderMarkdown shows the text without it.
getMarked().catch((error: unknown) => console.error('The syntax highlighter could not be loaded:', error))

/**
 * Render markdown string to HTML with syntax-highlighted code blocks.
 *
 * During streaming, call this on every content update. Incomplete fenced
 * code blocks render as plain text until the closing fence arrives, then
 * Shiki highlights the complete block.
 */
export async function renderMarkdown(content: string): Promise<string> {
  try {
    const marked = await getMarked()
    return await marked.parse(content)
  } catch {
    // Fallback: return escaped HTML if marked/shiki fails
    return content
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/\n/g, '<br>')
  }
}

/**
 * Composable that provides a reactive rendered HTML ref.
 * Call `update(markdownString)` whenever the source content changes.
 */
export function useMarkdown() {
  const html = ref('')
  let pending = 0

  async function update(content: string) {
    const seq = ++pending
    const result = await renderMarkdown(content)
    // Only apply if no newer update has been requested (prevents flicker during streaming)
    if (seq === pending) {
      html.value = result
    }
  }

  return { html, update }
}
