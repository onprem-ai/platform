/**
 * The transcription panel starts its form from the deploy profile's multipart smoke
 * test: the text parts pre-fill editable fields, the parts are shown read-only, and a
 * run sends the parts in their order with the operator's chosen file in the file part.
 * The profile's sample bytes never reach the browser.
 */

import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import PlaygroundTranscriptionPanel from '@/components/playground/PlaygroundTranscriptionPanel.vue'
import type { PlaygroundModel, PlaygroundPassthroughSmokeTest } from '@/composables/usePlaygroundModels'
import type { PlaygroundGatewayContext } from '@/components/playground/playground-gateway-context'

const fetchFromApiGateway = vi.fn()
vi.mock('@/composables/usePlaygroundChat', () => ({
  fetchFromApiGateway: (...args: unknown[]) => fetchFromApiGateway(...args),
  extractPlaygroundApiError: (status: number, body: string) => `HTTP ${status}: ${body}`,
}))
vi.mock('vue-sonner', () => ({ toast: { error: vi.fn(), success: vi.fn() } }))
// The panel opens with a bundled audio sample; the test answers that load itself.
const fetchUrlAsFile = vi.fn()
vi.mock('@/utils/fetchUrlAsFile', () => ({
  fetchUrlAsFile: (...args: unknown[]) => fetchUrlAsFile(...args),
}))

const MULTIPART_SMOKE_TEST: PlaygroundPassthroughSmokeTest = {
  method: 'POST',
  path: '/asr-probe/v1/audio/transcriptions',
  headers: {},
  body: null,
  multipart: [
    {
      name: 'file',
      value: null,
      file: 'smoke-test/hello.wav',
      filename: 'hello.wav',
      content_type: 'audio/wav',
      size_bytes: 79084,
    },
    { name: 'language', value: 'en', file: null, filename: null, content_type: null, size_bytes: null },
  ],
  expected_status: 200,
}

function model(passthroughSmokeTest: PlaygroundPassthroughSmokeTest | null): PlaygroundModel {
  return {
    aiModelId: 'asr-probe',
    schemas: ['openai'],
    displayName: null,
    logoUrl: null,
    playgroundType: 'transcription',
    decisions: false,
    visionCapable: false,
    toolUse: false,
    reasoning: false,
    contextLength: null,
    passthroughSmokeTest,
    passthroughEndpoints: [],
    availability: 'SERVING',
    availabilityReason: null,
    catalogMatched: true,
  }
}

const GATEWAY_CONTEXT = {
  endpoint: { baseUrl: 'http://192.0.2.10:8450' },
  apiKey: { key: '___probe___key' },
} as unknown as PlaygroundGatewayContext

function mountPanel(smokeTest: PlaygroundPassthroughSmokeTest | null) {
  return mount(PlaygroundTranscriptionPanel, {
    props: { model: model(smokeTest), gatewayContext: GATEWAY_CONTEXT },
    global: { stubs: { PlaygroundSamplePicker: true } },
  })
}

async function chooseFile(wrapper: ReturnType<typeof mountPanel>, file: File): Promise<void> {
  const input = wrapper.find('input[type="file"]')
  Object.defineProperty(input.element, 'files', { value: [file], configurable: true })
  await input.trigger('change')
}

async function sentForm(wrapper: ReturnType<typeof mountPanel>): Promise<[string, FormDataEntryValue][]> {
  await wrapper.find('button[title="Run transcription"]').trigger('click')
  await flushPromises()
  expect(fetchFromApiGateway).toHaveBeenCalledTimes(1)
  const [, init] = fetchFromApiGateway.mock.calls[0] as [string, RequestInit]
  return [...(init.body as FormData).entries()]
}

beforeEach(() => {
  fetchUrlAsFile.mockReset()
  fetchUrlAsFile.mockResolvedValue(new File(['___probe___sample'], 'voxpopuli_en.wav', { type: 'audio/wav' }))
  fetchFromApiGateway.mockReset()
  fetchFromApiGateway.mockResolvedValue(new Response('{"text":"as for etchings"}', { status: 200 }))
})

describe('the transcription panel with a multipart smoke test', () => {
  it('pre-fills the text fields from the parts and shows the parts read-only', () => {
    const wrapper = mountPanel(MULTIPART_SMOKE_TEST)

    const language = wrapper.find('[data-testid="transcription-field-language"]')
    expect((language.element as HTMLInputElement).value).toBe('en')
    const parts = wrapper.find('[data-testid="smoke-test-form-parts"]').text()
    expect(parts).toContain('file = @hello.wav (audio/wav, 79 kB)')
    expect(parts).toContain('language = en')
  })

  it('sends the parts in order with the chosen file and the edited text', async () => {
    const wrapper = mountPanel(MULTIPART_SMOKE_TEST)
    const chosen = new File(['___probe___audio'], 'mine.wav', { type: 'audio/wav' })
    await chooseFile(wrapper, chosen)
    await wrapper.find('[data-testid="transcription-field-language"]').setValue('de')

    const entries = await sentForm(wrapper)
    expect(entries.map(([name]) => name)).toEqual(['file', 'language'])
    expect((entries[0][1] as File).name).toBe('mine.wav')
    expect(entries[1][1]).toBe('de')
    const [url, init] = fetchFromApiGateway.mock.calls[0] as [string, RequestInit]
    expect(url).toContain('/asr-probe/v1/audio/transcriptions')
    expect(init.headers).toEqual({ Authorization: 'Bearer ___probe___key' })
  })
})

describe('the transcription panel when it opens', () => {
  it('has the bundled English speech chosen, so a first run sends it', async () => {
    const wrapper = mountPanel(MULTIPART_SMOKE_TEST)
    await flushPromises()

    expect(fetchUrlAsFile).toHaveBeenCalledWith(
      '/playground-samples/voxpopuli_en.wav',
      'voxpopuli_en.wav',
      'audio/wav',
    )
    const entries = await sentForm(wrapper)
    expect((entries[0][1] as File).name).toBe('voxpopuli_en.wav')
  })

  it('never replaces a file the operator chose before the sample loaded', async () => {
    let answerSample!: (file: File) => void
    fetchUrlAsFile.mockReturnValueOnce(new Promise<File>((resolve) => { answerSample = resolve }))
    const wrapper = mountPanel(MULTIPART_SMOKE_TEST)
    await chooseFile(wrapper, new File(['x'], 'mine.wav', { type: 'audio/wav' }))

    answerSample(new File(['y'], 'voxpopuli_en.wav', { type: 'audio/wav' }))
    const entries = await sentForm(wrapper)
    expect((entries[0][1] as File).name).toBe('mine.wav')
  })
})

describe('the transcription panel with a JSON smoke test', () => {
  it('marks the form as absent and sends the model, the file and a set language', async () => {
    const wrapper = mountPanel({
      ...MULTIPART_SMOKE_TEST,
      body: {},
      multipart: null,
    })
    expect(wrapper.find('[data-testid="smoke-test-form-parts"]').text()).toContain('N/A')

    await chooseFile(wrapper, new File(['x'], 'mine.wav', { type: 'audio/wav' }))
    await wrapper.find('[data-testid="transcription-field-language"]').setValue('fr')
    const entries = await sentForm(wrapper)
    expect(entries.map(([name, value]) => [name, typeof value === 'string' ? value : 'file'])).toEqual([
      ['model', 'asr-probe'],
      ['file', 'file'],
      ['language', 'fr'],
    ])
  })
})
