/**
 * The passthrough-JSON panel starts from the deploy profile's passthrough smoke test
 * request, and says plainly when the profile declares none.
 */

import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import PlaygroundPassthroughJsonPanel from '@/components/playground/PlaygroundPassthroughJsonPanel.vue'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'

// The panel opens with a bundled document; the test answers that load itself.
const fetchUrlAsFile = vi.fn()
vi.mock('@/utils/fetchUrlAsFile', () => ({
  fetchUrlAsFile: (...args: unknown[]) => fetchUrlAsFile(...args),
}))

beforeEach(() => {
  fetchUrlAsFile.mockReset()
  fetchUrlAsFile.mockResolvedValue(new File(['___probe___invoice'], 'invoice.png', { type: 'image/png' }))
})

function model(overrides: Partial<PlaygroundModel>): PlaygroundModel {
  return {
    aiModelId: 'ocr-probe',
    schemas: ['openai'],
    displayName: null,
    logoUrl: null,
    playgroundType: 'passthrough-json',
    decisions: false,
    visionCapable: true,
    toolUse: false,
    reasoning: false,
    contextLength: null,
    passthroughSmokeTest: null,
    passthroughEndpoints: [],
    availability: 'SERVING',
    availabilityReason: null,
    catalogMatched: true,
    ...overrides,
  }
}

describe('the passthrough-JSON panel', () => {
  it('says the deploy profile declares no smoke test request, and where the publisher adds one', () => {
    const wrapper = mount(PlaygroundPassthroughJsonPanel, {
      props: { model: model({ passthroughSmokeTest: null }), gatewayContext: null },
    })

    const text = wrapper.text()
    expect(text).toContain('No request example available for this model')
    expect(text).toContain('declares no smoke test request for its passthrough API')
    expect(text).toContain('api.passthrough[].smoke_test')
    expect(text).not.toContain('catalog card')
  })

  it('pre-fills the payload with the smoke test request body and shows its endpoint', () => {
    const wrapper = mount(PlaygroundPassthroughJsonPanel, {
      props: {
        model: model({
          passthroughSmokeTest: {
            method: 'POST',
            path: '/ocr-probe/ocr',
            headers: { 'Content-Type': 'application/json' },
            body: { file: '___probe___', fileType: 1 },
            multipart: null,
            expected_status: 200,
          },
        }),
        gatewayContext: null,
      },
      global: { stubs: { CodeEditor: true, PlaygroundSamplePicker: true } },
    })

    expect(wrapper.text()).toContain('POST /ocr-probe/ocr')
    const component = wrapper.vm as unknown as { payloadText: string }
    expect(JSON.parse(component.payloadText)).toEqual({ file: '___probe___', fileType: 1 })
  })

  it('opens with the bundled invoice in the payload\'s "file" field', async () => {
    const wrapper = mount(PlaygroundPassthroughJsonPanel, {
      props: {
        model: model({
          passthroughSmokeTest: {
            method: 'POST',
            path: '/ocr-probe/ocr',
            headers: { 'Content-Type': 'application/json' },
            body: { file: '___probe___', fileType: 0 },
            multipart: null,
            expected_status: 200,
          },
        }),
        gatewayContext: null,
      },
      global: { stubs: { CodeEditor: true, PlaygroundSamplePicker: true } },
    })
    await flushPromises()
    // FileReader answers on its own turn of the event loop.
    await vi.waitFor(() => {
      const component = wrapper.vm as unknown as { payloadText: string }
      expect(JSON.parse(component.payloadText).file).not.toBe('___probe___')
    })

    expect(fetchUrlAsFile).toHaveBeenCalledWith('/playground-samples/invoice.png', 'invoice.png', 'image/png')
    const component = wrapper.vm as unknown as { payloadText: string }
    const payload = JSON.parse(component.payloadText) as { file: string; fileType: number }
    expect(atob(payload.file)).toBe('___probe___invoice')
    // An image: PaddleX's fileType 1, whatever the example said.
    expect(payload.fileType).toBe(1)
    expect(wrapper.text()).toContain('invoice.png')
  })

  it('leaves a payload without a "file" field as the profile wrote it', async () => {
    const wrapper = mount(PlaygroundPassthroughJsonPanel, {
      props: {
        model: model({
          passthroughSmokeTest: {
            method: 'POST',
            path: '/probe/run',
            headers: { 'Content-Type': 'application/json' },
            body: { text: '___probe___' },
            multipart: null,
            expected_status: 200,
          },
        }),
        gatewayContext: null,
      },
      global: { stubs: { CodeEditor: true, PlaygroundSamplePicker: true } },
    })
    await flushPromises()

    expect(fetchUrlAsFile).not.toHaveBeenCalled()
    const component = wrapper.vm as unknown as { payloadText: string }
    expect(JSON.parse(component.payloadText)).toEqual({ text: '___probe___' })
  })
})
