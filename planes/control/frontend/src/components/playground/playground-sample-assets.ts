/**
 * Sample asset corpus for the playground, served from /playground-samples/
 * (files copied verbatim from the ai-api-lab template repo, public/samples).
 *
 * Labels, descriptions, categories and source attributions are carried over
 * 1:1 from the template's SamplePickerModal.tsx -- do not invent or edit
 * labels here without checking upstream. Non-ASCII characters in display
 * strings (em-dash, umlauts, left-right arrow) are written as \u escapes so
 * this source file stays ASCII-only (repo rule) while rendering identically
 * in the UI:: = em-dash, \u00fc = u-umlaut, \u2194 = left-right arrow.
 *
 * Three upstream audio entries (ch_be_1682 / ch_ws_1682 / ch_zh_1682) are
 * intentionally absent: the template repo lists them in metadata but does
 * not ship the wav files, so they cannot be served.
 */

export type PlaygroundSampleKind = 'image' | 'audio' | 'document'

export interface PlaygroundSampleAsset {
  fileName: string
  label: string
  description: string
  category: string
  kind: PlaygroundSampleKind
  mimeType: string
  /** Byte size of the shipped asset, shown as a label in the picker. */
  sizeBytes: number
  /** Image rendered in place of the asset itself (PDF thumbnail). */
  thumbFileName?: string
  source?: string
}

/** Shape emitted by PlaygroundSamplePicker when the user picks a sample. */
export interface PlaygroundSampleSelection {
  url: string
  filename: string
  mimeType: string
}

export const PLAYGROUND_SAMPLES_BASE_URL = '/playground-samples'

export function playgroundSampleUrl(fileName: string): string {
  return `${PLAYGROUND_SAMPLES_BASE_URL}/${fileName}`
}

// Source attributions, carried verbatim from the template.
const SWISSDIAL_SOURCE =
  'SwissDial corpus: ETH Zurich (gitlab.inf.ethz.ch/ou-mtc-public/swiss-dial-samples)'
const VOXPOPULI_SOURCE = 'VoxPopuli dataset: European Parliament recordings (CC0)'

// Category names, carried verbatim from the template.
const CATEGORY_IMAGES = 'Images'
const CATEGORY_PDFS = 'PDFs'
const CATEGORY_VOXPOPULI = 'VoxPopuli'
const CATEGORY_SPORT = 'SwissDial: Sport (real speech)'
const CATEGORY_KUCHEN = 'SwissDial: Kuchen (TTS)'
const CATEGORY_CODE_SWITCHING = 'SwissDial: Code-Switching BE\u2194EN (TTS)'
const CATEGORY_BERGEN = 'SwissDial: Bergen/Schnee (MT pipeline)'

const WAV = 'audio/wav'
const SWISS_REAL = 'Swiss German, real speech'
const SWISS_TTS = 'Swiss German, TTS'
const SWISS_MT = 'Swiss German, MT pipeline TTS'
const CODE_SWITCH_TTS = 'Bernese + English code-switch, TTS'

