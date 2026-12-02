<template>
  <!-- A read-only CodeMirror JSON view: the same editor the CodeEditor and
       the JSON playground use, with the JSON language's syntax highlighting,
       never editable. -->
  <!-- min-w-0 and w-full: the view takes its container's width, never
       widening what holds it. It clips; the one scrollbar is the editor's own
       scroller inside, which a caller limits in height with `maxHeight`. -->
  <div ref="editorHost" class="w-full min-w-0 overflow-hidden rounded-md border" />
</template>

<script setup lang="ts">
import { onMounted, onUnmounted, ref, watch } from 'vue'
import { EditorState } from '@codemirror/state'
import { EditorView, lineNumbers } from '@codemirror/view'
import { json } from '@codemirror/lang-json'
import { oneDark } from '@codemirror/theme-one-dark'

defineOptions({ name: 'JsonCodeView' })

const props = defineProps<{
  /** The value to render as highlighted JSON. */
  value: unknown
  /** The tallest the view grows before it scrolls, as a CSS length; unlimited
   * when absent. */
  maxHeight?: string
}>()

const editorHost = ref<HTMLElement | null>(null)
let editorView: EditorView | null = null

function serialized(): string {
  return JSON.stringify(props.value, null, 2)
}

onMounted(() => {
  if (!editorHost.value) return
  editorView = new EditorView({
    parent: editorHost.value,
    state: EditorState.create({
      doc: serialized(),
      extensions: [
        lineNumbers(),
        json(),
        oneDark,
        EditorState.readOnly.of(true),
        EditorView.editable.of(false),
        // A viewer, not an editor: no cursor, no selection highlight, no
        // focus ring -- the text is selectable by the pointer as usual.
        EditorView.theme({
          // The editor fills its container and never outgrows it; the
          // scroller inside scrolls long lines and tall documents.
          '&': { fontSize: '11px', backgroundColor: 'transparent', maxWidth: '100%' },
          '.cm-scroller': { overflow: 'auto', maxHeight: props.maxHeight ?? 'none' },
          '.cm-content': {
            fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace',
            padding: '8px 0',
            caretColor: 'transparent',
          },
          '.cm-gutters': {
            backgroundColor: 'transparent',
            border: 'none',
            color: '#6b7280',
          },
          '&.cm-focused': { outline: 'none' },
        }),
      ],
    }),
  })
})

watch(
  () => props.value,
  () => {
    if (editorView) {
      editorView.dispatch({
        changes: {
          from: 0,
          to: editorView.state.doc.length,
          insert: serialized(),
        },
      })
    }
  },
)

onUnmounted(() => {
  editorView?.destroy()
  editorView = null
})
</script>
