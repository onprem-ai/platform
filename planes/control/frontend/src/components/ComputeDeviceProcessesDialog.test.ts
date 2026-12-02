/**
 * What the GPU process panel shows, and what it refuses to let an operator click.
 *
 * The recurring theme is that the inference node's sentences must survive to the screen: the
 * evidence behind a classification, the reason a stop is blocked, and the explanation for a
 * failed call. A UI that renders those as badges alone turns a checkable verdict into an
 * assertion, and an operator who cannot check it has no way to disagree.
 *
 * Assertions go through `document.body` because the dialog teleports out of the mount point.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import ComputeDeviceProcessesDialog from '@/components/ComputeDeviceProcessesDialog.vue'

// The permissions the control plane computes for the Administrator role, as far as
// this component asks; an operator without them gets an empty list.
const ADMINISTRATOR_PERMISSIONS: string[] = ['inference-nodes:write']
const auth = {
  permissions: [...ADMINISTRATOR_PERMISSIONS],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
}

vi.mock('axios', () => ({
  default: {
    post: vi.fn(),
    isAxiosError: (error: unknown) => Boolean((error as { isAxiosError?: boolean })?.isAxiosError),
  },
}))
vi.mock('vue-sonner', () => ({
  toast: { loading: vi.fn(() => 'toast-1'), success: vi.fn(), error: vi.fn(), dismiss: vi.fn() },
}))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

const post = vi.mocked(axios.post)

const occupant = {
  compute_device_id: 'GPU-1729481e-2dcd-cffc-5447-0d8eb3055c29',
  attribution: 'compute',
  process_id: 2223120,
  used_device_memory_bytes: 91_142 * 1024 * 1024,
  reported_process_name: 'VLLM::EngineCore',
  effective_uid: 0,
  effective_user_name: 'root',
  parent_process_id: 2223100,
  command_line: 'VLLM::EngineCore',
  container_id: '600f20aee466',
  container_name: 'cool_williams',
  container_state: 'running',
  inference_service_replica_id: null,
  started_at: '2026-09-07T20:52:46Z',
  ownership: 'other_node',
  ownership_evidence:
    'container label ai.onprem.inference-node-id names inference node 31f1e4a8, not this one (395e6528)',
  termination_blocker: 'this inference node does not manage that container; stopping it stops another node’s work',
  force_overridable: true,
}

function inspection(overrides: Record<string, unknown> = {}) {
  return {
    observed_at: '2026-09-09T04:00:00Z',
    processes: [occupant],
    source_notes: ['nvidia-smi reports compute contexts only; MPS and graphics clients were not sampled'],
    evidence_sources: ['state database /var/lib/onprem-ai/inference-node.sqlite (0 tracked container record(s))'],
    ...overrides,
  }
}

function terminationResult(overrides: Record<string, unknown> = {}) {
  return {
    process_id: 2223120,
    outcome: 'refused',
    mechanism: 'none',
    signals_sent: [],
    message: 'refusing to signal a process this node cannot see clearly enough to name',
    waited_seconds: null,
    note: null,
    device_after: inspection({ processes: [] }),
    ...overrides,
  }
}

let wrapper: VueWrapper | null = null

function mountDialog() {
  wrapper = mount(ComputeDeviceProcessesDialog, {
    props: { open: true, nodeName: 'tpmb', inferenceNodeId: '395e6528-3469-4f5c-b5c0-88145b71bac4' },
    attachTo: document.body,
  })
}

const settle = async () => {
  for (let attempt = 0; attempt < 3; attempt += 1) {
    await new Promise((resolve) => setTimeout(resolve, 0))
  }
}

function text(): string {
  return document.body.textContent ?? ''
}

function button(label: string): HTMLButtonElement {
  const found = [...document.body.querySelectorAll('button')].find(
    (element) => (element.textContent ?? '').trim() === label,
  )
  if (!found) throw new Error(`no button labelled ${label}; screen says: ${text().slice(0, 400)}`)
  return found as HTMLButtonElement
}

function hasButton(label: string): boolean {
  return [...document.body.querySelectorAll('button')].some(
    (element) => (element.textContent ?? '').trim() === label,
  )
}

function setReason(value: string): void {
  const input = document.body.querySelector<HTMLInputElement>('#stop-reason')
  if (!input) throw new Error('the stop confirmation offered no reason field')
  input.value = value
  input.dispatchEvent(new Event('input', { bubbles: true }))
}

beforeEach(() => {
  post.mockReset()
  auth.permissions = [...ADMINISTRATOR_PERMISSIONS]
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

describe('reading the GPU occupants', () => {
  it('shows the evidence and the boundaries, not just a verdict', async () => {
    post.mockResolvedValue({ data: inspection() })
    mountDialog()
    await settle()

    expect(text()).toContain('2223120')
    expect(text()).toContain('89.0 GiB')
    expect(text()).toContain("Another node's")
    expect(text()).toContain('root (uid 0)')
    expect(text()).toContain('cool_williams')
    // A list that does not say what it left out is a wrong answer, and an operator who
    // assumes completeness will act on it.
    expect(text()).toContain('MPS and graphics clients were not sampled')

    button('why?').click()
    await settle()
    expect(text()).toContain('ai.onprem.inference-node-id names inference node 31f1e4a8')
    expect(text()).toContain('does not manage that container')
  })

  it('says when nothing reports using a GPU, instead of showing an empty frame', async () => {
    post.mockResolvedValue({ data: inspection({ processes: [] }) })
    mountDialog()
    await settle()

    expect(text()).toContain('No process reports using a GPU on this inference node')
    expect(document.body.querySelector('table')).toBeNull()
  })

  it('keeps the explanation and the error report id when the read fails', async () => {
    post.mockRejectedValue(
      Object.assign(new Error('Request failed with status code 500'), {
        isAxiosError: true,
        response: {
          status: 500,
          data: {
            detail: 'NVML init failed (OSError): /dev/nvidiactl not found',
            error_report_id: '01a0849c-a502-74d5-8ea1-fadd6f98a174',
          },
        },
      }),
    )
    mountDialog()
    await settle()

    expect(text()).toContain('/dev/nvidiactl not found')
    expect(text()).toContain('01a0849c-a502-74d5-8ea1-fadd6f98a174')
  })

  it('offers no stop control to an operator who may not stop anything', async () => {
    auth.permissions = []
    post.mockResolvedValue({ data: inspection() })
    mountDialog()
    await settle()

    expect(hasButton('Stop')).toBe(false)
    // Reading stays open to everyone: the refusal to stop is the inference node's to make,
    // not this screen's.
    expect(text()).toContain('2223120')
  })
})

describe('stopping an occupant', () => {
  it('will not arm a stop without a reason', async () => {
    post.mockResolvedValue({ data: inspection() })
    mountDialog()
    await settle()

    button('Stop').click()
    await settle()
    expect(button('Stop it').disabled).toBe(true)

    setReason('orphan from the pre-rebuild node identity')
    await settle()
    expect(button('Stop it').disabled).toBe(false)
  })

  it('shows the refusal in the node’s own words and re-reads the whole device list', async () => {
    post.mockResolvedValue({ data: inspection() })
    mountDialog()
    await settle()
    expect(post).toHaveBeenCalledTimes(1)

    post.mockResolvedValueOnce({ data: terminationResult() })
    button('Stop').click()
    await settle()
    setReason('leftover from the pre-rebuild node identity')
    await settle()
    button('Stop it').click()
    await settle()

    expect(text()).toContain('this node cannot see clearly enough to name')
    expect(text()).toContain('nothing was attempted')
    // `device_after` covers only the GPU the stop acted on; showing it would quietly narrow
    // the view, so the panel asks again for every device.
    expect(post).toHaveBeenCalledTimes(3)
    expect(post.mock.calls[2]?.[1]).toMatchObject({ compute_device_id: null })
  })

  it('offers no override where the node says the refusal is structural', async () => {
    post.mockResolvedValue({
      data: inspection({
        processes: [
          {
            ...occupant,
            ownership: 'not_visible',
            termination_blocker: 'PID 4124 is not visible in /proc; it may have been recycled',
            force_overridable: false,
          },
        ],
      }),
    })
    mountDialog()
    await settle()

    button('Stop').click()
    await settle()

    expect(document.body.querySelector('input[type="checkbox"]')).toBeNull()
    expect(text()).toContain('structurally unsafe')
  })
})

describe('the tree view beside the flat list', () => {
  const GIB = 1024 * 1024 * 1024

  function apertusTree() {
    // The 2026-09-23 incident's shape, with the child listed before its parent: the row
    // order the node reports must not decide the tree the operator reads.
    const engineCore = {
      ...occupant,
      process_id: 2223120,
      parent_process_id: 2223100,
      used_device_memory_bytes: 79 * GIB,
      reported_process_name: 'VLLM::EngineCore',
      command_line: 'VLLM::EngineCore',
      container_id: 'a92300fcc120',
      container_name: 'k3s-apertus',
    }
    const apiServer = {
      ...occupant,
      process_id: 2223100,
      parent_process_id: 11149, // the k3s data process holds no GPU memory: a root
      used_device_memory_bytes: 2 * GIB,
      reported_process_name: 'python3',
      command_line:
        'python3 -m vllm.entrypoints.openai.api_server --model /model --served-model-name apertus-v1.5-70b',
      container_id: 'a92300fcc120',
      container_name: 'k3s-apertus',
    }
    return inspection({ processes: [engineCore, apiServer] })
  }

  it('shows the flat list by default and keeps each view one click away', async () => {
    post.mockResolvedValue({ data: apertusTree() })
    mountDialog()
    await settle()

    expect(document.body.querySelector('table')).not.toBeNull()
    expect(document.body.querySelector('[data-testid="process-tree"]')).toBeNull()

    button('Tree').click()
    await settle()
    expect(document.body.querySelector('[data-testid="process-tree"]')).not.toBeNull()
    expect(document.body.querySelector('table')).toBeNull()

    button('List').click()
    await settle()
    expect(document.body.querySelector('table')).not.toBeNull()
    expect(document.body.querySelector('[data-testid="process-tree"]')).toBeNull()
  })

  it('renders the forest: the summed memory at the root, each row with its own', async () => {
    post.mockResolvedValue({ data: apertusTree() })
    mountDialog()
    await settle()
    button('Tree').click()
    await settle()

    const tree = document.body.querySelector('[data-testid="process-tree"]')
    const treeText = tree?.textContent ?? ''
    // The tree the operator needs to see: whose it is, which container, the root command,
    // and the two rows nested under it -- the parent first, whatever order they arrived in.
    expect(treeText).toContain("Another node's")
    expect(treeText).toContain('k3s-apertus')
    expect(treeText).toContain('apertus-v1.5-70b')
    expect(treeText).toContain('root (uid 0)')
    expect(treeText).toContain('81.0 GiB') // 2 GiB + 79 GiB, summed at the root
    expect(treeText).toContain('VLLM::EngineCore')
    expect(treeText).toContain('2.0 GiB')
    expect(treeText).toContain('79.0 GiB')
    expect(treeText.indexOf('2223100')).toBeLessThan(treeText.indexOf('2223120'))
  })

  it('says when a tree’s memory is not fully reported, instead of shrinking it', async () => {
    post.mockResolvedValue({
      data: inspection({
        processes: [{ ...occupant, used_device_memory_bytes: null, parent_process_id: 999 }],
      }),
    })
    mountDialog()
    await settle()
    button('Tree').click()
    await settle()

    const tree = document.body.querySelector('[data-testid="process-tree"]')
    expect(tree?.textContent).toContain('some rows not reported')
    expect(tree?.textContent).toContain('not reported')
  })
})
