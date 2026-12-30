/**
 * A typed `model_artifact_inventory` snapshot for one inference node, with one
 * model weight and (optionally) the transfer that is fetching it.
 *
 * The snapshot carries what the control plane decided: each artifact's display
 * state (with its error and whether it may be hidden) and the ids of its
 * transfers. These helpers keep the model weights cache key, its row key, its transfer
 * ids and its display state consistent, as the control plane would send them,
 * instead of each test restating all of them.
 */
import type {
  ArtifactUsage,
  DeployProfileArtifactGroup,
  ErrorDetailView,
  InferenceNodeModelArtifactInventory,
  ModelArtifactDisplayState,
  ModelArtifactInventorySnapshot,
  ModelImageStatus,
  ModelWeightStatus,
  TransferStatus,
} from '@/stores/liveStats'
import { RESOURCE_KIND_MODEL_WEIGHT } from '@/utils/modelArtifactPhases'

const RESOURCE_PHASE_FAILED = 'RESOURCE_PHASE_FAILED'
const RESOURCE_PHASE_IN_PROGRESS = 'RESOURCE_PHASE_IN_PROGRESS'
const RESOURCE_PHASE_READY = 'RESOURCE_PHASE_READY'
const TRANSFER_PHASE_DOWNLOADING = 'TRANSFER_PHASE_DOWNLOADING'
const TRANSFER_PHASE_FAILED = 'TRANSFER_PHASE_FAILED'

/** A display state as the control plane sends it; downloading by default. */
export function displayStateFixture(
  overrides: Partial<ModelArtifactDisplayState> = {},
): ModelArtifactDisplayState {
  return {
    kind: 'downloading',
    label: 'Downloading',
    active: true,
    latest_transfer_id: null,
    error_message: null,
    error_report_id: null,
    error_dismissible: false,
    size_bytes: null,
    completed_bytes: null,
    bytes_per_second: null,
    eta_seconds: null,
    ...overrides,
  }
}

/** The display state of a downloaded artifact of `sizeBytes`. */
export function downloadedStateFixture(sizeBytes: number): ModelArtifactDisplayState {
  return displayStateFixture({ kind: 'downloaded', label: 'Downloaded', active: false, size_bytes: sizeBytes })
}

export const MODEL_WEIGHT_ID = 'nsloth--Qwen3-0.6B-NVFP4'
/** The title the control plane gives the fixture's weight (`display.title`). */
export const MODEL_WEIGHT_TITLE = 'Qwen3-0.6B-NVFP4'
export const TRANSFER_ID = 'transfer-1'
/** The deploy profile both the model weight and the model image of a fixture
 * belong to; a page that aggregates per deploy profile matches on it.
 */
export const DEPLOY_PROFILE_PATH = 'nsloth--qwen3-0.6b-nvfp4--model'
export const MODEL_CATALOG_ID = 'onprem-ai'

/** The usage of an artifact requested by one deploy profile and used by no
 * inference service: listed under that profile, removable. */
export function usageFixture(
  deployProfilePath: string = DEPLOY_PROFILE_PATH,
  overrides: Partial<ArtifactUsage> = {},
): ArtifactUsage {
  return {
    deploy_profiles: [
      {
        model_catalog_id: MODEL_CATALOG_ID,
        deploy_profile_path: deployProfilePath,
        deploy_profile_display_name: 'Qwen3 0.6B',
        deploy_profile_display_subtitle: 'NVFP4',
        in_use: false,
      },
    ],
    inference_services: [],
    removal_blocked_reason: null,
    ...overrides,
  }
}

/** The failure a download reports while the control plane cannot reach the license
 * server: retryable, and the download retries on its own.
 */
export const LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE =
  'Temporary download failure (TransientModelDownloadError): Cannot reach the license '
  + 'server (ConnectError): connection refused by license.api.onprem.ai:443 '
  + '(code: license-server-unavailable)'

export const LICENSE_SERVER_UNAVAILABLE_ERROR: ErrorDetailView = {
  code: 'license-server-unavailable',
  message: LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE,
  retryable: true,
  context: {},
}

/** The group of one deploy profile, holding the named artifact keys, as the
 * control plane sends it when that profile requested them and nothing of it is
 * deployed. */
