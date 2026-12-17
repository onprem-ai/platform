/**
 * Modality derivation heuristic for catalog models.
 *
 * Extracted from ModelsPage.vue so the models page (modality filter) and the
 * playground (playground type detection for passthrough APIs, e.g. transcription)
 * derive modalities from ONE shared source instead of duplicating the rules.
 */

import type { DeployProfileDisplay } from '@/utils/modelCatalogDeployProfiles'

/** The catalog fields the heuristic reads (a subset of a deploy profile list entry). */
export interface ModalitySourceModel {
  display: Pick<DeployProfileDisplay, 'name' | 'short_description'>
  runtime?: string | null
  embedding?: boolean
  reranking?: boolean
  multimodal?: boolean
  /** The profile's model.capabilities.output names image: the model makes images. */
  image_output?: boolean
  /** The profile's model.capabilities.tool_use: the model calls tools. */
  tool_use?: boolean
}

export function deriveModelModalities(model: ModalitySourceModel): Set<string> {
  const modalities = new Set<string>()
  const name = model.display.name.toLowerCase()
  const description = model.display.short_description.toLowerCase()
  const runtime = (model.runtime ?? '').toLowerCase()

  // Embeddings models
  if (model.embedding && !model.reranking) {
    modalities.add('embeddings')
  }

  // Reranking (colpali-engine or name contains rerank)
  if (runtime === 'colpali-engine' || name.includes('rerank') || description.includes('rerank')) {
    modalities.add('reranking')
  }

  // Vision (multimodal that takes images)
  if (model.multimodal) {
    modalities.add('vision')
  }

  // Audio (multimodal that takes audio or name/desc contains audio)
  if (name.includes('audio') || description.includes('audio') || runtime === 'whisper') {
    modalities.add('audio')
  }

  // Transcription
  if (
    name.includes('transcribe') ||
    description.includes('transcription') ||
    name.includes('whisper')
  ) {
    modalities.add('transcription')
  }

  // Audio Gen (diffusers with audio or ltx)
  if (
    (runtime === 'diffusers' || runtime === 'ltx-pipelines') &&
    (name.includes('audio') || description.includes('audio'))
  ) {
    modalities.add('audio-gen')
  }

  // Image Gen: the profile declares image output, or runs on an image-only engine
  if (model.image_output || runtime === 'diffusers' || runtime === 'ltx-pipelines') {
    modalities.add('image-gen')
  }

  // OCR
  if (runtime === 'paddleocr' || name.includes('ocr') || description.includes('ocr')) {
    modalities.add('ocr')
  }

  // Tools: the profile declares that the model calls tools (model.capabilities.tool_use).
  if (model.tool_use) {
    modalities.add('tools')
  }

  return modalities
}
