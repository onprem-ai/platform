import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { reactive } from 'vue'
import axios from 'axios'
import ModelArtifactsPanel from '@/components/ModelArtifactsPanel.vue'
import {
  DEPLOY_PROFILE_PATH,
  LICENSE_SERVER_UNAVAILABLE_ERROR,
  LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE,
  MODEL_CATALOG_ID,
  MODEL_WEIGHT_ID,
  MODEL_WEIGHT_TITLE,
  deployProfileGroupFixture,
  downloadedStateFixture,
  downloadingWeightWithErrorFixture,
  failedWeightWithErrorFixture,
  modelArtifactInventoryFixture,
  modelArtifactInventorySnapshotFixture,
  modelImageFixture,
  modelWeightFixture,
  waitingWeightFixture,
} from '@/testing/modelArtifactInventoryFixture'
import type {
  ErrorDetailView,
  ModelArtifactInventorySnapshot,
} from '@/stores/liveStats'
import { STORAGE_KIND_MODEL_REGISTRY, STORAGE_KIND_MODEL_WEIGHTS } from '@/utils/modelArtifactPhases'

// An operator adds the license key while a download is already running again; the
// row then shows live progress AND the error of the attempt that failed before the
// key existed. That error is real and must stay whole, so it may only leave
// the card by the operator's own hand -- the X --
// and only while the row is not in a state whose meaning IS that error.
const liveStats = reactive({
  modelArtifactInventory: null as ModelArtifactInventorySnapshot | null,
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStatsStore: () => liveStats,
  useLiveStream: () => liveStats,
}))
vi.mock('vue-sonner', () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}))
vi.mock('axios', () => ({ default: { post: vi.fn() } }))

const ERROR_SELECTOR = '[data-testid="model-artifact-error"]'
const ERROR_OPEN_SELECTOR = '[data-testid="model-artifact-error-open"]'
const STATE_SELECTOR = '[data-testid="model-artifact-state"]'
const DISMISS_SELECTOR = '[data-testid="dismiss-model-artifact-error"]'
const REPORT_SELECTOR = '[data-testid="model-artifact-error-report"]'

const mountedWrappers: Array<{ unmount: () => void }> = []

function mountPanel(grouping?: 'by-kind' | 'by-deploy-profile') {
  const wrapper = mount(ModelArtifactsPanel, {
    props: grouping === undefined ? { inferenceNodeId: 'node-1' } : { inferenceNodeId: 'node-1', grouping },
    attachTo: document.body,
    global: {
      stubs: {
        RouterLink: { props: ['to'], template: '<a><slot /></a>' },
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
      },
    },
  })
  mountedWrappers.push(wrapper)
  return wrapper
}

/** Push a new snapshot the way the socket would, then let the watchers run. */
async function pushSnapshot(
  wrapper: ReturnType<typeof mountPanel>,
  snapshot: ModelArtifactInventorySnapshot,
): Promise<void> {
  liveStats.modelArtifactInventory = snapshot
  await wrapper.vm.$nextTick()
  await wrapper.vm.$nextTick()
}

/** The body of the open error dialog (the shared InfoHint's dialog); it renders
 * into document.body, outside the wrapper. */
function errorDialog(): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(ERROR_SELECTOR)
}

/** Click the alert icon in the row's state pill and return the error dialog. */
async function openErrorDialog(wrapper: ReturnType<typeof mountPanel>): Promise<HTMLElement> {
  await wrapper.get(ERROR_OPEN_SELECTOR).trigger('click')
  await flushPromises()
  const dialog = errorDialog()
  expect(dialog).not.toBeNull()
  return dialog!
}

/** Open the error dialog and press its "Dismiss error" button. */
async function dismissErrorFromDialog(wrapper: ReturnType<typeof mountPanel>): Promise<void> {
  const dismiss = (await openErrorDialog(wrapper)).querySelector<HTMLElement>(DISMISS_SELECTOR)
  expect(dismiss).not.toBeNull()
  expect(dismiss!.getAttribute('aria-label')).toBe('Dismiss error details')
  dismiss!.click()
  await flushPromises()
}

/** Downloading, with `message` as the leftover error on the running transfer. */
function runningSnapshot(message: string | null = LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE): ModelArtifactInventorySnapshot {
  const error: ErrorDetailView | null = message === null
    ? null
    : { ...LICENSE_SERVER_UNAVAILABLE_ERROR, message }
  return modelArtifactInventorySnapshotFixture(
    downloadingWeightWithErrorFixture(error),
  )
}

/** The same transfer and message, terminal: the row has failed. */
function failedSnapshot(message: string = LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE): ModelArtifactInventorySnapshot {
  return modelArtifactInventorySnapshotFixture(
    failedWeightWithErrorFixture({ ...LICENSE_SERVER_UNAVAILABLE_ERROR, message }),
  )
}

