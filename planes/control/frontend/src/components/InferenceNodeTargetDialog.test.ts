import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { reactive } from 'vue'
import axios from 'axios'
import InferenceNodeTargetDialog from '@/components/InferenceNodeTargetDialog.vue'
import { inferenceNodeInventoryEntryFixture } from '@/testing/inferenceNodeInventoryFixture'
import {
  failedWeightWithErrorFixture,
  modelArtifactInventorySnapshotFixture,
} from '@/testing/modelArtifactInventoryFixture'

const liveStats = reactive({
  inferenceNodeInventory: null as unknown,
  modelArtifactInventory: null as unknown,
})

vi.mock('@/stores/liveStats', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/stores/liveStats')>()),
  useLiveStream: () => liveStats,
}))
vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))
vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock('vue-sonner', () => ({
  toast: {
    loading: vi.fn(() => 'toast-1'),
    success: vi.fn(),
    warning: vi.fn(),
    error: vi.fn(),
    dismiss: vi.fn(),
  },
}))

const config = {
  deploy_profile_path: 'apertus-8b-instruct',
  model_catalog_id: 'onprem-ai',
  display: { name: 'Apertus 8B Instruct', subtitle: null },
}

/** What the dialog reads when it opens: the profile's record, its weights and images. */
const RECORD = {
  ...config,
  sources: [{
    provider: 'onprem-ai',
    model_weights_cache_key: 'swiss-ai--apertus-8b-instruct',
    display: { org: 'swiss-ai', title: 'apertus-8b-instruct', details: [] },
  }],
  images: [{ model_image_id: 'vllm/vllm-openai:v0.19.1-cu130' }],
}

