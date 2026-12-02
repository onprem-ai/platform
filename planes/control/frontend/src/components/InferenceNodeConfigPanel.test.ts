import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { reactive } from 'vue'
import { toast } from 'vue-sonner'
import InferenceNodeConfigPanel from '@/components/InferenceNodeConfigPanel.vue'
import { changeCachedFileSetDirectory } from '@/utils/inferenceNodeApiCommands'
import {
  inferenceNodeInventoryEntryFixture,
  nodeDataDirectoriesFixture,
} from '@/testing/inferenceNodeInventoryFixture'
import type { NodeDataDirectories } from '@/types'
import type { InferenceNodeOverview } from '@/stores/liveStats'

// The permissions the control plane computes for the Administrator role, as far as
// this component asks; an operator without them gets an empty list.
const ADMINISTRATOR_PERMISSIONS: string[] = ['inference-nodes:write']
const auth = reactive({
  permissions: [...ADMINISTRATOR_PERMISSIONS],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
})

vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))
vi.mock('vue-sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock('@/utils/inferenceNodeApiCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/inferenceNodeApiCommands')>()),
  changeCachedFileSetDirectory: vi.fn(),
}))

const RouterLinkStub = {
  props: ['to'],
  template: '<a :data-to="JSON.stringify(to)"><slot /></a>',
}

const CURRENT_CACHED_FILE_SET_DIRECTORY = '/var/lib/onprem-ai/inference-node/cached-file-sets'
const NEW_CACHED_FILE_SET_DIRECTORY = '/mnt/fast/cached-file-sets'

const mountedWrappers: VueWrapper[] = []

function overviewWith(directories: NodeDataDirectories | null): InferenceNodeOverview {
  return inferenceNodeInventoryEntryFixture(undefined, directories).overview
}

function mountPanel(node: InferenceNodeOverview = overviewWith(nodeDataDirectoriesFixture())): VueWrapper {
  const wrapper = mount(InferenceNodeConfigPanel, {
    props: { node },
    attachTo: document.body,
    global: {
      stubs: {
        RouterLink: RouterLinkStub,
        // The app's TooltipProvider lives in App.vue, outside this component.
        Tooltip: { template: '<span><slot /></span>' },
        TooltipTrigger: { template: '<span><slot /></span>' },
        TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
      },
    },
  })
  mountedWrappers.push(wrapper)
  return wrapper
}

/** The dialog content is teleported to the body, outside the wrapper. */
function inBody(selector: string): HTMLElement | null {
  return document.body.querySelector<HTMLElement>(selector)
}

async function openEditDialog(wrapper: VueWrapper): Promise<HTMLInputElement> {
  await wrapper.get('[data-testid="cached-file-set-directory-edit"]').trigger('click')
  await flushPromises()
  return inBody('[data-testid="cached-file-set-directory-input"]') as HTMLInputElement
}

async function typeInto(input: HTMLInputElement, value: string): Promise<void> {
  input.value = value
  input.dispatchEvent(new Event('input'))
  await flushPromises()
}

async function requestChange(wrapper: VueWrapper): Promise<void> {
  await typeInto(await openEditDialog(wrapper), NEW_CACHED_FILE_SET_DIRECTORY)
  inBody('[data-testid="cached-file-set-directory-save"]')!.click()
  await flushPromises()
}

function isDisabled(element: HTMLElement | null): boolean {
  return element!.hasAttribute('disabled')
}

beforeEach(() => {
  auth.permissions = [...ADMINISTRATOR_PERMISSIONS]
  vi.mocked(changeCachedFileSetDirectory).mockReset()
  vi.mocked(toast.success).mockReset()
})

afterEach(() => {
  while (mountedWrappers.length > 0) mountedWrappers.pop()?.unmount()
  document.body.innerHTML = ''
})