beforeEach(() => {
  liveStats.modelArtifactInventory = null
  document.body.innerHTML = ''
})

// The panel's dialogs and menus render into document.body outside the
// component; a wrapper left mounted would keep reacting to the next test's
// snapshots against a body that was cleared underneath it.
afterEach(() => {
  mountedWrappers.splice(0).forEach((wrapper) => wrapper.unmount())
})

describe('ModelArtifactsPanel error dialog', () => {
  it('marks a row with an error by an alert icon in its state pill, not inline text', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot())

    const pill = wrapper.get(STATE_SELECTOR)
    expect(pill.text()).toContain('Downloading')
    expect(pill.find(ERROR_OPEN_SELECTOR).exists()).toBe(true)
    // The row itself carries no paragraph: the error is one click away.
    expect(wrapper.text()).not.toContain(LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE)
    expect(errorDialog()).toBeNull()
  })

  it('opens the complete error of a running download in a dialog, whole', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot())

    const dialog = await openErrorDialog(wrapper)
    // The shared alert dialog (InfoHint) is headed by the row's state and name.
    expect(document.querySelector('[role="dialog"]')!.textContent).toContain(`Downloading: ${MODEL_WEIGHT_TITLE}`)
    expect(dialog.textContent).toContain(LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE)
    // The download itself is unaffected by the leftover error.
    expect(wrapper.text()).toContain(MODEL_WEIGHT_TITLE)
    expect(wrapper.text()).toContain('Downloading')
  })

  it('dismisses the leftover error of a running download from its dialog', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot())
    await dismissErrorFromDialog(wrapper)

    expect(errorDialog()).toBeNull()
    expect(wrapper.find(ERROR_OPEN_SELECTOR).exists()).toBe(false)
    // Dismissing hides text only: the row, its progress and its phase stay.
    expect(wrapper.text()).toContain(MODEL_WEIGHT_TITLE)
    // The node's status line sits behind the state pill's info icon.
    expect(wrapper.text()).not.toContain('Downloading 4 of 12 files')
    expect(wrapper.find('[data-testid="model-artifact-status-open"]').attributes('aria-label'))
      .toBe('Downloading 4 of 12 files')
  })

  it('shows a different error on the same running transfer instead of keeping it hidden', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot())
    await dismissErrorFromDialog(wrapper)
    expect(wrapper.find(ERROR_OPEN_SELECTOR).exists()).toBe(false)

    await pushSnapshot(wrapper, runningSnapshot('connection reset by peer'))

    expect((await openErrorDialog(wrapper)).textContent).toContain('connection reset by peer')
  })

  it('shows a dismissed error again once the row itself has failed', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot())
    await dismissErrorFromDialog(wrapper)
    expect(wrapper.find(ERROR_OPEN_SELECTOR).exists()).toBe(false)

    // Same transfer, same message, now terminal: the failure can only be
    // understood through its error, so the earlier dismissal no longer covers it.
    await pushSnapshot(wrapper, failedSnapshot())

    expect(wrapper.get(STATE_SELECTOR).text()).toContain('Failed')
    const dialog = await openErrorDialog(wrapper)
    expect(dialog.textContent).toContain(LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE)
    // A failed row is acted on with "Retry download" / "Dismiss failed download",
    // not by hiding its text.
    expect(dialog.querySelector(DISMISS_SELECTOR)).toBeNull()
  })

  it('shows the error again when the transfer clears it and a new one arrives', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot())
    await dismissErrorFromDialog(wrapper)
    expect(wrapper.find(ERROR_OPEN_SELECTOR).exists()).toBe(false)

    // A clean snapshot carries no error text at all; nothing is owed to the
    // operator, and the dismissal stays bound to the message it was given.
    await pushSnapshot(wrapper, runningSnapshot(null))
    expect(wrapper.find(ERROR_OPEN_SELECTOR).exists()).toBe(false)

    await pushSnapshot(wrapper, runningSnapshot('checksum mismatch on shard 3'))
    expect((await openErrorDialog(wrapper)).textContent).toContain('checksum mismatch on shard 3')
  })
})

