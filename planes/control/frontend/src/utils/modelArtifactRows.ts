/**
 * The rows `ModelArtifactsPanel` draws: one per model weight or container
 * image of one inference node, in the deploy profile groups the control plane
 * sent. Kind-specific fields are flattened so both kinds render with one
 * markup (`ModelArtifactRowItem`).
 */
import type {
  ArtifactUsage,
  BenchmarkFileSetStatus,
  InferenceNodeModelArtifactInventory,
  ModelArtifactDisplayState,
  ModelImageStatus,
  ModelWeightStatus,
  TransferStatus,
} from '@/stores/liveStats'
import {
  displayStatePillClass,
  formatEta,
  modelWeightInventoryKey,
  providerLabel,
  secondsUntilNextRetry,
} from '@/utils/modelArtifactPhases'

export type ModelArtifactKind = 'model_weight' | 'model_image' | 'benchmark_file_set'

export type ModelArtifactAction = 'cancel' | 'retry' | 'dismiss' | 'remove' | 'pause' | 'resume'

export interface ModelArtifactRow {
  /** Unique across kinds; used for pending-action bookkeeping. */
  key: string
  kind: ModelArtifactKind
  weight: ModelWeightStatus | null
  image: ModelImageStatus | null
  benchmarkFileSet: BenchmarkFileSetStatus | null
  /** Operator-facing name: a weight's display title (from the control plane) or
   * an image's reference. */
  displayId: string
  /** Hover text: the name plus what the list line leaves out (a weight's
   * organization, cache key and download provider; an image's digests). */
  displayIdTitle: string
  requestedAt: string
  /** The transfer the control plane's state follows; null when none. */
  transfer: TransferStatus | null
  /** Every transfer of the artifact, oldest update first, for the details. */
  transfers: TransferStatus[]
  /** The control plane's display state of the download. */
  state: ModelArtifactDisplayState
  pillClass: string
  /** When the next attempt starts, on a row waiting out its retry backoff;
   * null on every other row and when the node reports no deadline. */
  nextRetryText: string | null
  usage: ArtifactUsage
}

export const weightRowKey = (weight: ModelWeightStatus): string => `model-weight/${modelWeightInventoryKey(weight)}`
export const imageRowKey = (image: ModelImageStatus): string => `model-image/${image.model_image_id}`

/** The waiting row's countdown line -- "next retry in 45s", or "next retry
 * due now" once the node's deadline has passed -- from the transfer's
 * `next_retry_at`, refreshed with every inventory snapshot. */
function nextRetryText(
  state: ModelArtifactDisplayState,
  transfer: TransferStatus | null,
): string | null {
  if (state.kind !== 'retry_wait' || transfer === null) return null
  const seconds = secondsUntilNextRetry(transfer)
  if (seconds === null) return null
  return seconds > 0 ? `next retry in ${formatEta(seconds)}` : 'next retry due now'
}

function transfersOf(
  nodeInventory: InferenceNodeModelArtifactInventory,
  transferIds: readonly string[],
): TransferStatus[] {
  return transferIds
    .map((transferId) => nodeInventory.transfers_by_id[transferId])
    .filter((transfer): transfer is TransferStatus => transfer !== undefined)
}

function rowFor(
  nodeInventory: InferenceNodeModelArtifactInventory,
  artifact: ModelWeightStatus | ModelImageStatus | BenchmarkFileSetStatus,
  fields: Pick<ModelArtifactRow, 'key' | 'kind' | 'weight' | 'image' | 'benchmarkFileSet' | 'displayId' | 'displayIdTitle'>,
): ModelArtifactRow {
  const state = artifact.display_state
  const transfer = state.latest_transfer_id === null
    ? null
    : nodeInventory.transfers_by_id[state.latest_transfer_id] ?? null
  return {
    ...fields,
    requestedAt: artifact.requested_at,
    transfer,
    transfers: transfersOf(nodeInventory, artifact.transfer_ids),
    state,
    pillClass: displayStatePillClass(state),
    nextRetryText: nextRetryText(state, transfer),
    usage: artifact.usage,
  }
}

