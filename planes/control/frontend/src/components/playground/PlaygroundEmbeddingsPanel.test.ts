/**
 * The embeddings panel sends one request to the selected API gateway endpoint's
 * `/v1/embeddings` with the selected key, and shows the texts ranked by similarity to
 * the query; a refusal from the gateway is shown verbatim.
 */

import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import PlaygroundEmbeddingsPanel from '@/components/playground/PlaygroundEmbeddingsPanel.vue'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import type { PlaygroundGatewayContext } from '@/components/playground/playground-gateway-context'

function model(): PlaygroundModel {
  return {
    aiModelId: 'probe-embed',
    schemas: ['openai'],
    displayName: null,
    logoUrl: null,
    playgroundType: 'embeddings',
    decisions: false,
    visionCapable: false,
    toolUse: false,
    reasoning: false,
    contextLength: null,
    passthroughSmokeTest: null,
    passthroughEndpoints: [],
    availability: 'SERVING',
    availabilityReason: null,
    catalogMatched: true,
  }
}

const gatewayContext: PlaygroundGatewayContext = {
  endpoint: { type: 'public', label: 'Gateway public endpoint', baseUrl: 'https://gateway.invalid/' },
  apiKey: { name: 'pasted (___probe___…)', key: '___probe___-key' },
}

function mountPanel() {
  return mount(PlaygroundEmbeddingsPanel, {
    props: { model: model(), gatewayContext },
  })
}

function vectorFor(text: string): number[] {
  // The query and the first text point the same way; every other text points away.
  if (text.includes('northern lights') || text.includes('Polarlichter')) return [1, 0.1]
  return [0.1, 1]
}

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('the embeddings panel', () => {
  it('posts the query and texts to /v1/embeddings and ranks the texts by similarity', async () => {
    const fetchMock = vi.fn(async (_url: string, init: RequestInit) => {
      const body = JSON.parse(String(init.body)) as { input: string[] }
      const data = body.input.map((text, index) => ({ index, embedding: vectorFor(text) }))
      return new Response(JSON.stringify({ data, usage: { prompt_tokens: 40, total_tokens: 40 } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    })
    vi.stubGlobal('fetch', fetchMock)
    const wrapper = mountPanel()

    await wrapper.find('button[title="Run"]').trigger('click')
    await flushPromises()

    expect(fetchMock).toHaveBeenCalledTimes(1)
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('https://gateway.invalid/v1/embeddings')
    expect((init.headers as Record<string, string>).Authorization).toBe('Bearer ___probe___-key')
    const sent = JSON.parse(String(init.body)) as { model: string; input: string[]; dimensions?: number }
    expect(sent.model).toBe('probe-embed')
    expect(sent.input[0]).toBe('What causes the northern lights?')
    expect(sent.dimensions).toBeUndefined()

    const ranked = wrapper.findAll('ol li').map((item) => item.text())
    expect(ranked).toHaveLength(4)
    expect(ranked[0]).toContain('The northern lights are caused')
    expect(ranked[3]).not.toContain('northern lights')
    expect(wrapper.text()).toContain('4 texts, 2 dimensions')
  })

  it('shows the gateway refusal verbatim and ranks nothing', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ detail: 'dimensions 1024 is not supported' }), { status: 400 })),
    )
    const wrapper = mountPanel()

    await wrapper.find('select').setValue('1024')
    await wrapper.find('button[title="Run"]').trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('HTTP 400: dimensions 1024 is not supported')
    expect(wrapper.findAll('ol li')).toHaveLength(0)
  })
})