describe('ModelArtifactsPanel renders the control plane state', () => {
  it('shows the label, the error and whether it may be hidden exactly as sent', async () => {
    const wrapper = mountPanel()
    const snapshot = runningSnapshot()
    const weight = Object.values(snapshot.inference_nodes_by_id['node-1'].model_weights_by_id)[0]
    // The control plane says the error is the row's condition: no dismissal,
    // whatever the transfer looks like.
    weight.display_state = {
      ...weight.display_state,
      kind: 'verifying',
      label: 'Verifying',
      error_message: 'signature check pending',
      error_dismissible: false,
      size_bytes: 5 * 1024 ** 3,
    }
    await pushSnapshot(wrapper, snapshot)

    expect(wrapper.text()).toContain('Verifying')
    expect(wrapper.text()).toContain('5 GB')
    const dialog = await openErrorDialog(wrapper)
    expect(dialog.textContent).toContain('signature check pending')
    expect(dialog.querySelector(DISMISS_SELECTOR)).toBeNull()
  })

  it('names the error report of the error it shows, linked, and N/A when the error names none', async () => {
    const wrapper = mountPanel()
    const snapshot = runningSnapshot()
    const weight = Object.values(snapshot.inference_nodes_by_id['node-1'].model_weights_by_id)[0]
    weight.display_state = {
      ...weight.display_state,
      kind: 'retry_wait',
      label: 'Waiting to retry',
      error_message: 'the model storage refused the request',
      error_report_id: '0b6f3c1e-9a52-4d7e-8f21-3c5a7e9d1b42',
      error_dismissible: false,
    }
    await pushSnapshot(wrapper, snapshot)
    const report = (await openErrorDialog(wrapper)).querySelector<HTMLElement>(REPORT_SELECTOR)!
    expect(report.textContent).toContain('Error report ID')
    const link = report.querySelector<HTMLElement>('[data-testid="short-uuid-link"]')!
    expect(link.textContent?.trim()).toBe('0b6f3c1e')
    expect(link.getAttribute('title')).toContain('0b6f3c1e-9a52-4d7e-8f21-3c5a7e9d1b42')

    // A fresh snapshot whose error names no report: the line stays, with N/A.
    const withoutReport = runningSnapshot()
    const sameWeight = Object.values(withoutReport.inference_nodes_by_id['node-1'].model_weights_by_id)[0]
    sameWeight.display_state = {
      ...sameWeight.display_state,
      kind: 'retry_wait',
      label: 'Waiting to retry',
      error_message: 'the model storage refused the request',
      error_report_id: null,
      error_dismissible: false,
    }
    await pushSnapshot(wrapper, withoutReport)
    expect(errorDialog()!.querySelector(REPORT_SELECTOR)!.textContent).toContain('N/A')
  })

  it('shows the ETA the control plane computed', async () => {
    const wrapper = mountPanel()
    const snapshot = runningSnapshot(null)
    Object.values(snapshot.inference_nodes_by_id['node-1'].transfers_by_id)[0].eta_seconds = 125
    await pushSnapshot(wrapper, snapshot)
    expect(wrapper.text()).toContain('2m 5s')
  })
})

describe('ModelArtifactsPanel waiting-to-retry rows', () => {
  /** A snapshot of a download waiting out its retry backoff. */
  function waitingSnapshot(retryDelaySeconds = 45): ModelArtifactInventorySnapshot {
    return modelArtifactInventorySnapshotFixture(
      waitingWeightFixture(LICENSE_SERVER_UNAVAILABLE_ERROR, retryDelaySeconds),
    )
  }

  it('says when the next attempt starts, beside the error that explains the wait', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, waitingSnapshot())

    expect(wrapper.text()).toContain('Waiting to retry')
    expect((await openErrorDialog(wrapper)).textContent).toContain(LICENSE_SERVER_UNAVAILABLE_ERROR_MESSAGE)
    // The countdown answers the operator's "when will it retry" next to the
    // error that answers "why is it waiting".
    expect(wrapper.text()).toContain('next retry in 45s')
    expect(wrapper.text()).not.toContain('next retry due now')
  })

  it('says the next retry is due now once the deadline has passed', async () => {
    const wrapper = mountPanel()
    // A snapshot a moment old already carries a past deadline.
    await pushSnapshot(wrapper, waitingSnapshot(-30))

    expect(wrapper.text()).toContain('next retry due now')
    expect(wrapper.text()).not.toContain('next retry in')
  })

  it('shows no countdown when the node reports no deadline', async () => {
    const wrapper = mountPanel()
    const snapshot = waitingSnapshot()
    const transfer = Object.values(snapshot.inference_nodes_by_id['node-1'].transfers_by_id)[0]
    transfer.next_retry_at = null
    await pushSnapshot(wrapper, snapshot)

    expect(wrapper.text()).toContain('Waiting to retry')
    expect(wrapper.text()).not.toContain('next retry')
  })

  it('offers the retry action on a waiting row, next to cancel, and posts the retry command', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, waitingSnapshot())

    const retry = wrapper.get('[aria-label="Retry download"]')
    expect(retry.attributes('disabled')).toBeUndefined()
    await retry.trigger('click')
    await flushPromises()

    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/cached-file-sets/retry',
      { inference_node_id: 'node-1', provider: 'onprem-ai', cache_key: MODEL_WEIGHT_ID },
    )
    // A waiting row keeps its cancel action; only a failed row offers the
    // dismiss, and this row is still live.
    expect(wrapper.find('[aria-label="Cancel download"]').exists()).toBe(true)
    expect(wrapper.find('[aria-label="Dismiss failed download"]').exists()).toBe(false)
  })
})

