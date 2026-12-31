import type { ModelWeightDisplay } from '@/stores/liveStats'
/**
 * Presentation of the `model_artifact_inventory` live payload.
 *
 * What an artifact's download state is, whether it is still active, which
 * error it shows and whether that error may be hidden, its size, and where each
 * deploy profile's downloads stand across the inference nodes are all decided
 * by the control plane (`model_artifact_states.py`) and arrive in the payload.
 * This module only presents them: the pill colour of a state, provider names,
 * sizes, speeds and durations, and the retry countdown that ticks in the
 * browser between snapshots. "Model artifact" is the internal name for the two
 * things an inference node downloads for a deploy profile: model weights and
 * model images. Operator wording: a transfer is a "download", a model image is
 * a "container image".
 */
import type {
  ModelArtifactDisplayState,
  ModelWeightProvider,
  TransferStatus,
} from '@/stores/liveStats'
import { formatSize } from '@/utils/formatSize'
import { PILL_AMBER, PILL_DESTRUCTIVE, PILL_NEUTRAL, PILL_PRIMARY } from '@/utils/statusPill'

/** One entry of a deploy profile's `sources` (`GET /api/v1/model-catalog/list`):
 * a model weight identified by download provider and `model_weights_cache_key`.
 */
export interface DeployProfileModelWeightSource {
  provider: string
  model_weights_cache_key: string
  /** How people see the weight, computed by the control plane. */
  display: ModelWeightDisplay
}

/** One entry of a deploy profile's `images` (`GET /api/v1/model-catalog/list`):
 * a model image identified by its reference without digest.
 */
export interface DeployProfileModelImage {
  model_image_id: string
}

/** The key of a model weight in `model_weights_by_id` and in REST paths:
 * `${provider}/${model_weights_cache_key}`. One id may exist under several providers.
 */
export function modelWeightInventoryKey(
  weight: { provider: string; model_weights_cache_key: string },
): string {
  return `${weight.provider}/${weight.model_weights_cache_key}`
}

const PROVIDER_LABELS: Record<ModelWeightProvider, string> = {
  'onprem-ai': 'OnPrem AI',
  'huggingface': 'Hugging Face',
}

/** Operator-facing name of a download provider. Unknown providers (a newer
 * control plane than this frontend) are shown verbatim rather than hidden.
 */
export function providerLabel(provider: string): string {
  return (PROVIDER_LABELS as Record<string, string>)[provider] ?? provider
}

/** Operator-facing name of one model image, used where images and model
 * weights are listed together.
 */
export const MODEL_IMAGE_LABEL = 'Container image'

/** `sha256:abcd…`: the first hex characters of a digest for compact display.
 * The complete digest belongs in a title or the error text, never dropped.
 */
export function shortDigest(digest: string): string {
  const separator = digest.indexOf(':')
  const algorithm = separator === -1 ? '' : `${digest.slice(0, separator)}:`
  const hex = separator === -1 ? digest : digest.slice(separator + 1)
  return hex.length <= 12 ? `${algorithm}${hex}` : `${algorithm}${hex.slice(0, 12)}…`
}

export const RESOURCE_KIND_MODEL_WEIGHT = 'RESOURCE_KIND_MODEL_WEIGHT'
export const RESOURCE_KIND_MODEL_IMAGE = 'RESOURCE_KIND_MODEL_IMAGE'
export const STORAGE_KIND_MODEL_WEIGHTS = 'STORAGE_KIND_MODEL_WEIGHTS'
export const STORAGE_KIND_MODEL_REGISTRY = 'STORAGE_KIND_MODEL_REGISTRY'

const PILL_CLASS_BY_KIND: Record<ModelArtifactDisplayState['kind'], string> = {
  queued: PILL_NEUTRAL,
  downloading: PILL_PRIMARY,
  retry_wait: PILL_AMBER,
  verifying: PILL_PRIMARY,
  paused: PILL_AMBER,
  cancelling: PILL_NEUTRAL,
  removing: PILL_NEUTRAL,
  failed: PILL_DESTRUCTIVE,
  waiting_for_inference_node: PILL_NEUTRAL,
  downloaded: PILL_PRIMARY,
}

/** Tailwind classes for the status pill of one display state; a state this
 * frontend does not know (a newer control plane) gets the neutral pill. */
export function displayStatePillClass(state: ModelArtifactDisplayState): string {
  return PILL_CLASS_BY_KIND[state.kind] ?? PILL_NEUTRAL
}

/** Seconds until a waiting transfer's next attempt starts, from its
 * `next_retry_at` deadline; 0 when the deadline has passed (the node retries
 * momentarily, and a snapshot a moment old is already past it), null when the
 * transfer reports no deadline: a phase that never waits. Kept in the browser
 * because it ticks against the browser's clock between snapshots. */
export function secondsUntilNextRetry(
  transfer: TransferStatus,
  now: number = Date.now(),
): number | null {
  if (transfer.next_retry_at == null) return null
  const deadline = Date.parse(transfer.next_retry_at)
  if (Number.isNaN(deadline)) return null
  return Math.max(0, Math.ceil((deadline - now) / 1000))
}

export function formatSpeed(bytesPerSecond: number): string {
  // Reuse the shared size formatting; only the /s suffix concern stays here.
  // Floor to whole bytes first: the sub-KB tier of formatSize prints the
  // number verbatim and raw speeds may be floats.
  return `${formatSize(Math.floor(bytesPerSecond))}/s`
}

export function formatEta(seconds: number): string {
  if (seconds < 60) return `${seconds}s`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${seconds % 60}s`
  const hours = Math.floor(seconds / 3600)
  const minutes = Math.floor((seconds % 3600) / 60)
  return `${hours}h ${minutes}m`
}
