/**
 * What each playground panel holds when it opens, so a first Run works without typing
 * or picking anything. Every default is the operator's to change; the files are
 * samples the playground already ships (playground-sample-assets.ts), never new ones.
 */
import { PLAYGROUND_IMAGE_PROMPTS } from '@/components/playground/playground-image-prompts'
import {
  PLAYGROUND_SAMPLE_ASSETS,
  playgroundSampleUrl,
  type PlaygroundSampleSelection,
} from '@/components/playground/playground-sample-assets'

/** The chat panel's prompt: short, with a checkable answer, and a little reasoning. */
export const DEFAULT_CHAT_PROMPT =
  'A train leaves Zurich at 09:40 and arrives in Geneva at 12:25. How long is the trip? Answer in one sentence.'

/** The image generation panel's prompt: the first of the curated image examples. */
export const DEFAULT_IMAGE_PROMPT = PLAYGROUND_IMAGE_PROMPTS[0].prompt

function sampleSelection(fileName: string): PlaygroundSampleSelection {
  const asset = PLAYGROUND_SAMPLE_ASSETS.find((candidate) => candidate.fileName === fileName)
  if (asset === undefined) {
    throw new Error(`The playground sample "${fileName}" is not in PLAYGROUND_SAMPLE_ASSETS`)
  }
  return { url: playgroundSampleUrl(asset.fileName), filename: asset.fileName, mimeType: asset.mimeType }
}

/** The OCR panel's document: the bundled invoice. */
export const DEFAULT_DOCUMENT_SAMPLE: PlaygroundSampleSelection = sampleSelection('invoice.png')

/** The transcription panel's audio: the bundled 6-second English speech. */
export const DEFAULT_AUDIO_SAMPLE: PlaygroundSampleSelection = sampleSelection('voxpopuli_en.wav')
