/**
 * The image panel sends to the endpoints the deploy profile declares: generations as
 * JSON, edits as a multipart form with one `image` part per reference, both with the
 * example request's extra fields. A model without an edits endpoint keeps Edit drawn,
 * disabled, with the reason.
 */

import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import PlaygroundImageGenPanel from '@/components/playground/PlaygroundImageGenPanel.vue'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import type { PlaygroundGatewayContext } from '@/components/playground/playground-gateway-context'
import {
  buildEditFields,
  buildGenerationBody,
  extraFieldsOfExample,
  imageApiPaths,
  imageUrlOfAnswer,
  parseExtraFields,
} from '@/components/playground/playground-image-requests'

const fetchFromApiGateway = vi.fn()
vi.mock('@/composables/usePlaygroundChat', () => ({
  fetchFromApiGateway: (...args: unknown[]) => fetchFromApiGateway(...args),
  extractPlaygroundApiError: () => null,
}))
const toastError = vi.fn()
vi.mock('vue-sonner', () => ({ toast: { error: (...args: unknown[]) => toastError(...args), success: vi.fn() } }))

const GENERATIONS = { method: 'POST', path: '/flux-probe/v1/images/generations' }
const EDITS = { method: 'POST', path: '/flux-probe/v1/images/edits' }

function model(overrides: Partial<PlaygroundModel> = {}): PlaygroundModel {
  return {
    aiModelId: 'flux-probe',
    schemas: ['openai'],
    displayName: null,
    logoUrl: null,
    playgroundType: 'image-gen',
    decisions: false,
    visionCapable: false,
    toolUse: false,
    reasoning: false,
    contextLength: null,
    passthroughSmokeTest: null,
    passthroughEndpoints: [GENERATIONS, EDITS],
    availability: 'SERVING',
    availabilityReason: null,
    catalogMatched: true,
    ...overrides,
  }
}

const EXAMPLE = {
  method: 'POST',
  path: '/flux-probe/v1/images/generations',
  headers: { 'Content-Type': 'application/json' },
  body: { prompt: '___probe___ fox', enhance_prompt: true, n: 1, size: '2048x2048' },
  multipart: null,
  expected_status: 200,
}

const GATEWAY_CONTEXT = {
  endpoint: { baseUrl: 'http://192.0.2.10:8450' },
  apiKey: { key: '___probe___key' },
} as unknown as PlaygroundGatewayContext

function mountPanel(overrides: Partial<PlaygroundModel> = {}) {
  return mount(PlaygroundImageGenPanel, {
    props: { model: model(overrides), gatewayContext: GATEWAY_CONTEXT },
    global: { stubs: { PlaygroundExamplePromptsPicker: true } },
  })
}

function buttonNamed(wrapper: ReturnType<typeof mountPanel>, name: string) {
  const button = wrapper.findAll('button').find((candidate) => candidate.text() === name)
  expect(button, `a button named ${name}`).toBeDefined()
  return button!
}

beforeEach(() => {
  toastError.mockReset()
  fetchFromApiGateway.mockReset()
  fetchFromApiGateway.mockResolvedValue(
    new Response('{"data":[{"b64_json":"/9j/___probe___","revised_prompt":"A ___probe___ fox in snow"}]}', {
      status: 200,
    }),
  )
})

describe('the image request helpers', () => {
  it('take the generations and edits paths from the declared endpoints', () => {
    expect(imageApiPaths(model())).toEqual({ generationsPath: GENERATIONS.path, editsPath: EDITS.path })
  })

  it("fall back to the smoke test's path for a model that declares one endpoint only", () => {
    const paths = imageApiPaths(
      model({
        passthroughEndpoints: [{ method: 'POST', path: '/sd-probe/generate' }],
        passthroughSmokeTest: { ...EXAMPLE, path: '/sd-probe/generate' },
      }),
    )
    expect(paths).toEqual({ generationsPath: '/sd-probe/generate', editsPath: null })
  })

  it("keep the example's own fields and leave out the ones the panel sets", () => {
    expect(JSON.parse(extraFieldsOfExample(model({ passthroughSmokeTest: EXAMPLE })))).toEqual({
      enhance_prompt: true,
    })
  })

  it('send the seed only when one is given', () => {
    const input = { prompt: 'p', size: '1024x1024', seed: '', extraFields: { enhance_prompt: true } }
    expect(buildGenerationBody(input)).toEqual({
      enhance_prompt: true,
      prompt: 'p',
      n: 1,
      size: '1024x1024',
      response_format: 'b64_json',
    })
    expect(buildGenerationBody({ ...input, seed: '7' }).seed).toBe(7)
  })

  it('name the reason when the extra fields are not one JSON object', () => {
    expect(parseExtraFields('[1]')).toHaveProperty('error')
    expect(parseExtraFields('{')).toHaveProperty('error')
    expect(parseExtraFields('')).toEqual({ fields: {} })
  })

  it('send every reference as its own image part, and extra values as text', () => {
    const first = new File(['a'], 'a.jpg', { type: 'image/jpeg' })
    const second = new File(['b'], 'b.jpg', { type: 'image/jpeg' })
    const fields = buildEditFields(
      { prompt: 'p', size: '2048x2048', seed: '3', extraFields: { enhance_prompt: true } },
      [first, second],
    )
    expect(fields.map((field) => field.name)).toEqual([
      'image', 'image', 'enhance_prompt', 'prompt', 'n', 'size', 'response_format', 'seed',
    ])
    expect(fields[2]).toEqual({ name: 'enhance_prompt', value: 'true' })
  })

  it('show a JPEG answer as JPEG', () => {
    expect(imageUrlOfAnswer({ data: [{ b64_json: '/9j/abc' }] })).toBe('data:image/jpeg;base64,/9j/abc')
    expect(imageUrlOfAnswer({ data: [{ b64_json: 'iVBOR' }] })).toBe('data:image/png;base64,iVBOR')
  })
})