export function weightRow(
  nodeInventory: InferenceNodeModelArtifactInventory,
  weight: ModelWeightStatus,
): ModelArtifactRow {
  return rowFor(nodeInventory, weight, {
    key: weightRowKey(weight),
    kind: 'model_weight',
    weight,
    image: null,
    benchmarkFileSet: null,
    // The title the control plane names the weight by; the cache key, the
    // organization and the provider on hover, the full facts in the details dialog.
    displayId: weight.display.title,
    displayIdTitle: [
      weight.display.org !== null ? `${weight.display.org} / ${weight.display.title}` : weight.display.title,
      `Model weights cache key: ${weight.model_weights_cache_key}`,
      `Download provider: ${providerLabel(weight.provider)}`,
    ].join('\n'),
  })
}

export function imageRow(
  nodeInventory: InferenceNodeModelArtifactInventory,
  image: ModelImageStatus,
): ModelArtifactRow {
  // The title carries the complete digests: the one the control plane
  // expects and, once pulled, the one the node resolved.
  const digestLines = [`Expected digest: ${image.expected_digest}`]
  if (image.digest) digestLines.push(`Digest on inference node: ${image.digest}`)
  return rowFor(nodeInventory, image, {
    key: imageRowKey(image),
    kind: 'model_image',
    weight: null,
    image,
    benchmarkFileSet: null,
    displayId: image.image_reference,
    displayIdTitle: `${image.image_reference}\n${digestLines.join('\n')}`,
  })
}

export const benchmarkFileSetRowKey = (set: BenchmarkFileSetStatus): string =>
  `benchmark-file-set/${set.provider}/${set.cache_key}`

export function benchmarkFileSetRow(
  nodeInventory: InferenceNodeModelArtifactInventory,
  set: BenchmarkFileSetStatus,
): ModelArtifactRow {
  return rowFor(nodeInventory, set, {
    key: benchmarkFileSetRowKey(set),
    kind: 'benchmark_file_set',
    weight: null,
    image: null,
    benchmarkFileSet: set,
    displayId: set.cache_key,
    displayIdTitle: [
      set.cache_key,
      `Cache key: ${set.cache_key}`,
      `Download provider: ${providerLabel(set.provider)}`,
    ].join('\n'),
  })
}

/** The benchmark file set rows of the node, in the order the control plane sent them. */
export function benchmarkFileSetRows(nodeInventory: InferenceNodeModelArtifactInventory): ModelArtifactRow[] {
  return nodeInventory.benchmark_file_set_keys
    .map((key) => nodeInventory.benchmark_file_sets_by_id[key])
    .filter((set): set is BenchmarkFileSetStatus => set !== undefined)
    .map((set) => benchmarkFileSetRow(nodeInventory, set))
}

/** One group of the panel: a deploy profile, or the artifacts no profile is
 * recorded for. */
export interface ModelArtifactRowGroup {
  /** `${model_catalog_id}/${deploy_profile_path}`; null for the unlinked group. */
  deployProfileKey: string | null
  weightRows: ModelArtifactRow[]
  imageRows: ModelArtifactRow[]
}

/** The rows of the listed keys, in the order the control plane sent them. */
export function rowsForKeys(
  nodeInventory: InferenceNodeModelArtifactInventory,
  weightKeys: readonly string[],
  imageIds: readonly string[],
): Pick<ModelArtifactRowGroup, 'weightRows' | 'imageRows'> {
  return {
    weightRows: weightKeys
      .map((key) => nodeInventory.model_weights_by_id[key])
      .filter((weight): weight is ModelWeightStatus => weight !== undefined)
      .map((weight) => weightRow(nodeInventory, weight)),
    imageRows: imageIds
      .map((imageId) => nodeInventory.model_images_by_id[imageId])
      .filter((image): image is ModelImageStatus => image !== undefined)
      .map((image) => imageRow(nodeInventory, image)),
  }
}
