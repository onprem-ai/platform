<template>
  <div ref="containerRef" class="code-block" :class="{ 'code-block-dark': isDark }"></div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { EditorState } from '@codemirror/state'
import { EditorView, lineNumbers as lineNumbersGutter } from '@codemirror/view'
import { oneDark } from '@codemirror/theme-one-dark'
import { syntaxHighlighting, defaultHighlightStyle } from '@codemirror/language'

// `lineNumbers` is off for single-line commands, where a `1` gutter is decoration
// rather than information; multi-line blocks such as curl examples keep it.
const props = withDefaults(defineProps<{
  value: string
  lineNumbers?: boolean
}>(), {
  lineNumbers: true,
})

const containerRef = ref<HTMLElement | null>(null)
let editorView: EditorView | null = null

const isDark = computed(() => document.documentElement.classList.contains('dark'))

const readOnlyTheme = EditorView.theme({
  '&': { width: '100%', maxWidth: '100%' },
  '.cm-scroller': { overflow: 'auto' },
  '.cm-cursor': { display: 'none !important' },
})

function createExtensions() {
  const extensions = [
    readOnlyTheme,
    ...(props.lineNumbers ? [lineNumbersGutter()] : []),
    EditorState.readOnly.of(true),
    EditorView.editable.of(false),
  ]

  if (isDark.value) {
    extensions.push(oneDark)
  } else {
    extensions.push(syntaxHighlighting(defaultHighlightStyle))
  }

  return extensions
}

function initEditor() {
  if (!containerRef.value) return

  editorView = new EditorView({
    state: EditorState.create({
      doc: props.value,
      extensions: createExtensions(),
    }),
    parent: containerRef.value,
  })
}

function destroyEditor() {
  if (editorView) {
    editorView.destroy()
    editorView = null
  }
}

function recreateEditor() {
  const doc = editorView?.state.doc.toString() ?? props.value
  destroyEditor()
  if (containerRef.value) {
    editorView = new EditorView({
      state: EditorState.create({ doc, extensions: createExtensions() }),
      parent: containerRef.value,
    })
  }
}

watch(() => props.value, (newValue) => {
  if (editorView && editorView.state.doc.toString() !== newValue) {
    editorView.dispatch({
      changes: { from: 0, to: editorView.state.doc.length, insert: newValue },
    })
  }
})

watch(isDark, () => recreateEditor())
watch(() => props.lineNumbers, () => recreateEditor())

onMounted(() => initEditor())
onUnmounted(() => destroyEditor())
</script>

<style scoped>
.code-block {
  border: 1px solid var(--border);
  border-radius: var(--radius);
  font-size: 12px;
  /* The editor's own scroller scrolls first; this is the safety net, so a
     long line can never widen an ancestor that forgot min-w-0 -- it costs a
     scrollbar here instead. */
  max-width: 100%;
  overflow-x: auto;
  overflow-y: hidden;
}

.code-block :deep(.cm-editor) {
  height: 100%;
  width: 100%;
  max-width: 100%;
}

.code-block :deep(.cm-scroller) {
  overflow: auto;
}

.code-block :deep(.cm-content) {
  padding: 8px 0;
}

.code-block :deep(.cm-line) {
  padding: 0 8px;
}

/* Code sits on the card colour in the light theme, like a card or a table. */
.code-block:not(.code-block-dark) :deep(.cm-editor) {
  background-color: var(--card);
}

.code-block:not(.code-block-dark) :deep(.cm-gutters) {
  background-color: var(--muted);
  border-right: 1px solid var(--border);
}
</style>