describe('the image panel', () => {
  it('generates at the declared generations path with the extra fields, and shows the prompt the model received', async () => {
    const wrapper = mountPanel({ passthroughSmokeTest: EXAMPLE })
    await wrapper.find('input[aria-label="Seed"]').setValue('5')

    await wrapper.find('[data-testid="playground-image-run"]').trigger('click')
    await flushPromises()

    const [url, init] = fetchFromApiGateway.mock.calls[0] as [string, RequestInit]
    expect(url).toBe('http://192.0.2.10:8450/flux-probe/v1/images/generations')
    const body = JSON.parse(init.body as string)
    expect(body).toMatchObject({ enhance_prompt: true, size: '2048x2048', seed: 5, response_format: 'b64_json' })
    expect(wrapper.find('img').attributes('src')).toBe('data:image/jpeg;base64,/9j/___probe___')
    expect(wrapper.text()).toContain('A ___probe___ fox in snow')
  })

  it('edits with every chosen reference at the declared edits path', async () => {
    const wrapper = mountPanel({ passthroughSmokeTest: EXAMPLE })
    await buttonNamed(wrapper, 'Edit').trigger('click')
    const input = wrapper.find('input[type="file"]')
    const references = [
      new File(['a'], 'first.jpg', { type: 'image/jpeg' }),
      new File(['b'], 'second.jpg', { type: 'image/jpeg' }),
    ]
    Object.defineProperty(input.element, 'files', { value: references, configurable: true })
    await input.trigger('change')

    // The run button is named after the mode.
    expect(wrapper.find('[data-testid="playground-image-run"]').text()).toBe('Edit')
    await wrapper.find('[data-testid="playground-image-run"]').trigger('click')
    await flushPromises()

    const [url, init] = fetchFromApiGateway.mock.calls[0] as [string, RequestInit]
    expect(url).toBe('http://192.0.2.10:8450/flux-probe/v1/images/edits')
    const entries = [...(init.body as FormData).entries()]
    expect(entries.filter(([name]) => name === 'image').map(([, file]) => (file as File).name)).toEqual([
      'first.jpg',
      'second.jpg',
    ])
    expect(entries.find(([name]) => name === 'enhance_prompt')?.[1]).toBe('true')
  })

  it('keeps Edit drawn but disabled, with the reason, for a model without an edits endpoint', () => {
    const wrapper = mountPanel({ passthroughEndpoints: [GENERATIONS] })

    const edit = buttonNamed(wrapper, 'Edit')
    expect(edit.attributes('disabled')).toBeDefined()
    expect(edit.attributes('title')).toContain('declares no POST /v1/images/edits endpoint')
  })

  it('does not send an edit without a reference image, and says why', async () => {
    const wrapper = mountPanel()
    await buttonNamed(wrapper, 'Edit').trigger('click')
    await wrapper.find('[data-testid="playground-image-run"]').trigger('click')

    expect(fetchFromApiGateway).not.toHaveBeenCalled()
    expect(toastError).toHaveBeenCalledWith('Choose at least one reference image to edit')
  })

  it('says plainly when the model has no endpoint to call', () => {
    const wrapper = mountPanel({ passthroughEndpoints: [], passthroughSmokeTest: null })

    expect(wrapper.text()).toContain('No request example available for this model')
  })
})
