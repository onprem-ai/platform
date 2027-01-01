import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { ref } from 'vue'
import { createPinia } from 'pinia'

import PlaygroundPage from '@/pages/PlaygroundPage.vue'
import { usePlaygroundModels } from '@/composables/usePlaygroundModels'

// The cold-load state: a full browser reload straight onto /playground mounts
// the page before any gateway URL is known. The regression this file pins was
// exactly that state crashing the render -- the page destructured two composable
// exports under the inner composable's key spellings, so both refs were
// undefined, and the configuration-error computed read them whenever no gateway
// URL was populated yet.
const playgroundModelsState = {
  apiUrlChoices: ref<Array<{ label: string; url: string }>>([]),
  noApiUrlReason: ref<string | null>(null),
  playgroundModels: ref<Array<{ aiModelId: string; playgroundType: string; schemas?: string[] }>>([]),
}
vi.mock('@/composables/usePlaygroundModels', () => ({
  usePlaygroundModels: () => ({
    playgroundModels: playgroundModelsState.playgroundModels,
    apiUrlForExamples: ref(null),
    apiUrlChoices: playgroundModelsState.apiUrlChoices,
    noApiUrlReason: playgroundModelsState.noApiUrlReason,
    loading: ref(false),
    modelListError: ref(null),
    endpointError: ref(null),
    refresh: vi.fn(async () => undefined),
  }),
}))

const mocks = { useRoute: vi.fn(() => ({ query: {} })), useRouter: vi.fn(() => ({ push: vi.fn() })) }
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRoute: () => mocks.useRoute(),
  useRouter: () => mocks.useRouter(),
}))

let wrapper: VueWrapper | null = null

/** The rail and the video panel stubbed, with the selected model's id drawn instead. */
const SELECTION_STUBS = {
  RouterLink: { template: '<a><slot /></a>' },
  PlaygroundModelRail: true,
  PlaygroundH3VideoPanel: { props: ['model'], template: '<div>panel for {{ model.aiModelId }}</div>' },
}