describe('InferenceNodeConfigPanel', () => {
  it('shows both directories in one titled card, with the path as muted text and no input', () => {
    const wrapper = mountPanel()
    expect(wrapper.get('[data-testid="data-directory"]').classes()).toContain('text-muted-foreground')
    expect(wrapper.get('[data-testid="cached-file-set-directory"]').classes()).toContain('text-muted-foreground')
    expect(wrapper.find('a[data-to]').exists()).toBe(false)
    const card = wrapper.get('[data-testid="directories-card"]')
    expect(card.text()).toMatch(/^Directories:/)
    expect(card.get('[data-testid="data-directory"]').text()).toBe(
      '/var/lib/onprem-ai/inference-node',
    )
    expect(card.get('[data-testid="cached-file-set-directory"]').text()).toBe(
      CURRENT_CACHED_FILE_SET_DIRECTORY,
    )
    expect(wrapper.findAll('input, select, textarea')).toHaveLength(0)
  })

  it('says so when the inference node has not reported its directories yet, and disables editing with the reason', () => {
    const wrapper = mountPanel(overviewWith(null))
    expect(wrapper.get('[data-testid="data-directory"]').text()).toBe(
      'Not reported yet by this inference node',
    )
    expect(wrapper.get('[data-testid="cached-file-set-directory"]').text()).toBe(
      'Not reported yet by this inference node',
    )
    expect(wrapper.get('[data-testid="cached-file-set-directory-edit"]').attributes('disabled')).toBeDefined()
    expect(
      wrapper.get('[data-testid="cached-file-set-directory-edit-disabled-reason"]').attributes('aria-label'),
    ).toContain('has not reported its directories yet')
  })

  it('names a directory the inference node could not resolve', () => {
    const wrapper = mountPanel(
      overviewWith(nodeDataDirectoriesFixture({ data_directory: '', cached_file_set_directory: '' })),
    )
    expect(wrapper.get('[data-testid="data-directory"]').text()).toBe(
      'Not reported by this inference node',
    )
    expect(wrapper.get('[data-testid="cached-file-set-directory"]').text()).toBe(
      'Not reported by this inference node',
    )
  })

  it('edits through an icon-only pencil button that opens a dialog with the current path', async () => {
    const wrapper = mountPanel()
    const edit = wrapper.get('[data-testid="cached-file-set-directory-edit"]')
    expect(edit.text()).toBe('')
    expect(edit.attributes('aria-label')).toBe('Edit the cached file set directory')
    expect(wrapper.find('[data-testid="cached-file-set-directory-edit-disabled-reason"]').exists()).toBe(false)

    const input = await openEditDialog(wrapper)
    expect(input.value).toBe(CURRENT_CACHED_FILE_SET_DIRECTORY)
    expect(inBody('[data-testid="cached-file-set-directory-cancel"]')!.textContent).toContain('Cancel')
    expect(inBody('[data-testid="cached-file-set-directory-save"]')!.textContent).toContain('Save')
  })

  it('disables Save while the path is unchanged or empty', async () => {
    const wrapper = mountPanel()
    const input = await openEditDialog(wrapper)
    const save = () => inBody('[data-testid="cached-file-set-directory-save"]')
    expect(isDisabled(save())).toBe(true)

    await typeInto(input, '')
    expect(isDisabled(save())).toBe(true)

    await typeInto(input, NEW_CACHED_FILE_SET_DIRECTORY)
    expect(isDisabled(save())).toBe(false)
  })

  it('cancels without sending anything and keeps the shown directory', async () => {
    const wrapper = mountPanel()
    await typeInto(await openEditDialog(wrapper), NEW_CACHED_FILE_SET_DIRECTORY)
    inBody('[data-testid="cached-file-set-directory-cancel"]')!.click()
    await flushPromises()

    expect(inBody('[data-testid="cached-file-set-directory-input"]')).toBeNull()
    expect(changeCachedFileSetDirectory).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="cached-file-set-directory"]').text()).toBe(
      CURRENT_CACHED_FILE_SET_DIRECTORY,
    )
    // Reopening starts again from the current path.
    expect((await openEditDialog(wrapper)).value).toBe(CURRENT_CACHED_FILE_SET_DIRECTORY)
  })

  it('keeps the edit button for an operator who is not an administrator, disabled with the reason', () => {
    auth.permissions = []
    const wrapper = mountPanel()
    expect(wrapper.get('[data-testid="cached-file-set-directory-edit"]').attributes('disabled')).toBeDefined()
    expect(
      wrapper.get('[data-testid="cached-file-set-directory-edit-disabled-reason"]').attributes('aria-label'),
    ).toBe(
      'Changing the cached file set directory needs the permission inference-nodes:write (the Administrator role).',
    )
    expect(wrapper.get('[data-testid="cached-file-set-directory"]').text()).toBe(
      CURRENT_CACHED_FILE_SET_DIRECTORY,
    )
  })

  it('explains the conditions in the dialog, and sends the node and the typed path on Save', async () => {
    vi.mocked(changeCachedFileSetDirectory).mockResolvedValue({
      cached_file_set_directory: NEW_CACHED_FILE_SET_DIRECTORY,
      previous_directory_removal_error: null,
    })
    const wrapper = mountPanel()
    await typeInto(await openEditDialog(wrapper), NEW_CACHED_FILE_SET_DIRECTORY)

    const conditions = inBody('[data-testid="cached-file-set-directory-confirm-conditions"]')!.textContent
    expect(conditions).toContain('must hold no model weights and have no downloads running')
    expect(conditions).toContain('Remove its models under the Work tab first')
    expect(conditions).toContain('created if it does not exist')
    expect(conditions).toContain('must be empty')
    expect(conditions).toContain('The previous directory is deleted')
    expect(changeCachedFileSetDirectory).not.toHaveBeenCalled()

    inBody('[data-testid="cached-file-set-directory-save"]')!.click()
    await flushPromises()
    expect(changeCachedFileSetDirectory).toHaveBeenCalledWith('node-1', NEW_CACHED_FILE_SET_DIRECTORY)
  })

  it('shows the directory the control plane answered with after a change', async () => {
    vi.mocked(changeCachedFileSetDirectory).mockResolvedValue({
      cached_file_set_directory: NEW_CACHED_FILE_SET_DIRECTORY,
      previous_directory_removal_error: null,
    })
    const wrapper = mountPanel()
    await requestChange(wrapper)

    expect(wrapper.get('[data-testid="cached-file-set-directory"]').text()).toBe(
      NEW_CACHED_FILE_SET_DIRECTORY,
    )
    expect(toast.success).toHaveBeenCalled()
    expect(wrapper.find('[data-testid="cached-file-set-directory-removal-warning"]').exists()).toBe(false)
    expect(inBody('[data-testid="cached-file-set-directory-error"]')).toBeNull()
    expect(inBody('[data-testid="cached-file-set-directory-input"]')).toBeNull()
  })

  it('keeps a warning when the previous directory could not be deleted', async () => {
    const removalError = 'Could not delete /var/lib/old/cached-file-sets: permission denied'
    vi.mocked(changeCachedFileSetDirectory).mockResolvedValue({
      cached_file_set_directory: NEW_CACHED_FILE_SET_DIRECTORY,
      previous_directory_removal_error: removalError,
    })
    const wrapper = mountPanel()
    await requestChange(wrapper)

    expect(wrapper.get('[data-testid="cached-file-set-directory-removal-warning"]').text()).toContain(
      removalError,
    )
  })

  it('keeps the dialog open with the complete reason the control plane gives for a refusal', async () => {
    const detail =
      'The inference node still holds model weights. Remove its models under the Work tab, then change the directory again.'
    vi.mocked(changeCachedFileSetDirectory).mockRejectedValue({
      response: { status: 409, data: { detail } },
      message: 'Request failed with status code 409',
    })
    const wrapper = mountPanel()
    await requestChange(wrapper)

    expect(inBody('[data-testid="cached-file-set-directory-error"]')!.textContent).toBe(detail)
    expect(inBody('[data-testid="cached-file-set-directory-input"]')).not.toBeNull()
    expect(wrapper.get('[data-testid="cached-file-set-directory"]').text()).toBe(
      CURRENT_CACHED_FILE_SET_DIRECTORY,
    )
    expect(toast.success).not.toHaveBeenCalled()
  })
})