describe('ModelArtifactsPanel pause and resume', () => {
  it('pauses a running download and posts the pause command', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot())

    const pause = wrapper.get('[aria-label="Pause download"]')
    expect(pause.attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[aria-label="Resume download"]').exists()).toBe(false)
    await pause.trigger('click')
    await flushPromises()

    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/cached-file-sets/pause',
      { inference_node_id: 'node-1', provider: 'onprem-ai', cache_key: MODEL_WEIGHT_ID },
    )
  })

  it('shows a paused download as Paused and resumes it', async () => {
    const wrapper = mountPanel()
    const snapshot = runningSnapshot()
    const weight = Object.values(snapshot.inference_nodes_by_id['node-1'].model_weights_by_id)[0]
    weight.display_state = { ...weight.display_state, kind: 'paused', label: 'Paused', bytes_per_second: null }
    await pushSnapshot(wrapper, snapshot)

    expect(wrapper.text()).toContain('Paused')
    expect(wrapper.find('[aria-label="Pause download"]').exists()).toBe(false)
    await wrapper.get('[aria-label="Resume download"]').trigger('click')
    await flushPromises()

    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/cached-file-sets/resume',
      { inference_node_id: 'node-1', provider: 'onprem-ai', cache_key: MODEL_WEIGHT_ID },
    )
  })
})

describe('ModelArtifactsPanel storage', () => {
  it('by deploy profile, shows the node storage once above the groups, never an unreadable location as 0 bytes', async () => {
    const wrapper = mountPanel('by-deploy-profile')
    const snapshot = runningSnapshot(null)
    snapshot.inference_nodes_by_id['node-1'].storage = [
      {
        kind: STORAGE_KIND_MODEL_WEIGHTS,
        storage_id: 'weights',
        capacity_bytes: 1000 * 1024 ** 3,
        used_bytes: 700 * 1024 ** 3,
        available_bytes: 300 * 1024 ** 3,
        writable: true,
        error: null,
      },
      {
        kind: STORAGE_KIND_MODEL_REGISTRY,
        storage_id: 'images',
        capacity_bytes: 0,
        used_bytes: 0,
        available_bytes: 0,
        writable: true,
        error: { ...LICENSE_SERVER_UNAVAILABLE_ERROR, message: 'permission denied' },
      },
    ]
    await pushSnapshot(wrapper, snapshot)

    const storage = wrapper.findAll('[data-testid="model-artifact-storage"]')
    expect(storage).toHaveLength(2)
    expect(storage[0].text()).toContain('Model weights:')
    expect(storage[0].text()).toContain('used')
    expect(storage[0].text()).toContain('available')
    expect(storage[1].text()).toContain('Container images:')
    expect(storage[1].text()).toContain('Storage unavailable')
    expect(storage[1].text()).not.toContain('used')
    // Drawn once for the node, not inside a deploy profile's group.
    expect(wrapper.find('[data-testid="model-artifact-group"] [data-testid="model-artifact-storage"]').exists()).toBe(false)
  })

  it('by deploy profile, draws a storage location the node has not reported as N/A', async () => {
    const wrapper = mountPanel('by-deploy-profile')
    await pushSnapshot(wrapper, runningSnapshot(null))
    const storage = wrapper.findAll('[data-testid="model-artifact-storage"]')
    expect(storage).toHaveLength(2)
    expect(storage.map((line) => line.text())).toEqual(['Model weights:N/A', 'Container images:N/A'])
  })
})