function mountDialog(configOverrides: Record<string, unknown> = {}) {
  return mount(InferenceNodeTargetDialog, {
    props: { open: true, config: { ...config, ...configOverrides } },
    attachTo: document.body,
    global: { stubs: { RouterLink: true } },
  })
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function nodeInventory(entry = inferenceNodeInventoryEntryFixture()) {
  return { generated_at: '2026-09-06T09:05:01Z', inference_nodes_by_id: { 'node-1': entry } }
}

beforeEach(() => {
  liveStats.inferenceNodeInventory = nodeInventory()
  liveStats.modelArtifactInventory = null
  vi.mocked(axios.post).mockReset().mockResolvedValue({ data: {} })
  vi.mocked(axios.get).mockReset().mockResolvedValue({ data: RECORD })
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('InferenceNodeTargetDialog', () => {
  it('starts the download on the inference node the operator clicked', async () => {
    const wrapper = mountDialog()
    await settle()
    expect(document.body.textContent).toContain('Download Apertus 8B Instruct')
    document.body.querySelector<HTMLElement>('[data-testid="inference-node-row-node-1"]')!.click()
    await settle()
    expect(axios.post).toHaveBeenCalledWith(
      '/api/v1/inference-nodes/model-artifacts/request-download',
      {
        inference_node_id: 'node-1',
        model_catalog_id: 'onprem-ai',
        deploy_profile_path: 'apertus-8b-instruct',
      },
    )
    expect(wrapper.emitted('started')?.[0]).toEqual([
      { inferenceNodeId: 'node-1', inferenceNodeDisplayName: 'gpu-host-01' },
    ])
    wrapper.unmount()
  })

  it('shows the subtitle under the name, so profiles of one model stay apart', async () => {
    const wrapper = mountDialog({ display: { name: 'Apertus 8B Instruct', subtitle: 'FP8' } })
    await settle()
    expect(
      document.body.querySelector('[data-testid="target-dialog-subtitle"]')?.textContent,
    ).toBe('FP8')
    wrapper.unmount()
  })

  it('shows no subtitle line when the profile has none', async () => {
    const wrapper = mountDialog()
    await settle()
    expect(document.body.querySelector('[data-testid="target-dialog-subtitle"]')).toBeNull()
    wrapper.unmount()
  })

  it('shows no GPU picker at all', async () => {
    const wrapper = mountDialog()
    await settle()
    expect(document.body.querySelector('input[type="checkbox"]')).toBeNull()
    wrapper.unmount()
  })
})

describe('InferenceNodeTargetDialog, a disabled row says why', () => {
  /** Every reason the row prints under its node name, in display order. */
  function printedReasons(inferenceNodeId: string): string[] {
    return Array.from(
      document.body.querySelectorAll<HTMLElement>(
        `[data-testid="inference-node-row-${inferenceNodeId}"] `
        + '[data-testid="inference-node-row-reason"]',
      ),
    ).map((line) => line.textContent?.trim() ?? '')
  }

  /** The fixture node with its overview fields (connection status, administrative
   * state) replaced, the way a snapshot from a node that dropped off would look.
   */
  function nodeWith(overviewOverrides: Record<string, unknown>) {
    const entry = inferenceNodeInventoryEntryFixture()
    return { ...entry, overview: { ...entry.overview, ...overviewOverrides } }
  }

  it('prints every reason on the row, not only in its tooltip', async () => {
    liveStats.inferenceNodeInventory = nodeInventory(
      nodeWith({ connection_status: 'disconnected', administrative_state: 'removed' }),
    )
    const wrapper = mountDialog()
    await settle()
    const row = document.body.querySelector<HTMLButtonElement>(
      '[data-testid="inference-node-row-node-1"]',
    )!

    // Both conditions hold, so both are listed: an operator told only one would fix it
    // and find the row grey for a second, unannounced reason.
    expect(row.disabled).toBe(true)
    expect(printedReasons('node-1')).toHaveLength(2)
    expect(printedReasons('node-1')[0]).toContain('has been removed')
    expect(printedReasons('node-1')[1]).toContain('it must be connected to the control plane')
    expect(row.title).toContain('\n')
    // The row's aria-label replaces its visible text, so the reasons have to be
    // reachable another way or a screen reader announces an unexplained refusal.
    const describedBy = row.getAttribute('aria-describedby')!
    expect(describedBy).toBe('inference-node-row-node-1-disabled-reasons')
    expect(document.getElementById(describedBy)!.textContent).toContain('has been removed')
    wrapper.unmount()
  })

  it('prints no reason for the node that can take the download', async () => {
    const wrapper = mountDialog()
    await settle()
    const row = document.body.querySelector<HTMLButtonElement>(
      '[data-testid="inference-node-row-node-1"]',
    )!

    expect(row.disabled).toBe(false)
    expect(printedReasons('node-1')).toEqual([])
    expect(row.title).toBe('Download Apertus 8B Instruct on gpu-host-01')
    wrapper.unmount()
  })

  it('says on the row that the download failed there when downloading', async () => {
    // The control plane's verdict for this dialog's deploy profile names the node.
    liveStats.modelArtifactInventory = {
      ...modelArtifactInventorySnapshotFixture(failedWeightWithErrorFixture(undefined, config.deploy_profile_path)),
      deploy_profile_download_statuses: [{
        model_catalog_id: 'onprem-ai',
        deploy_profile_path: config.deploy_profile_path,
        downloading_on: [],
        paused_on: [],
        downloaded_on: [],
        failed_on: [{ inference_node_id: 'node-1', display_name: 'gpu-host-01', message: 'disk full' }],
      }],
    }
    const wrapper = mountDialog()
    await settle()
    const row = document.body.querySelector<HTMLButtonElement>(
      '[data-testid="inference-node-row-node-1"]',
    )!

    expect(row.disabled).toBe(true)
    expect(printedReasons('node-1')).toHaveLength(1)
    expect(printedReasons('node-1')[0]).toContain('failed on gpu-host-01')
    expect(printedReasons('node-1')[0]).toContain('Downloads page')
    wrapper.unmount()
  })

  it("reads the profile's weights and images when it opens, with a spinner until they answered", async () => {
    let answer: (value: unknown) => void = () => {}
    vi.mocked(axios.get).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const wrapper = mountDialog()
    await settle()

    expect(axios.get).toHaveBeenCalledWith('/api/v1/model-catalog/deploy-profiles/get', {
      params: { model_catalog_id: 'onprem-ai', deploy_profile_path: 'apertus-8b-instruct' },
    })
    expect(document.body.querySelector('[data-testid="target-dialog-downloads-loading"]')).not.toBeNull()
    expect(document.body.querySelector('[data-testid="target-dialog-downloads"]')).toBeNull()

    answer({ data: RECORD })
    await settle()
    const downloads = document.body.querySelector('[data-testid="target-dialog-downloads"]')?.textContent ?? ''
    expect(downloads).toContain('apertus-8b-instruct')
    expect(downloads).toContain('vllm/vllm-openai:v0.19.1-cu130')
    expect(document.body.querySelector('[data-testid="target-dialog-downloads-loading"]')).toBeNull()
    wrapper.unmount()
  })

  it("shows the control plane's reason when the profile could not be read", async () => {
    vi.mocked(axios.get).mockRejectedValue({
      isAxiosError: true,
      response: { status: 404, data: { detail: "Model catalog 'onprem-ai' holds no deploy profile 'apertus-8b-instruct'" } },
    })
    const wrapper = mountDialog()
    await settle()

    expect(document.body.querySelector('[data-testid="target-dialog-downloads-error"]')?.textContent)
      .toContain('holds no deploy profile')
    wrapper.unmount()
  })
})
