/**
 * Every playground panel opens ready to run: the defaults are a prompt or a sample the
 * playground already ships, so a first Run works without typing or picking anything.
 */

import { describe, expect, it } from 'vitest'
import {
  DEFAULT_AUDIO_SAMPLE,
  DEFAULT_CHAT_PROMPT,
  DEFAULT_DOCUMENT_SAMPLE,
  DEFAULT_IMAGE_PROMPT,
} from '@/components/playground/playground-defaults'
import { PLAYGROUND_IMAGE_PROMPTS } from '@/components/playground/playground-image-prompts'

describe('the playground defaults', () => {
  it('give the chat and image panels a prompt to run', () => {
    expect(DEFAULT_CHAT_PROMPT.trim()).not.toBe('')
    expect(DEFAULT_IMAGE_PROMPT).toBe(PLAYGROUND_IMAGE_PROMPTS[0].prompt)
  })

  it('point the document and audio panels at bundled samples', () => {
    expect(DEFAULT_DOCUMENT_SAMPLE).toEqual({
      url: '/playground-samples/invoice.png',
      filename: 'invoice.png',
      mimeType: 'image/png',
    })
    expect(DEFAULT_AUDIO_SAMPLE).toEqual({
      url: '/playground-samples/voxpopuli_en.wav',
      filename: 'voxpopuli_en.wav',
      mimeType: 'audio/wav',
    })
  })
})
