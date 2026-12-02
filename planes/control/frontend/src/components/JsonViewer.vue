<template>
  <div ref="editorContainer" class="json-viewer" :class="{ 'json-viewer-dark': isDark }"></div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { EditorState } from '@codemirror/state'
import { EditorView, highlightActiveLineGutter, keymap, lineNumbers } from '@codemirror/view'
import { json } from '@codemirror/lang-json'
import {
  defaultHighlightStyle,
  foldGutter,
  foldKeymap,
  syntaxHighlighting,
} from '@codemirror/language'
import { oneDark } from '@codemirror/theme-one-dark'

const props = defineProps<{
  value: string
}>()

const editorContainer = ref<HTMLElement | null>(null)
const isDark = computed(() => document.documentElement.classList.contains('dark'))
let editorView: EditorView | null = null

const editorTheme = EditorView.theme({
  '&': { height: '100%', width: '100%', maxWidth: '100%' },
  '.cm-scroller': { overflow: 'auto' },
  '.cm-content': { padding: '12px 0' },
  '.cm-line': { padding: '0 12px' },
})

const extensions = (dark: boolean) => [
  editorTheme,
  lineNumbers(),
  foldGutter(),
  highlightActiveLineGutter(),
  keymap.of(foldKeymap),
  json(),
  EditorState.readOnly.of(true),
  EditorView.editable.of(false),
  ...(dark ? [oneDark] : [syntaxHighlighting(defaultHighlightStyle)]),
]

const createEditor = (): void => {
  if (!editorContainer.value) return
  editorView = new EditorView({
    state: EditorState.create({
      doc: props.value,
      extensions: extensions(isDark.value),
    }),
    parent: editorContainer.value,
  })
}

const destroyEditor = (): void => {
  editorView?.destroy()
  editorView = null
}

watch(
  () => props.value,
  (value) => {
    if (!editorView || editorView.state.doc.toString() === value) return
    editorView.dispatch({
      changes: { from: 0, to: editorView.state.doc.length, insert: value },
    })
  },
)

watch(isDark, () => {
  destroyEditor()
  createEditor()
})

onMounted(createEditor)
onUnmounted(destroyEditor)
</script>

<style scoped>
.json-viewer {
  height: 100%;
  min-height: 0;
  overflow: hidden;
  border: 1px solid var(--border);
  border-radius: var(--radius);
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 13px;
}

.json-viewer :deep(.cm-editor) {
  height: 100%;
}

/* Code sits on the card colour in the light theme, like a card or a table. */
.json-viewer:not(.json-viewer-dark) :deep(.cm-editor) {
  background-color: var(--card);
}

.json-viewer:not(.json-viewer-dark) :deep(.cm-gutters) {
  background-color: var(--muted);
  border-right: 1px solid var(--border);
}
</style>