describe('ModelArtifactsPanel deploy profile groups', () => {
  const IMAGE_ID = 'vllm/vllm-openai:v0.27.1'
  const WEIGHT_KEY = `onprem-ai/${MODEL_WEIGHT_ID}`

  /** Two profiles on one node sharing one image, the first deployed, the image
   * in use by that deployment and so not removable. */
  function sharedImageSnapshot(): ModelArtifactInventorySnapshot {
    const deployed = {
      inference_service_id: 'service-1',
      model_catalog_id: MODEL_CATALOG_ID,
      deploy_profile_path: DEPLOY_PROFILE_PATH,
      routing_model_id: 'qwen3-0.6b',
      inference_service_replica_ids: ['replica-1'],
    }
    const bothProfiles = [
      { model_catalog_id: MODEL_CATALOG_ID, deploy_profile_path: DEPLOY_PROFILE_PATH, deploy_profile_display_name: 'Qwen3 0.6B', deploy_profile_display_subtitle: 'NVFP4', in_use: true },
      { model_catalog_id: MODEL_CATALOG_ID, deploy_profile_path: 'other-profile', deploy_profile_display_name: 'Other Model', deploy_profile_display_subtitle: null, in_use: false },
    ]
    const blocked = 'This container image is used by the inference service qwen3-0.6b on this inference node; undeploy it before removing it.'
    return modelArtifactInventorySnapshotFixture(modelArtifactInventoryFixture({
      model_weights_by_id: {
        [WEIGHT_KEY]: modelWeightFixture({
          phase: 'RESOURCE_PHASE_READY',
          size_bytes: 23 * 1024 ** 3,
          display_state: downloadedStateFixture(23 * 1024 ** 3),
        }),
      },
      model_images_by_id: {
        [IMAGE_ID]: modelImageFixture(IMAGE_ID, {
          usage: { deploy_profiles: bothProfiles, inference_services: [deployed], removal_blocked_reason: blocked },
        }),
      },
      deploy_profile_groups: [
        deployProfileGroupFixture({
          model_weight_keys: [WEIGHT_KEY],
          model_image_ids: [IMAGE_ID],
          inference_services: [deployed],
        }),
        deployProfileGroupFixture({
          deploy_profile_path: 'other-profile',
          deploy_profile_display_name: 'Other Model',
          deploy_profile_display_subtitle: null,
          in_model_catalog: false,
          model_image_ids: [IMAGE_ID],
        }),
      ],
    }))
  }

  it('renders one group per deploy profile, in the order the control plane sent', async () => {
    const wrapper = mountPanel('by-deploy-profile')
    await pushSnapshot(wrapper, sharedImageSnapshot())
    const groups = wrapper.findAll('[data-testid="model-artifact-group"]')
    expect(groups.map((group) => group.get('[data-testid="model-artifact-group-name"]').text())).toEqual([
      'Qwen3 0.6B',
      'Other Model',
    ])
    expect(groups[0].get('[data-testid="model-artifact-group-deployed"]').text()).toContain('qwen3-0.6b')
    // Drawn whatever the fact: the second profile is not deployed here.
    expect(groups[1].get('[data-testid="model-artifact-group-deployed"]').text()).toContain('not deployed on this inference node')
    expect(groups[1].get('[data-testid="model-artifact-group-catalog"]').text()).toContain('No longer in model catalog onprem-ai')
    // A group without weights draws the list with its absence marker.
    expect(groups[1].get('[data-testid="model-artifact-list-model-weights"]').text()).toContain('None')
  })

  it('lists a shared image under both profiles, each row carrying its usage behind the info icon', async () => {
    const wrapper = mountPanel('by-deploy-profile')
    await pushSnapshot(wrapper, sharedImageSnapshot())
    const groups = wrapper.findAll('[data-testid="model-artifact-group"]')
    for (const group of groups) {
      const imageList = group.get('[data-testid="model-artifact-list-container-images"]')
      expect(imageList.text()).toContain(IMAGE_ID)
      expect(imageList.get('[data-testid="model-artifact-usage"]').attributes('aria-label')).toBe(
        `Image: ${IMAGE_ID}. Related to: Qwen3 0.6B (NVFP4), Other Model. In use by: qwen3-0.6b.`,
      )
    }
  })

  it('always draws the not-linked group, with an absence marker when it is empty', async () => {
    const wrapper = mountPanel('by-deploy-profile')
    await pushSnapshot(wrapper, sharedImageSnapshot())
    const unlinked = wrapper.get('[data-testid="model-artifact-unlinked"]')
    expect(unlinked.text()).toContain('Not linked to a deploy profile')
    expect(unlinked.text()).toContain('None')
  })

  it('keeps Delete listed but disabled, with the control plane reason, while a deployment uses the artifact', async () => {
    const wrapper = mountPanel('by-deploy-profile')
    await pushSnapshot(wrapper, sharedImageSnapshot())
    const trigger = wrapper.get(`[aria-label="Actions for ${IMAGE_ID}"]`)
    await trigger.trigger('keydown', { key: 'Enter' })
    await flushPromises()
    const deleteItem = document.body.querySelector<HTMLElement>('[data-testid="model-artifact-delete"]')
    expect(deleteItem).not.toBeNull()
    expect(deleteItem!.getAttribute('data-disabled')).not.toBeNull()
    expect(deleteItem!.textContent).toContain('undeploy it before removing it')
  })
})

