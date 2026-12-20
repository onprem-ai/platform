/**
 * The rail's availability dot: the control plane's availability, shown once.
 *
 * The dot once read a field no composable ever set, so every model showed amber no
 * matter what state it was in -- while the /apis page showed green for the same
 * models. These tests pin the real field (`availability`, the control plane's) with
 * its colour and the hover reason, so a phantom property or a second judgement cannot
 * drift in silently again, and a deploying model is never painted as a problem.
 */

import { describe, expect, it } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import PlaygroundModelRail from '@/components/playground/PlaygroundModelRail.vue'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'

function model(overrides: Partial<PlaygroundModel>): PlaygroundModel {
  return {
    aiModelId: 'model-a',
    schemas: ['openai'],
    displayName: null,
    logoUrl: null,
    playgroundType: 'chat',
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
    ...overrides,
  }
}

function mountRail(models: PlaygroundModel[]): VueWrapper {
  return mount(PlaygroundModelRail, {
    props: { models, selectedModelId: null, loading: false, error: null },
  })
}

function dotOf(wrapper: VueWrapper, aiModelId: string): Element {
  const button = wrapper.findAll('button').find((element) => element.text().includes(aiModelId))
  if (button === undefined) throw new Error(`no rail item for ${aiModelId}`)
  const dot = button.find('span.h-2')
  if (dot === undefined) throw new Error(`no serving dot on the ${aiModelId} item`)
  return dot.element
}

describe('the availability dot', () => {
  it('is emerald when the model serves', () => {
    const wrapper = mountRail([model({ aiModelId: 'qwen3.8-27b' })])

    const dot = dotOf(wrapper, 'qwen3.8-27b')

    expect(dot.className).toContain('bg-emerald-500')
    expect(dot.getAttribute('title')).toBe('Serving -- a client sending this name gets an answer')
  })

  it('is the in-progress colour, never amber, while the model deploys', () => {
    const wrapper = mountRail([
      model({
        aiModelId: 'fresh-model',
        availability: 'DEPLOYING',
        availabilityReason: 'On gpu-1: Downloading model weights',
      }),
    ])

    const dot = dotOf(wrapper, 'fresh-model')

    expect(dot.className).toContain('bg-primary')
    expect(dot.className).not.toContain('bg-amber-500')
    expect(dot.getAttribute('title')).toBe('Deploying: On gpu-1: Downloading model weights')
  })

  it('is amber when the model is degraded, and the hover gives the control plane\'s reason', () => {
    const wrapper = mountRail([
      model({
        aiModelId: 'cohere-transcribe',
        availability: 'DEGRADED',
        availabilityReason:
          "1 of 2 replicas serving; on gpu-2: The inference node's connection to the API gateway is failed",
      }),
    ])

    const dot = dotOf(wrapper, 'cohere-transcribe')

    expect(dot.className).toContain('bg-amber-500')
    expect(dot.getAttribute('title')).toContain('connection to the API gateway')
  })

  it('is amber when the model is saturated, with the control plane\'s reason', () => {
    const wrapper = mountRail([
      model({
        aiModelId: 'busy-model',
        availability: 'SATURATED',
        availabilityReason: 'Serving clients at its capacity',
      }),
    ])

    const dot = dotOf(wrapper, 'busy-model')

    expect(dot.className).toContain('bg-amber-500')
    expect(dot.getAttribute('title')).toBe('Saturated: Serving clients at its capacity')
  })

  it('is red when no replica serves', () => {
    const wrapper = mountRail([
      model({
        aiModelId: 'gone-model',
        availability: 'NOT_SERVING',
        availabilityReason: 'On gpu-1: The inference node has never been heard from',
      }),
    ])

    const dot = dotOf(wrapper, 'gone-model')

    expect(dot.className).toContain('bg-destructive')
    expect(dot.getAttribute('title')).toBe(
      'Not serving: On gpu-1: The inference node has never been heard from',
    )
  })
})