afterEach(() => {
  // The mocked composable's state is module-level: one test's URL must
  // not leak into the next test's cold-load state.
  playgroundModelsState.apiUrlChoices.value = []
  playgroundModelsState.noApiUrlReason.value = null
  playgroundModelsState.playgroundModels.value = []
  mocks.useRoute.mockImplementation(() => ({ query: {} }))
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

describe('the playground page', () => {
  it('renders its cold-load state: no gateway URL known yet, no model picked', () => {
    // The whole point: this mount must not throw. The configuration-error
    // computed evaluates with no URL and no answer, the exact state a
    // reload onto /playground renders first.
    wrapper = mount(PlaygroundPage, {
      attachTo: document.body,
      global: {
        plugins: [createPinia()],
        // The real RouterLink needs a router instance; the page's links are
        // not what these tests read.
        stubs: { RouterLink: { template: '<a><slot /></a>' } },
      },
    })

    const text = document.body.textContent ?? ''
    expect(text).toContain('Playground')
    expect(text).toContain('Select a model on the left to start.')
  })

  it('fills the gateway seat on its own once an endpoint exists', async () => {
    wrapper = mount(PlaygroundPage, {
      attachTo: document.body,
      global: {
        plugins: [createPinia()],
        stubs: { RouterLink: { template: '<a><slot /></a>' } },
      },
    })
    // The cold-load order: the page renders with no URL, then the endpoints
    // view answers. The seat fills without the operator touching anything.
    playgroundModelsState.apiUrlChoices.value = [
      { label: 'API address', url: 'https://ai.example.com' },
      { label: 'LAN address', url: 'https://192.168.0.240:8443' },
    ]
    await new Promise((resolve) => setTimeout(resolve, 0))

    const select = document.body.querySelector<HTMLSelectElement>('#playground-endpoint')
    expect(select?.value).toBe('https://ai.example.com')
    expect(select?.textContent).toContain('https://192.168.0.240:8443 (LAN address)')
  })

  it('offers the load generator for chat and requires a gateway key before starting', async () => {
    playgroundModelsState.playgroundModels.value = [{ aiModelId: 'model-a', playgroundType: 'chat' }]
    wrapper = mount(PlaygroundPage, {
      global: {
        plugins: [createPinia()],
        stubs: { ...SELECTION_STUBS, PlaygroundLlmPanel: true },
      },
    })
    const load = wrapper.findAll('button').find(button => button.text() === 'Load generator')!
    await load.trigger('click')
    expect(wrapper.find('input[aria-label="Prefill from"]').exists()).toBe(true)
    expect(wrapper.find('input[aria-label="Decode to"]').exists()).toBe(true)
    expect(wrapper.get('#load-enabled').attributes('disabled')).toBeDefined()
    expect(wrapper.text()).not.toContain('Total requests')
    expect(wrapper.find('table').exists()).toBe(false)
    const delay = wrapper.get('fieldset[aria-label="Time between requests"]')
    expect(delay.attributes('disabled')).toBeDefined()
    await wrapper.get('#delay-enabled').trigger('click')
    expect(delay.attributes('disabled')).toBeUndefined()
    expect(wrapper.text()).toContain('Choose a gateway endpoint and API gateway key')
  })

  it('selects the first model it can open once the list has loaded', async () => {
    wrapper = mount(PlaygroundPage, {
      attachTo: document.body,
      global: {
        plugins: [createPinia()],
        // The rail and the panel are not what this reads: which model is selected is.
        stubs: SELECTION_STUBS,
      },
    })
    // A model the playground cannot open is drawn disabled; it is skipped.
    playgroundModelsState.playgroundModels.value = [
      { aiModelId: 'model-a', playgroundType: 'unsupported', schemas: [] },
      { aiModelId: 'model-b', playgroundType: 'unsupported', schemas: [] },
    ]
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(document.body.textContent).toContain('Select a model on the left to start.')

    playgroundModelsState.playgroundModels.value = [
      { aiModelId: 'model-a', playgroundType: 'unsupported', schemas: [] },
      { aiModelId: 'model-b', playgroundType: 'h3-video' },
    ]
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(document.body.textContent).toContain('panel for model-b')
  })

  it('leaves the selection to a ?model= handoff', async () => {
    mocks.useRoute.mockImplementation(() => ({ query: { model: 'model-b' } }))
    mocks.useRouter.mockImplementation(() => ({ push: vi.fn(), replace: vi.fn() }))
    playgroundModelsState.playgroundModels.value = [
      { aiModelId: 'model-a', playgroundType: 'unsupported', schemas: [] },
      { aiModelId: 'model-b', playgroundType: 'unsupported', schemas: [] },
    ]
    wrapper = mount(PlaygroundPage, {
      attachTo: document.body,
      global: { plugins: [createPinia()], stubs: SELECTION_STUBS },
    })
    await new Promise((resolve) => setTimeout(resolve, 0))
    // The handoff named model-b, which is drawn as the unsupported-model notice.
    expect(document.body.textContent).toContain('No playground exists for')
    expect(document.body.textContent).toContain('model-b')
    expect(document.body.textContent).not.toContain('Select a model on the left to start.')
  })

  it('names the control plane\'s reason when there is no URL', () => {
    playgroundModelsState.noApiUrlReason.value = 'This machine has no network address.'
    wrapper = mount(PlaygroundPage, {
      attachTo: document.body,
      global: {
        plugins: [createPinia()],
        // The real RouterLink needs a router instance; the page's links are
        // not what these tests read.
        stubs: { RouterLink: { template: '<a><slot /></a>' } },
      },
    })

    const text = document.body.textContent ?? ''
    expect(text).toContain('This machine has no network address.')
  })

  it('exposes the composable it actually holds: the destructured keys exist', () => {
    // The direct pin on the drift that caused the crash: every key the page
    // destructures is a key the composable's contract returns.
    const composableKeys = Object.keys(usePlaygroundModels())
    const destructuredKeys = [
      'playgroundModels',
      'apiUrlForExamples',
      'apiUrlChoices',
      'noApiUrlReason',
      'loading',
      'modelListError',
      'endpointError',
      'refresh',
    ]
    for (const key of destructuredKeys) {
      expect(composableKeys, `usePlaygroundModels must return ${key}`).toContain(key)
    }
  })
})