export function deployProfileGroupFixture(
  overrides: Partial<DeployProfileArtifactGroup> = {},
): DeployProfileArtifactGroup {
  return {
    model_catalog_id: MODEL_CATALOG_ID,
    deploy_profile_path: DEPLOY_PROFILE_PATH,
    deploy_profile_display_name: 'Qwen3 0.6B',
    deploy_profile_display_subtitle: 'NVFP4',
    in_model_catalog: true,
    requested_deploy_profile_digest: 'tree-' + 'a'.repeat(64),
    current_deploy_profile_digest: 'tree-' + 'a'.repeat(64),
    deploy_profile_changed_since_request: false,
    model_weight_keys: [],
    model_image_ids: [],
    inference_services: [],
    ...overrides,
  }
}

/** One weight, keyed and grouped the way the control plane sends it: under the
 * deploy profile its usage names. */
function oneWeightInventory(
  weight: ModelWeightStatus,
  transfer: TransferStatus,
): InferenceNodeModelArtifactInventory {
  const key = `onprem-ai/${weight.model_weights_cache_key}`
  const withTransfer: ModelWeightStatus = {
    ...weight,
    transfer_ids: [transfer.transfer_id],
    display_state: { ...weight.display_state, latest_transfer_id: transfer.transfer_id },
  }
  return modelArtifactInventoryFixture({
    model_weights_by_id: { [key]: withTransfer },
    model_weight_keys: [key],
    transfers_by_id: { [transfer.transfer_id]: transfer },
    deploy_profile_groups: weight.usage.deploy_profiles.map((profile) => deployProfileGroupFixture({
      model_catalog_id: profile.model_catalog_id,
      deploy_profile_path: profile.deploy_profile_path,
      deploy_profile_display_name: profile.deploy_profile_display_name,
      model_weight_keys: [key],
    })),
    unlinked_model_weight_keys: weight.usage.deploy_profiles.length === 0 ? [key] : [],
  })
}

export function modelWeightFixture(
  overrides: Partial<ModelWeightStatus> = {},
): ModelWeightStatus {
  return {
    model_weights_cache_key: MODEL_WEIGHT_ID,
    provider: 'onprem-ai',
    retention_policy: 'RETENTION_POLICY_PINNED',
    requested_at: '2026-09-08T09:00:00Z',
    phase: RESOURCE_PHASE_IN_PROGRESS,
    size_bytes: null,
    unshared_size_bytes: null,
    error: null,
    observed_at: '2026-09-08T09:05:00Z',
    last_used_at: null,
    display: {
      org: 'nsloth',
      title: MODEL_WEIGHT_TITLE,
      details: [
        { label: 'Repository', value: MODEL_WEIGHT_ID },
        { label: 'Files', value: 'Every file of the repository' },
        { label: 'Model weights cache key', value: MODEL_WEIGHT_ID },
      ],
    },
    usage: usageFixture(),
    transfer_ids: [],
    display_state: displayStateFixture(),
    ...overrides,
  }
}

/** One downloaded container image, requested by the fixture's deploy profile. */
export function modelImageFixture(
  modelImageId: string,
  overrides: Partial<ModelImageStatus> = {},
): ModelImageStatus {
  return {
    model_image_id: modelImageId,
    image_reference: modelImageId,
    expected_digest: 'sha256:' + '2c'.repeat(32),
    retention_policy: 'RETENTION_POLICY_RETAIN',
    requested_at: '2026-09-08T09:00:00Z',
    phase: RESOURCE_PHASE_READY,
    digest: 'sha256:' + '2c'.repeat(32),
    size_bytes: 21 * 1024 ** 3,
    error: null,
    observed_at: '2026-09-08T09:05:00Z',
    last_used_at: '2026-09-09T17:40:00Z',
    usage: usageFixture(),
    transfer_ids: [],
    display_state: downloadedStateFixture(21 * 1024 ** 3),
    ...overrides,
  }
}

/** A transfer 16 GB into a 23 GB download: mid-flight, so its row keeps a
 * progress bar and any error it still carries is a leftover of an earlier
 * attempt rather than the row's current condition.
 */
export function transferFixture(overrides: Partial<TransferStatus> = {}): TransferStatus {
  return {
    transfer_id: TRANSFER_ID,
    resource_id: MODEL_WEIGHT_ID,
    resource_kind: RESOURCE_KIND_MODEL_WEIGHT,
    phase: TRANSFER_PHASE_DOWNLOADING,
    completed_bytes: 16 * 1024 ** 3,
    total_bytes: 23 * 1024 ** 3,
    progress_percent: 68,
    bytes_per_second: 60 * 1024 ** 2,
    status_message: 'Downloading 4 of 12 files',
    error: null,
    started_at: '2026-09-08T09:00:05Z',
    updated_at: '2026-09-08T09:05:00Z',
    next_retry_at: null,
    eta_seconds: 120,
    ...overrides,
  }
}

