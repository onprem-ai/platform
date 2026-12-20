import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import DeployProfileEditDialog from '@/components/DeployProfileEditDialog.vue'
import { proposeGpuMemoryEdit, type ProposeGpuMemoryEditResult } from '@/utils/inferenceServiceCommands'

const GIB = 1024 ** 3
const auth = { can: vi.fn((_permission: string) => false) }

vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))
vi.mock('@/utils/inferenceServiceCommands', () => ({ proposeGpuMemoryEdit: vi.fn() }))
vi.mock('@/utils/deployProfileFileCommands', () => ({
  listDeployProfileFiles: vi.fn(async () => ({
    files: [
      { name: 'ai-deploy.yaml', path: 'ai-deploy.yaml', kind: 'file', size_bytes: 10, language: 'yaml', viewable: true, children: [] },
      { name: 'compose.yaml', path: 'compose.yaml', kind: 'file', size_bytes: 10, language: 'yaml', viewable: true, children: [] },
    ],
    default_open_path: 'compose.yaml',
  })),
  readDeployProfileFile: vi.fn(async (_profile: unknown, path: string) => ({
    path,
    language: 'yaml',
    content: `___probe___: ${path}\n`,
  })),
}))
// The editor is CodeMirror; a textarea stands in for it.
vi.mock('@/components/CodeEditor.vue', () => ({
  default: {
    props: ['modelValue', 'readonly', 'language'],
    emits: ['update:modelValue'],
    template: '<textarea data-testid="code-editor" :value="modelValue" :readonly="readonly" @input="$emit(\'update:modelValue\', $event.target.value)" />',
  },
}))

function answer(overrides: Partial<ProposeGpuMemoryEditResult> = {}): ProposeGpuMemoryEditResult {
  return {
    deploy_profile_file_replacements: [],
    memory_bytes_per_device: 48 * GIB,
    engine_memory_booking_bytes_per_device: 44 * GIB,
    deploy_profile_memory_bytes_per_device: 48 * GIB,
    gpu_product_memory_bytes: 96 * GIB,
    warnings: [],
    ...overrides,
  }
}

const byTestId = <T extends HTMLElement = HTMLElement>(testId: string): T | null =>
  document.body.querySelector<T>(`[data-testid="${testId}"]`)

function mountDialog() {
  return mount(DeployProfileEditDialog, {
    attachTo: document.body,
    props: {
      open: true,
      modelCatalogId: 'onprem-ai',
      deployProfilePath: 'rtx6k/___probe___',
      replacements: [],
      memoryBytesPerDevice: 48 * GIB,
    },
  })
}

async function openFilesTab(): Promise<void> {
  const trigger = byTestId('deploy-profile-edit-tab-files')!
  trigger.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
  trigger.click()
  await flushPromises()
}

beforeEach(() => {
  auth.can.mockReset().mockReturnValue(false)
  vi.mocked(proposeGpuMemoryEdit).mockReset().mockResolvedValue(answer())
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('the deploy profile edit dialog', () => {
  it('shows the control plane\'s amounts and opens on the profile\'s own, with no edit', async () => {
    const wrapper = mountDialog()
    await flushPromises()
    expect(byTestId('deploy-profile-edit-amount')!.textContent).toContain('48')
    expect(byTestId('deploy-profile-edit-engine-amount')!.textContent).toContain('44')
    expect(byTestId('deploy-profile-edit-warnings')!.textContent).toContain('No warnings.')
    expect(byTestId<HTMLButtonElement>('deploy-profile-edit-reset')!.disabled).toBe(true)
    byTestId<HTMLButtonElement>('deploy-profile-edit-apply')!.click()
    expect(wrapper.emitted('apply')).toEqual([[[]]])
    wrapper.unmount()
  })

  it('disables the slider with the reason when the GPU product\'s memory is not known', async () => {
    vi.mocked(proposeGpuMemoryEdit).mockResolvedValue(answer({ gpu_product_memory_bytes: null }))
    const wrapper = mountDialog()
    await flushPromises()
    expect(byTestId('deploy-profile-edit-slider-unavailable')).not.toBeNull()
    expect(byTestId('deploy-profile-edit-slider')!.hasAttribute('data-disabled')).toBe(true)
    wrapper.unmount()
  })

  it('keeps the files read-only, saying why, for an account that may not change catalogs', async () => {
    const wrapper = mountDialog()
    await flushPromises()
    await openFilesTab()
    expect(byTestId('deploy-profile-edit-files-read-only')).not.toBeNull()
    expect(byTestId<HTMLTextAreaElement>('code-editor')!.readOnly).toBe(true)
    wrapper.unmount()
  })

  it('turns an author\'s change of a file into a replacement, and back when it matches again', async () => {
    auth.can.mockReturnValue(true)
    const wrapper = mountDialog()
    await flushPromises()
    await openFilesTab()
    expect(byTestId('deploy-profile-edit-files-read-only')).toBeNull()
    const editor = byTestId<HTMLTextAreaElement>('code-editor')!
    expect(editor.value).toBe('___probe___: compose.yaml\n')

    editor.value = '___probe___: edited\n'
    editor.dispatchEvent(new Event('input'))
    await flushPromises()
    expect(byTestId<HTMLSelectElement>('deploy-profile-edit-file')!.textContent).toContain('compose.yaml (changed)')

    editor.value = '___probe___: compose.yaml\n'
    editor.dispatchEvent(new Event('input'))
    await flushPromises()
    byTestId<HTMLButtonElement>('deploy-profile-edit-apply')!.click()
    expect(wrapper.emitted('apply')).toEqual([[[]]])
    wrapper.unmount()
  })

  it('reads the files and plans the memory edit at the revision the deploy names', async () => {
    const REVISION = '5418bca'.padEnd(40, '0')
    vi.mocked(proposeGpuMemoryEdit).mockResolvedValue(answer())
    const wrapper = mount(DeployProfileEditDialog, {
      attachTo: document.body,
      props: {
        open: true,
        modelCatalogId: 'onprem-ai',
        deployProfilePath: 'rtx6k/___probe___',
        modelCatalogRevisionId: REVISION,
        replacements: [],
        memoryBytesPerDevice: 48 * GIB,
      },
    })
    await flushPromises()
    await openFilesTab()

    const { listDeployProfileFiles, readDeployProfileFile } = await import('@/utils/deployProfileFileCommands')
    expect(vi.mocked(proposeGpuMemoryEdit).mock.calls.at(-1)![0]).toMatchObject({ model_catalog_revision_id: REVISION })
    expect(vi.mocked(listDeployProfileFiles).mock.calls.at(-1)![0]).toMatchObject({ modelCatalogRevisionId: REVISION })
    expect(vi.mocked(readDeployProfileFile).mock.calls.at(-1)![0]).toMatchObject({ modelCatalogRevisionId: REVISION })
    wrapper.unmount()
  })
})