describe('ModelArtifactsPanel by kind (the default)', () => {
  const IMAGE_ID = 'vllm/vllm-openai:v0.27.1'
  const WEIGHT_KEY = `onprem-ai/${MODEL_WEIGHT_ID}`

  /** One weight and one image shared by two profiles, as the control plane
   * sends them: once in the flat lists, in two groups. */
  function sharedSnapshot(): ModelArtifactInventorySnapshot {
    // Two profiles of one model with the same name, told apart by their
    // subtitles; only the first is deployed.
    const bothProfiles = [
      { model_catalog_id: MODEL_CATALOG_ID, deploy_profile_path: DEPLOY_PROFILE_PATH, deploy_profile_display_name: 'Qwen3.8 27B', deploy_profile_display_subtitle: 'NVFP4 · MTP', in_use: true },
      { model_catalog_id: MODEL_CATALOG_ID, deploy_profile_path: 'other-profile', deploy_profile_display_name: 'Qwen3.8 27B', deploy_profile_display_subtitle: '1M context · MTP', in_use: false },
    ]
    const deployed = {
      inference_service_id: 'service-1',
      model_catalog_id: MODEL_CATALOG_ID,
      deploy_profile_path: DEPLOY_PROFILE_PATH,
      routing_model_id: 'qwen3.8-27b',
      inference_service_replica_ids: ['replica-1'],
    }
    const inventory = modelArtifactInventoryFixture({
      model_weights_by_id: {
        [WEIGHT_KEY]: modelWeightFixture({ phase: 'RESOURCE_PHASE_READY', display_state: downloadedStateFixture(23 * 1024 ** 3) }),
      },
      model_images_by_id: {
        [IMAGE_ID]: modelImageFixture(IMAGE_ID, {
          usage: { deploy_profiles: bothProfiles, inference_services: [deployed], removal_blocked_reason: null },
        }),
      },
      model_weight_keys: [WEIGHT_KEY],
      model_image_ids: [IMAGE_ID],
      deploy_profile_groups: [
        deployProfileGroupFixture({ model_weight_keys: [WEIGHT_KEY], model_image_ids: [IMAGE_ID] }),
        deployProfileGroupFixture({ deploy_profile_path: 'other-profile', deploy_profile_display_name: 'Other Model', model_image_ids: [IMAGE_ID] }),
      ],
    })
    inventory.storage = [
      {
        kind: STORAGE_KIND_MODEL_WEIGHTS,
        storage_id: 'weights',
        // formatSize is decimal (SI): 1 GB = 10^9 bytes.
        capacity_bytes: 824e9,
        used_bytes: 723e9,
        available_bytes: 101e9,
        writable: true,
        error: null,
      },
    ]
    return modelArtifactInventorySnapshotFixture(inventory)
  }

  it('lists weights under "Cached model weights" and images under "Cached container images"', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, sharedSnapshot())
    const weights = wrapper.get('[data-testid="model-artifact-kind-model-weights"]')
    const images = wrapper.get('[data-testid="model-artifact-kind-container-images"]')
    expect(weights.text()).toContain('Cached model weights')
    expect(weights.text()).toContain(MODEL_WEIGHT_TITLE)
    expect(weights.text()).not.toContain(IMAGE_ID)
    expect(images.text()).toContain('Cached container images')
    expect(images.text()).toContain(IMAGE_ID)
    // No deploy profile groups in this grouping.
    expect(wrapper.find('[data-testid="model-artifact-group"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="model-artifact-unlinked"]').exists()).toBe(false)
  })

  it('lists an artifact once, with no usage text on its line, only the info icon', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, sharedSnapshot())
    const images = wrapper.get('[data-testid="model-artifact-kind-container-images"]')
    const rows = images.findAll('[data-testid="model-artifact-row"]')
    expect(rows).toHaveLength(1)
    expect(rows[0].find('[data-testid="model-artifact-usage"]').exists()).toBe(true)
    expect(rows[0].text()).not.toContain('used by')
  })

  it('says in use by the running model and related to both profiles, told apart by subtitle', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, sharedSnapshot())
    const images = wrapper.get('[data-testid="model-artifact-kind-container-images"]')
    const details = images.get('[data-testid="model-artifact-usage-details"]').text()
    // In use by the one deployed service, with the profile it came from.
    expect(details).toContain('In use by')
    expect(details).toContain('qwen3.8-27b (Qwen3.8 27B (NVFP4 · MTP))')
    // Related to both profiles, named once each; which one is in use is the
    // "In use by" line's to say.
    expect(details).toContain('Related to')
    expect(details).toContain('Qwen3.8 27B (NVFP4 · MTP)')
    expect(details).toContain('Qwen3.8 27B (1M context · MTP)')
    expect(details).not.toContain('not in use')
    // The order: where it is, what it is related to, what uses it.
    expect(details.indexOf('Image')).toBeLessThan(details.indexOf('Related to'))
    expect(details.indexOf('Related to')).toBeLessThan(details.indexOf('In use by'))
  })

  it('names a weight\'s directory in its details: its model weights cache key', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, sharedSnapshot())
    const weights = wrapper.get('[data-testid="model-artifact-kind-model-weights"]')
    const location = weights.get('[data-testid="model-artifact-location"]').text()
    expect(location).toBe(MODEL_WEIGHT_ID)
    expect(weights.get('[data-testid="model-artifact-usage-details"]').text()).toContain('Directory')
  })

  it('says so when nothing uses the artifact and no profile is recorded for it', async () => {
    const wrapper = mountPanel()
    const snapshot = sharedSnapshot()
    snapshot.inference_nodes_by_id['node-1'].model_images_by_id[IMAGE_ID].usage = {
      deploy_profiles: [],
      inference_services: [],
      removal_blocked_reason: null,
    }
    await pushSnapshot(wrapper, snapshot)
    const icon = wrapper.get('[data-testid="model-artifact-kind-container-images"] [data-testid="model-artifact-usage"]')
    expect(icon.attributes('aria-label')).toBe(`Image: ${IMAGE_ID}. Related to: none. In use by: none.`)
  })

  it('shows each kind\'s storage on its heading line, and N/A where the node reported none', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, sharedSnapshot())
    const weights = wrapper.get('[data-testid="model-artifact-kind-model-weights"] [data-testid="model-artifact-storage"]')
    expect(weights.text()).toContain('723 GB used')
    expect(weights.text()).toContain('101 GB available')
    const images = wrapper.get('[data-testid="model-artifact-kind-container-images"] [data-testid="model-artifact-storage"]')
    expect(images.text()).toBe('N/A')
  })

  it('puts each kind\'s title above its own framed card, as a deployed model\'s title is', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, sharedSnapshot())
    for (const [kind, title, row] of [
      ['model-weights', 'Cached model weights:', MODEL_WEIGHT_TITLE],
      ['container-images', 'Cached container images:', IMAGE_ID],
    ] as const) {
      const card = wrapper.get(`[data-testid="model-artifact-kind-card-${kind}"]`)
      expect(card.classes()).toEqual(expect.arrayContaining(['rounded', 'border', 'p-4']))
      // The rows are inside the frame; the title and the storage line are not.
      expect(card.text()).toContain(row)
      expect(card.text()).not.toContain(title)
      expect(card.find('[data-testid="model-artifact-storage"]').exists()).toBe(false)
      expect(wrapper.get(`[data-testid="model-artifact-kind-${kind}"]`).text()).toContain(title)
    }
  })

  it('marks a weights row with a folder and an image row with a box', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, sharedSnapshot())
    const weightRow = wrapper.get('[data-testid="model-artifact-kind-model-weights"] [data-testid="model-artifact-row"]')
    const imageRow = wrapper.get('[data-testid="model-artifact-kind-container-images"] [data-testid="model-artifact-row"]')
    expect(weightRow.find('[data-testid="model-artifact-kind-icon-weight"]').exists()).toBe(true)
    expect(weightRow.find('[data-testid="model-artifact-kind-icon-image"]').exists()).toBe(false)
    expect(imageRow.find('[data-testid="model-artifact-kind-icon-image"]').exists()).toBe(true)
    expect(imageRow.find('[data-testid="model-artifact-kind-icon-weight"]').exists()).toBe(false)
  })

  it('always draws both kinds, with "None" where a kind has nothing', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, modelArtifactInventorySnapshotFixture(modelArtifactInventoryFixture()))
    for (const kind of ['model-weights', 'container-images']) {
      expect(wrapper.get(`[data-testid="model-artifact-kind-${kind}"]`).text()).toContain('None')
    }
  })
})