export function modelArtifactInventoryFixture(
  overrides: Partial<InferenceNodeModelArtifactInventory> = {},
): InferenceNodeModelArtifactInventory {
  return {
    inference_node_id: 'node-1',
    display_name: 'gpu-host-1',
    connection_status: 'connected',
    applied_desired_state_revision: 1,
    storage: [],
    model_weights_by_id: {},
    model_images_by_id: {},
    benchmark_file_sets_by_id: {},
    benchmark_file_set_keys: [],
    transfers_by_id: {},
    model_weight_keys: [],
    model_image_ids: [],
    deploy_profile_groups: [],
    unlinked_model_weight_keys: [],
    unlinked_model_image_ids: [],
    ready_to_deploy_deploy_profiles: [],
    ...overrides,
  }
}

/** A node whose model weight is downloading, carrying `error` on the transfer
 * (the shape the panel showed the operator: 68% done, running, and an error box
 * underneath from the attempt that failed before the license key existed).
 */
export function downloadingWeightWithErrorFixture(
  error: ErrorDetailView | null = LICENSE_SERVER_UNAVAILABLE_ERROR,
  deployProfilePath: string = DEPLOY_PROFILE_PATH,
): InferenceNodeModelArtifactInventory {
  const transfer = transferFixture({ error })
  // A running download whose error is a leftover of an earlier attempt: the
  // control plane lets the operator hide it.
  const weight = modelWeightFixture({
    usage: usageFixture(deployProfilePath),
    display_state: displayStateFixture({
      error_message: error?.message ?? null,
      error_dismissible: error !== null,
      size_bytes: transfer.total_bytes,
    }),
  })
  return oneWeightInventory(weight, transfer)
}

/** A node whose model weight waits out its retry backoff: the transfer's
 * status message says "Waiting to retry" and its `next_retry_at` names when
 * the next attempt starts, `retryDelaySeconds` from now.
 */
export function waitingWeightFixture(
  error: ErrorDetailView | null = LICENSE_SERVER_UNAVAILABLE_ERROR,
  retryDelaySeconds: number = 45,
): InferenceNodeModelArtifactInventory {
  const transfer = transferFixture({
    completed_bytes: 0,
    progress_percent: 0,
    bytes_per_second: 0,
    status_message: `Waiting to retry: ${error?.message ?? 'unknown error'}`,
    error,
    next_retry_at: new Date(Date.now() + retryDelaySeconds * 1000).toISOString(),
    eta_seconds: null,
  })
  // Waiting is the error's own condition: it can never be hidden.
  const weight = modelWeightFixture({
    display_state: displayStateFixture({
      kind: 'retry_wait',
      label: 'Waiting to retry',
      error_message: error?.message ?? null,
      size_bytes: transfer.total_bytes,
    }),
  })
  return oneWeightInventory(weight, transfer)
}

/** The same model weight terminal: the download failed with `error`, so the row
 * shows the Failed pill, the error box and the Retry / Dismiss buttons.
 */
export function failedWeightWithErrorFixture(
  error: ErrorDetailView = LICENSE_SERVER_UNAVAILABLE_ERROR,
  deployProfilePath: string = DEPLOY_PROFILE_PATH,
): InferenceNodeModelArtifactInventory {
  const transfer = transferFixture({ phase: TRANSFER_PHASE_FAILED, error, eta_seconds: null })
  const weight = modelWeightFixture({
    usage: usageFixture(deployProfilePath),
    phase: RESOURCE_PHASE_FAILED,
    error,
    display_state: displayStateFixture({
      kind: 'failed',
      label: 'Failed',
      error_message: error.message,
      size_bytes: transfer.total_bytes,
    }),
  })
  return oneWeightInventory(weight, transfer)
}

export function modelArtifactInventorySnapshotFixture(
  ...inventories: InferenceNodeModelArtifactInventory[]
): ModelArtifactInventorySnapshot {
  return {
    generated_at: '2026-09-08T09:05:01Z',
    inference_nodes_by_id: Object.fromEntries(
      inventories.map((inventory) => [inventory.inference_node_id, inventory]),
    ),
    deploy_profile_download_statuses: [],
  }
}
