/**
 * The playground's error box: a message in pieces shows each piece on its own, and a
 * piece that is only a URL is a link that opens a new tab; a verbatim gateway or engine
 * error stays one piece, as it came.
 */

import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import PlaygroundErrorMessage from '@/components/playground/PlaygroundErrorMessage.vue'
import { describePlaygroundNetworkFailure } from '@/composables/usePlaygroundChat'

describe('the playground error box', () => {
  it('shows the certificate step, the address as a new-tab link, and the reason', () => {
    const message = describePlaygroundNetworkFailure(
      'https://192.168.0.245/v1/embeddings',
      new TypeError('Failed to fetch'),
    )
    const wrapper = mount(PlaygroundErrorMessage, { props: { message } })

    const paragraphs = wrapper.findAll('p').map((paragraph) => paragraph.text())
    expect(paragraphs).toEqual([
      "Please accept the API gateway's certificate, then run again:",
      'https://192.168.0.245/v1/models',
      'Your browser does not trust this address yet, so it blocked the request (Failed to fetch).',
    ])
    const link = wrapper.get('a')
    expect(link.attributes('href')).toBe('https://192.168.0.245/v1/models')
    expect(link.attributes('target')).toBe('_blank')
    expect(link.attributes('rel')).toBe('noopener noreferrer')
  })

  it('shows a verbatim gateway error as one piece, with no link', () => {
    const wrapper = mount(PlaygroundErrorMessage, {
      props: { message: 'HTTP 400: dimensions 1024 is not supported' },
    })

    expect(wrapper.findAll('p').map((paragraph) => paragraph.text())).toEqual([
      'HTTP 400: dimensions 1024 is not supported',
    ])
    expect(wrapper.find('a').exists()).toBe(false)
  })
})