describe('ModelArtifactsPanel row actions', () => {
  /** Open a row's actions menu from the keyboard (jsdom has no PointerEvent,
   * so the pointer path cannot be driven here). */
  async function openActionsMenu(wrapper: ReturnType<typeof mountPanel>): Promise<void> {
    const trigger = wrapper.get(`[aria-label="Actions for ${MODEL_WEIGHT_TITLE}"]`)
    await trigger.trigger('keydown', { key: 'Enter' })
    await flushPromises()
  }

  function menuItem(label: string): HTMLElement {
    const item = Array.from(document.body.querySelectorAll<HTMLElement>('[role="menuitem"]'))
      .find((element) => element.textContent?.trim() === label)
    if (!item) throw new Error(`menu item "${label}" not found`)
    return item
  }

  it('shows no provider or container image chips on the list line', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot(null))

    const row = wrapper.get('[data-testid="model-artifact-row"]')
    expect(row.text()).not.toContain('OnPrem AI')
    expect(row.text()).not.toContain('Container image')
    // The list line shows the title; the organization, the cache key and the
    // provider are one hover away.
    expect(row.text()).toContain(MODEL_WEIGHT_TITLE)
    const title = row.get(`[title^="nsloth / ${MODEL_WEIGHT_TITLE}"]`).attributes('title')
    expect(title).toContain(`Model weights cache key: ${MODEL_WEIGHT_ID}`)
    expect(title).toContain('Download provider: OnPrem AI')
  })

  it('opens the details dialog with the artifact and its transfers as JSON', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, runningSnapshot(null))

    await openActionsMenu(wrapper)
    menuItem('Show details').click()
    await flushPromises()

    const dialog = document.body.querySelector<HTMLElement>('[role="dialog"]')
    expect(dialog).not.toBeNull()
    const text = dialog!.textContent ?? ''
    expect(text).toContain(MODEL_WEIGHT_TITLE)
    // The facts behind the cache key, as labeled lines above the JSON.
    expect(text).toContain('Organization')
    expect(text).toContain('Model weights cache key')
    expect(text).toContain(MODEL_WEIGHT_ID)
    expect(text).toContain('"model_weight"')
    expect(text).toContain('"transfers"')
    expect(text).toContain('"inference_node_id": "node-1"')
  })
})

