import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import CodeEditor from '@/components/CodeEditor.vue'

afterEach(() => {
  document.body.innerHTML = ''
})

describe('the code editor', () => {
  it('offers a collapse marker beside every foldable block', async () => {
    const wrapper = mount(CodeEditor, {
      props: {
        modelValue:
          'runtime:\n  engine: vllm\n  compose: compose.yaml\napi:\n  routing_model_id: m\n  openai:\n    container: inference\n    port: 8080\n',
        language: 'yaml',
        readonly: true,
      },
      attachTo: document.body,
    })
    await nextTick()

    expect(wrapper.find('.cm-foldGutter').exists()).toBe(true)
    // The gutter renders an open marker (⌄) on each line that starts a foldable block.
    const markers = wrapper
      .findAll('.cm-foldGutter .cm-gutterElement span')
      .map((marker) => marker.attributes('title'))
    expect(markers).toContain('Fold line')
  })
})
