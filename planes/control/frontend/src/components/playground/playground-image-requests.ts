/**
 * The image panel's requests: where they go and what they carry.
 *
 * The panel speaks the OpenAI Images API: `POST .../v1/images/generations` (JSON) and
 * `POST .../v1/images/edits` (a multipart form with one `image` part per reference). The
 * paths come from the endpoints the deploy profile declares; a profile that declares one
 * endpoint only, with a smoke test, is called at the smoke test's path.
 *
 * The profile's smoke test body is the model's own example request. Its fields beyond
 * the ones the panel sets (FLUX's `enhance_prompt`, for example) are shown as editable
 * JSON and sent with every request, so a model's own extension fields reach it without
 * the panel knowing them.
 */

import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import type { PlaygroundMultipartField } from '@/composables/usePlaygroundPassthroughRequest'

/** The fields the panel sets itself; every other field of the example is sent as written. */
const PANEL_FIELDS = new Set(['prompt', 'size', 'n', 'seed', 'response_format', 'image'])

/** The most reference images one edit sends: the OpenAI Images API's limit for edits. */
export const MAX_REFERENCE_IMAGES = 10

/** Sizes the size field offers; any `<width>x<height>` the model takes can be typed. */
export const SUGGESTED_IMAGE_SIZES = [
  '512x512',
  '1024x1024',
  '1024x1536',
  '1536x1024',
  '2048x2048',
  '2048x1024',
  '1024x2048',
  '4096x4096',
] as const

export interface ImageApiPaths {
  /** The API gateway path of the generations endpoint; null when the model has none. */
  generationsPath: string | null
  /** The API gateway path of the edits endpoint; null when the model has none. */
  editsPath: string | null
}

function declaredPath(model: PlaygroundModel, suffix: string): string | null {
  const endpoint = model.passthroughEndpoints.find(
    (candidate) => candidate.method.toUpperCase() === 'POST' && candidate.path.endsWith(suffix),
  )
  return endpoint?.path ?? null
}

export function imageApiPaths(model: PlaygroundModel): ImageApiPaths {
  return {
    generationsPath:
      declaredPath(model, '/images/generations') ?? model.passthroughSmokeTest?.path ?? null,
    editsPath: declaredPath(model, '/images/edits'),
  }
}

/** The example body's fields the panel does not set, as pretty JSON ('{}' without any). */
export function extraFieldsOfExample(model: PlaygroundModel): string {
  const body = model.passthroughSmokeTest?.body ?? {}
  const extra = Object.fromEntries(Object.entries(body).filter(([key]) => !PANEL_FIELDS.has(key)))
  return JSON.stringify(extra, null, 2)
}

/** The example's size when it names one, else 1024x1024. */
export function initialImageSize(model: PlaygroundModel): string {
  const size = model.passthroughSmokeTest?.body?.size
  return typeof size === 'string' && isImageSize(size) ? size : '1024x1024'
}

export function isImageSize(size: string): boolean {
  return /^\d{2,5}x\d{2,5}$/.test(size)
}

/**
 * Reads the extra fields the operator edited. Returns the object, or the reason it is
 * not one, worded for the operator.
 */
export function parseExtraFields(text: string): { fields: Record<string, unknown> } | { error: string } {
  const trimmed = text.trim()
  if (trimmed === '') return { fields: {} }
  let parsed: unknown
  try {
    parsed = JSON.parse(trimmed)
  } catch (error) {
    return { error: `The extra fields are not valid JSON: ${(error as Error).message}` }
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return { error: 'The extra fields must be one JSON object, such as {"enhance_prompt": true}' }
  }
  return { fields: parsed as Record<string, unknown> }
}

export interface ImageRequestInput {
  prompt: string
  size: string
  /** Empty: the model picks a seed. */
  seed: string
  extraFields: Record<string, unknown>
}

/** The JSON body of a generations request. */
export function buildGenerationBody(input: ImageRequestInput): Record<string, unknown> {
  const body: Record<string, unknown> = {
    ...input.extraFields,
    prompt: input.prompt,
    n: 1,
    size: input.size,
    response_format: 'b64_json',
  }
  if (input.seed.trim() !== '') body.seed = Number(input.seed)
  return body
}

function formValue(value: unknown): string {
  return typeof value === 'string' ? value : JSON.stringify(value)
}

/** The multipart form of an edits request: one `image` part per reference, in order. */
export function buildEditFields(input: ImageRequestInput, references: File[]): PlaygroundMultipartField[] {
  const fields: PlaygroundMultipartField[] = references.map((file) => ({ name: 'image', file }))
  for (const [name, value] of Object.entries(input.extraFields)) {
    fields.push({ name, value: formValue(value) })
  }
  fields.push({ name: 'prompt', value: input.prompt })
  fields.push({ name: 'n', value: '1' })
  fields.push({ name: 'size', value: input.size })
  fields.push({ name: 'response_format', value: 'b64_json' })
  if (input.seed.trim() !== '') fields.push({ name: 'seed', value: input.seed.trim() })
  return fields
}

/** The first image of an OpenAI Images API answer, as a URL an <img> shows; null without one. */
export function imageUrlOfAnswer(json: unknown): string | null {
  if (json === null || typeof json !== 'object') return null
  const data = (json as { data?: unknown }).data
  if (!Array.isArray(data) || data.length === 0) return null
  const first = data[0] as { b64_json?: unknown; url?: unknown }
  if (typeof first.b64_json === 'string') {
    // JPEG data starts with /9j/ in base64; every other answer so far is PNG.
    const mediaType = first.b64_json.startsWith('/9j/') ? 'image/jpeg' : 'image/png'
    return `data:${mediaType};base64,${first.b64_json}`
  }
  if (typeof first.url === 'string') return first.url
  return null
}

/** The prompt the model received, when the answer gives one (`revised_prompt`). */
export function revisedPromptOfAnswer(json: unknown): string | null {
  if (json === null || typeof json !== 'object') return null
  const data = (json as { data?: unknown }).data
  if (!Array.isArray(data) || data.length === 0) return null
  const revised = (data[0] as { revised_prompt?: unknown }).revised_prompt
  return typeof revised === 'string' && revised !== '' ? revised : null
}