export const PLAYGROUND_SAMPLE_ASSETS: PlaygroundSampleAsset[] = [
  // --- Images ---
  { fileName: 'receipt.jpg', label: 'Receipt', description: 'Store receipt with items', category: CATEGORY_IMAGES, kind: 'image', mimeType: 'image/jpeg', sizeBytes: 46200 },
  { fileName: 'invoice.png', label: 'Invoice', description: 'Business invoice document', category: CATEGORY_IMAGES, kind: 'image', mimeType: 'image/png', sizeBytes: 122381 },
  { fileName: 'handwritten-note.jpg', label: 'Handwritten Note', description: 'Handwritten text on paper', category: CATEGORY_IMAGES, kind: 'image', mimeType: 'image/jpeg', sizeBytes: 81717 },
  { fileName: 'form.png', label: 'Form', description: 'Filled-out paper form', category: CATEGORY_IMAGES, kind: 'image', mimeType: 'image/png', sizeBytes: 112013 },
  { fileName: 'cv_de.thumb.png', label: 'CV (German)', description: 'PDF page as image', category: CATEGORY_IMAGES, kind: 'image', mimeType: 'image/png', sizeBytes: 390965 },

  // --- PDFs ---
  { fileName: 'cv_de.pdf', label: 'CV (German)', description: 'PDF curriculum vitae', category: CATEGORY_PDFS, kind: 'document', mimeType: 'application/pdf', sizeBytes: 78772, thumbFileName: 'cv_de.thumb.png' },

  // --- VoxPopuli ---
  { fileName: 'voxpopuli_en.wav', label: 'VoxPopuli EN', description: 'EU Parliament speech (English, 6s)', category: CATEGORY_VOXPOPULI, kind: 'audio', mimeType: WAV, sizeBytes: 174124, source: VOXPOPULI_SOURCE },

  // --- SwissDial Sample 1: Sport (real speech) ---
  { fileName: 'ch_ag_1682.wav', label: 'AG: Aargau', description: SWISS_REAL, category: CATEGORY_SPORT, kind: 'audio', mimeType: WAV, sizeBytes: 513700, source: SWISSDIAL_SOURCE },
  { fileName: 'ch_bs_1682.wav', label: 'BS: Basel', description: SWISS_REAL, category: CATEGORY_SPORT, kind: 'audio', mimeType: WAV, sizeBytes: 337778, source: SWISSDIAL_SOURCE },
  { fileName: 'ch_gr_1682.wav', label: 'GR: Graub\u00fcnden', description: SWISS_REAL, category: CATEGORY_SPORT, kind: 'audio', mimeType: WAV, sizeBytes: 563658, source: SWISSDIAL_SOURCE },
  { fileName: 'ch_lu_1682.wav', label: 'LU: Luzern', description: SWISS_REAL, category: CATEGORY_SPORT, kind: 'audio', mimeType: WAV, sizeBytes: 398180, source: SWISSDIAL_SOURCE },
  { fileName: 'ch_sg_1682.wav', label: 'SG: St. Gallen', description: SWISS_REAL, category: CATEGORY_SPORT, kind: 'audio', mimeType: WAV, sizeBytes: 351962, source: SWISSDIAL_SOURCE },

  // --- SwissDial Example 3: Kuchen (TTS) ---
  { fileName: 'ag_2.wav', label: 'AG: Aargau', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 162844, source: SWISSDIAL_SOURCE },
  { fileName: 'be_2.wav', label: 'BE: Bern', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 167794, source: SWISSDIAL_SOURCE },
  { fileName: 'bs_2.wav', label: 'BS: Basel', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 164494, source: SWISSDIAL_SOURCE },
  { fileName: 'gr_2.wav', label: 'GR: Graub\u00fcnden', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 169444, source: SWISSDIAL_SOURCE },
  { fileName: 'lu_2.wav', label: 'LU: Luzern', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 168894, source: SWISSDIAL_SOURCE },
  { fileName: 'sg_2.wav', label: 'SG: St. Gallen', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 216194, source: SWISSDIAL_SOURCE },
  { fileName: 'ws_2.wav', label: 'VS: Valais', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 186494, source: SWISSDIAL_SOURCE },
  { fileName: 'zh_2.wav', label: 'ZH: Z\u00fcrich', description: SWISS_TTS, category: CATEGORY_KUCHEN, kind: 'audio', mimeType: WAV, sizeBytes: 165044, source: SWISSDIAL_SOURCE },

  // --- SwissDial Code-Switching: Bernese + English (TTS) ---
  { fileName: 'cs_be_0.wav', label: 'CS: Age', description: CODE_SWITCH_TTS, category: CATEGORY_CODE_SWITCHING, kind: 'audio', mimeType: WAV, sizeBytes: 67144, source: SWISSDIAL_SOURCE },
  { fileName: 'cs_be_1.wav', label: 'CS: Cakes', description: CODE_SWITCH_TTS, category: CATEGORY_CODE_SWITCHING, kind: 'audio', mimeType: WAV, sizeBytes: 188694, source: SWISSDIAL_SOURCE },
  { fileName: 'cs_be_2.wav', label: 'CS: Patience', description: CODE_SWITCH_TTS, category: CATEGORY_CODE_SWITCHING, kind: 'audio', mimeType: WAV, sizeBytes: 107844, source: SWISSDIAL_SOURCE },
  { fileName: 'cs_be_3.wav', label: 'CS: Thanks', description: CODE_SWITCH_TTS, category: CATEGORY_CODE_SWITCHING, kind: 'audio', mimeType: WAV, sizeBytes: 112244, source: SWISSDIAL_SOURCE },

  // --- SwissDial Bergen/Schneefallgrenze (MT pipeline TTS) ---
  { fileName: 'be_8.wav', label: 'BE: Bern', description: SWISS_MT, category: CATEGORY_BERGEN, kind: 'audio', mimeType: WAV, sizeBytes: 227044, source: SWISSDIAL_SOURCE },
  { fileName: 'sg_8.wav', label: 'SG: St. Gallen', description: SWISS_MT, category: CATEGORY_BERGEN, kind: 'audio', mimeType: WAV, sizeBytes: 254616, source: SWISSDIAL_SOURCE },
  { fileName: 'ws_8.wav', label: 'VS: Valais', description: SWISS_MT, category: CATEGORY_BERGEN, kind: 'audio', mimeType: WAV, sizeBytes: 213538, source: SWISSDIAL_SOURCE },
  { fileName: 'zh_8.wav', label: 'ZH: Z\u00fcrich', description: SWISS_MT, category: CATEGORY_BERGEN, kind: 'audio', mimeType: WAV, sizeBytes: 215696, source: SWISSDIAL_SOURCE },
]