describe('ModelArtifactsPanel profile changes', () => {
  async function groupCatalogLine(overrides: Parameters<typeof deployProfileGroupFixture>[0]) {
    const wrapper = mountPanel('by-deploy-profile')
    await pushSnapshot(
      wrapper,
      modelArtifactInventorySnapshotFixture(
        modelArtifactInventoryFixture({ deploy_profile_groups: [deployProfileGroupFixture(overrides)] }),
      ),
    )
    return wrapper.get('[data-testid="model-artifact-group-catalog"]')
  }

  it('says when the profile itself changed since its download, from the control plane', async () => {
    const line = await groupCatalogLine({
      current_deploy_profile_digest: 'tree-' + 'b'.repeat(64),
      deploy_profile_changed_since_request: true,
    })
    expect(line.text()).toBe('Profile changed since')
    expect(line.attributes('title')).toContain('bbbbbbbbbbbb')
  })

  it('names only the catalog while the profile is unchanged', async () => {
    const line = await groupCatalogLine({})
    expect(line.text()).toBe(`Model catalog ${MODEL_CATALOG_ID}`)
    expect(line.attributes('title')).toContain('unchanged')
  })
})

describe('ModelArtifactsPanel benchmark files', () => {
  const PAGES_KEY = 'onprem-ai/___probe___-pages'

  function benchmarkSnapshot(): ModelArtifactInventorySnapshot {
    return modelArtifactInventorySnapshotFixture(modelArtifactInventoryFixture({
      benchmark_file_sets_by_id: {
        [PAGES_KEY]: {
          cache_key: '___probe___-pages',
          provider: 'onprem-ai',
          retention_policy: 'RETENTION_POLICY_RETAIN',
          requested_at: '2026-11-14T10:00:00Z',
          phase: 'RESOURCE_PHASE_READY',
          size_bytes: 412 * 1024 ** 2,
          error: null,
          observed_at: '2026-11-14T10:05:00Z',
          transfer_ids: [],
          display_state: downloadedStateFixture(412 * 1024 ** 2),
          usage: { deploy_profiles: [], inference_services: [], removal_blocked_reason: null },
        },
      },
      benchmark_file_set_keys: [PAGES_KEY],
    }))
  }

  it('lists benchmark files under their own heading, never among the model weights', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, benchmarkSnapshot())
    const benchmarks = wrapper.get('[data-testid="model-artifact-kind-benchmark-files"]')
    expect(benchmarks.text()).toContain('Cached benchmark files')
    expect(benchmarks.text()).toContain('___probe___-pages')
    expect(benchmarks.find('[data-testid="model-artifact-kind-icon-benchmark"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="model-artifact-kind-model-weights"]').text()).not.toContain('___probe___-pages')
  })

  it('always draws the benchmark files heading, empty when the node holds none', async () => {
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, modelArtifactInventorySnapshotFixture(modelArtifactInventoryFixture()))
    expect(wrapper.get('[data-testid="model-artifact-kind-benchmark-files"]').text()).toContain('Cached benchmark files')
  })

  it('deletes benchmark files with the cached file set command, like model weights', async () => {
    vi.mocked(axios.post).mockResolvedValue({
      data: { provider: 'onprem-ai', cache_key: '___probe___-pages', expected_freed_bytes: 1, desired_state_revision: 2 },
    })
    const wrapper = mountPanel()
    await pushSnapshot(wrapper, benchmarkSnapshot())
    const benchmarks = wrapper.get('[data-testid="model-artifact-kind-benchmark-files"]')
    await benchmarks.get('[aria-label="Actions for ___probe___-pages"]').trigger('keydown', { key: 'Enter' })
    await flushPromises()
    const deleteItem = document.body.querySelector<HTMLElement>('[data-testid="model-artifact-delete"]')
    expect(deleteItem).not.toBeNull()
    expect(deleteItem!.getAttribute('data-disabled')).toBeNull()
    deleteItem!.click()
    await flushPromises()
    expect(document.body.textContent).toContain('Remove downloaded benchmark files')
    const confirm = [...document.body.querySelectorAll<HTMLButtonElement>('button')].find((button) => button.textContent?.trim() === 'Remove')
    confirm!.click()
    await flushPromises()
    expect(vi.mocked(axios.post)).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/cached-file-sets/remove',
      { inference_node_id: 'node-1', provider: 'onprem-ai', cache_key: '___probe___-pages' },
    )
  })
})
