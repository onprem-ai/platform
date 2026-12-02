import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia } from 'pinia'

import ModelIntegrationMenu from '@/components/ModelIntegrationMenu.vue'
import type { ModelIntegrationContext } from '@/types'

// The undeploy command is the menu's one backend call; everything else here
// is navigation and clipboard work.
vi.mock('@/utils/inferenceServiceCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/inferenceServiceCommands')>()),
  undeployInferenceService: vi.fn(),
}))
const undeployMock = vi.mocked(
  (await import('@/utils/inferenceServiceCommands')).undeployInferenceService,
)

// The menu reads two answers when it mounts and opens: the control plane's version
// and feature flags, and the API gateway's addresses. Each comes back as a refusal
// here, so the composables run their own code and the test never sends a request to
// an address nothing listens on.
vi.mock('axios', async (importOriginal) => {
  const actual = await importOriginal<typeof import('axios')>()
  return {
    ...actual,
    default: {
      ...actual.default,
      get: vi.fn(async () => {
        throw new actual.AxiosError('___probe___ no control plane in this test', 'ERR_NETWORK')
      }),
    },
  }
})

const routerPush = vi.fn()
vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRouter: () => ({ push: routerPush }),
}))

import { undeployInferenceService } from '@/utils/inferenceServiceCommands'

vi.mocked(undeployInferenceService).mockResolvedValue(undefined)

let wrapper: ReturnType<typeof mount> | null = null

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  undeployMock.mockClear()
})

async function mountMenu(context: Partial<ModelIntegrationContext>) {
  wrapper = mount(ModelIntegrationMenu, {
    props: { context: { aiModelId: 'paddleocr-vl', ...context } as ModelIntegrationContext },
    attachTo: document.body,
    global: { plugins: [createPinia()] },
  })
  // The dropdown content renders on its own tick once opened.
  await wrapper.get('[title="Model actions"]').trigger('click')
  for (let attempt = 0; attempt < 3; attempt += 1) {
    await new Promise((resolve) => setTimeout(resolve, 0))
  }
  return wrapper
}

function bodyText(): string {
  return document.body.textContent ?? ''
}

describe('the undeploy item', () => {
  it('is absent when the page cannot resolve the row\'s inference services', async () => {
    await mountMenu({ inferenceServiceIds: null })
    expect(document.body.querySelector('[data-testid="undeploy-model-item"]')).toBeNull()
  })

  it('undeploys every service behind the row, with the machine-gone wording when the node is lost', async () => {
    await mountMenu({
      inferenceServiceIds: ['svc-1', 'svc-2'],
      undeployNodeIsLost: true,
    })

    document.body.querySelector('[data-testid="undeploy-model-item"]')!.dispatchEvent(
      new MouseEvent('click', { bubbles: true }),
    )
    for (let attempt = 0; attempt < 3; attempt += 1) {
      await new Promise((resolve) => setTimeout(resolve, 0))
    }

    // The lost-node wording tells the operator what actually happens.
    expect(bodyText()).toContain('This machine is gone')
    expect(bodyText()).toContain('2 inference services')

    document.body.querySelector('[data-testid="undeploy-model-confirm"]')!.dispatchEvent(
      new MouseEvent('click', { bubbles: true }),
    )
    for (let attempt = 0; attempt < 5; attempt += 1) {
      await new Promise((resolve) => setTimeout(resolve, 0))
    }
    expect(undeployMock).toHaveBeenCalledWith('svc-1')
    expect(undeployMock).toHaveBeenCalledWith('svc-2')
  })

  it('the healthy wording says the node stops the model and frees its GPUs', async () => {
    await mountMenu({ inferenceServiceIds: ['svc-1'], undeployNodeIsLost: false })

    document.body.querySelector('[data-testid="undeploy-model-item"]')!.dispatchEvent(
      new MouseEvent('click', { bubbles: true }),
    )
    for (let attempt = 0; attempt < 3; attempt += 1) {
      await new Promise((resolve) => setTimeout(resolve, 0))
    }
    expect(bodyText()).toContain('stops the model and frees its GPUs')
    expect(bodyText()).toContain('One inference service')
    expect(bodyText()).not.toContain('This machine is gone')
  })
})
