<template>
  <div ref="editorContainer" class="code-editor" :class="{ 'code-editor-dark': isDark }"></div>
</template>

<script lang="ts">
/** The languages the editor highlights; `text` is plain, unhighlighted text. */
export type CodeEditorLanguage = 'yaml' | 'json' | 'markdown' | 'dotenv' | 'text'
</script>

<script setup lang="ts">
import { ref, onMounted, onUnmounted, watch, computed } from 'vue'
import { EditorState } from '@codemirror/state'
import { EditorView, keymap, lineNumbers, highlightActiveLine, highlightActiveLineGutter } from '@codemirror/view'
import { defaultKeymap, history, historyKeymap } from '@codemirror/commands'
import { yaml } from '@codemirror/lang-yaml'
import { json } from '@codemirror/lang-json'
import { markdown } from '@codemirror/lang-markdown'
import { dotenvLanguage } from '@/components/codeEditorDotenv'
import { oneDark } from '@codemirror/theme-one-dark'
import { syntaxHighlighting, defaultHighlightStyle, foldGutter, foldKeymap } from '@codemirror/language'
import type { Extension } from '@codemirror/state'

const props = withDefaults(defineProps<{
  modelValue: string
  readonly?: boolean
  language?: CodeEditorLanguage
}>(), {
  readonly: false,
  language: 'yaml',
})

const LANGUAGE_EXTENSIONS: Record<CodeEditorLanguage, () => Extension[]> = {
  yaml: () => [yaml()],
  json: () => [json()],
  markdown: () => [markdown()],
  dotenv: () => [dotenvLanguage],
  text: () => [],
}

const emit = defineEmits<{
  'update:modelValue': [value: string]
}>()

const editorContainer = ref<HTMLElement | null>(null)
let editorView: EditorView | null = null

// Check for dark mode
const isDark = computed(() => {
  return document.documentElement.classList.contains('dark')
})

// Theme to constrain editor dimensions and enable scrolling
const editorTheme = EditorView.theme({
  "&": {
    width: "100%",
    maxWidth: "100%",
  },
  ".cm-scroller": {
    overflow: "auto",
  },
})

// Create editor extensions based on theme and readonly state
function createExtensions(dark: boolean, readonly: boolean) {
  const extensions = [
    editorTheme,
    lineNumbers(),
    // Collapse markers beside each foldable block; the language decides what folds
    // (YAML mappings and lists, JSON objects and arrays, Markdown sections).
    foldGutter(),
    highlightActiveLine(),
    highlightActiveLineGutter(),
    history(),
    ...LANGUAGE_EXTENSIONS[props.language](),
    keymap.of([...defaultKeymap, ...historyKeymap, ...foldKeymap]),
    EditorView.updateListener.of((update) => {
      if (update.docChanged) {
        emit('update:modelValue', update.state.doc.toString())
      }
    }),
  ]

  if (dark) {
    extensions.push(oneDark)
  } else {
    extensions.push(syntaxHighlighting(defaultHighlightStyle))
  }

  if (readonly) {
    extensions.push(EditorState.readOnly.of(true))
  }

  return extensions
}

function initEditor() {
  if (!editorContainer.value) return

  const state = EditorState.create({
    doc: props.modelValue,
    extensions: createExtensions(isDark.value, props.readonly),
  })

  editorView = new EditorView({
    state,
    parent: editorContainer.value,
  })
}

function destroyEditor() {
  if (editorView) {
    editorView.destroy()
    editorView = null
  }
}

// Watch for external value changes
watch(() => props.modelValue, (newValue) => {
  if (editorView && editorView.state.doc.toString() !== newValue) {
    editorView.dispatch({
      changes: {
        from: 0,
        to: editorView.state.doc.length,
        insert: newValue,
      },
    })
  }
})

// Watch for theme changes
watch(isDark, () => {
  // Recreate editor with new theme
  const currentValue = editorView?.state.doc.toString() ?? props.modelValue
  destroyEditor()

  if (editorContainer.value) {
    const state = EditorState.create({
      doc: currentValue,
      extensions: createExtensions(isDark.value, props.readonly),
    })
    editorView = new EditorView({
      state,
      parent: editorContainer.value,
    })
  }
})

onMounted(() => {
  initEditor()
})

onUnmounted(() => {
  destroyEditor()
})
</script>

<style scoped>
.code-editor {
  border: 1px solid var(--border);
  border-radius: var(--radius);
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 13px;
}

/* Filling a pane that has its own frame: no second border inside it. */
.code-editor.code-editor-borderless {
  border: none;
  border-radius: 0;
}

.code-editor :deep(.cm-editor) {
  height: 100%;
  width: 100%;
  max-width: 100%;
}

.code-editor :deep(.cm-scroller) {
  overflow: auto;
}

.code-editor :deep(.cm-content) {
  padding: 8px 0;
}

.code-editor :deep(.cm-line) {
  padding: 0 8px;
}

/* Light theme adjustments */
/* Code sits on the card colour in the light theme, like a card or a table. */
.code-editor:not(.code-editor-dark) :deep(.cm-editor) {
  background-color: var(--card);
}

.code-editor:not(.code-editor-dark) :deep(.cm-gutters) {
  background-color: var(--muted);
  border-right: 1px solid var(--border);
}

/* Dark theme is handled by oneDark extension */
</style>
