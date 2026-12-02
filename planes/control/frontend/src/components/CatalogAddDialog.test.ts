import { afterEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, flushPromises, mount } from '@vue/test-utils'
import axios from 'axios'

import CatalogAddDialog from './CatalogAddDialog.vue'
import { suggestedCatalogName } from '@/utils/modelCatalogSources'

vi.mock('axios', () => ({ default: { post: vi.fn(), isAxiosError: (error: unknown) => (error as { isAxiosError?: boolean })?.isAxiosError === true } }))

function element(testId: string): HTMLElement {
  const found = document.body.querySelector<HTMLElement>(`[data-testid="${testId}"]`)
  if (found === null) throw new Error(`no element with data-testid="${testId}"`)
  return found
}

async function type(testId: string, value: string): Promise<void> {
  await new DOMWrapper(element(testId)).setValue(value)
}

afterEach(() => {
  document.body.innerHTML = ''
  vi.mocked(axios.post).mockReset()
})

describe('suggestedCatalogName', () => {
  it('takes the repository name and the subdirectory, in the name form', () => {
    expect(suggestedCatalogName('https://github.com/onprem-ai/deployment-catalog.git', 'profiles')).toBe(
      'deployment-catalog-profiles',
    )
    expect(suggestedCatalogName('https://10.0.4.12/Acme/My_Models/', '')).toBe('my-models')
  })
})

describe('CatalogAddDialog', () => {
  it('checks the source without adding it, then adds it with the suggested name', async () => {
    vi.mocked(axios.post).mockImplementation(async (_path: string, body: unknown) =>
      (body as { dry_run?: boolean }).dry_run
        ? {
            data: {
              dry_run: {
                revision: '328559de60f4279024dbf51211c0a63ca23fad2f',
                deploy_profile_count: 62,
                invalid_deploy_profiles: [{ deploy_profile_path: 'broken', reason: '___probe___ cannot be read' }],
              },
            },
          }
        : { data: { model_catalog: {} } },
    )
    const wrapper = mount(CatalogAddDialog, { props: { open: false }, attachTo: document.body })
    await wrapper.setProps({ open: true })
    await flushPromises()
    await type('add-catalog-repository', 'https://github.com/onprem-ai/deployment-catalog.git')
    await type('add-catalog-git-subdirectory', 'profiles')
    expect((element('add-catalog-name') as HTMLInputElement).value).toBe('deployment-catalog-profiles')

    element('add-catalog-check-source').click()
    await flushPromises()
    expect(vi.mocked(axios.post).mock.calls[0][1]).toMatchObject({ dry_run: true, git_subdirectory: 'profiles' })
    expect(element('add-catalog-check').textContent).toContain('328559d')
    expect(element('add-catalog-check').textContent).toContain('62 deploy profiles')
    expect(element('add-catalog-invalid').textContent).toContain('___probe___ cannot be read')

    await new DOMWrapper(element('add-catalog-submit').closest('form')!).trigger('submit')
    await flushPromises()
    const added = vi.mocked(axios.post).mock.calls[1][1] as Record<string, unknown>
    expect(added).toMatchObject({
      name: 'deployment-catalog-profiles',
      source_location: 'https://github.com/onprem-ai/deployment-catalog.git',
      git_ref: 'main',
      git_subdirectory: 'profiles',
    })
    expect(added.dry_run).toBeUndefined()
    expect(added.model_catalog_id).toBeUndefined()
    expect(wrapper.emitted('added')).toHaveLength(1)
    wrapper.unmount()
  })

  it('shows why a source cannot be read', async () => {
    vi.mocked(axios.post).mockRejectedValue({
      isAxiosError: true,
      message: 'Request failed',
      response: { status: 422, data: { detail: '___probe___ the commit holds no directory nothing-here' } },
    })
    const wrapper = mount(CatalogAddDialog, { props: { open: false }, attachTo: document.body })
    await wrapper.setProps({ open: true })
    await flushPromises()
    await type('add-catalog-repository', 'https://10.0.4.12/acme/catalog.git')
    element('add-catalog-check-source').click()
    await flushPromises()
    expect(element('add-catalog-check-error').textContent).toContain('holds no directory nothing-here')
    wrapper.unmount()
  })

  it('adds a catalog without an upstream, sending no repository', async () => {
    vi.mocked(axios.post).mockResolvedValue({ data: { model_catalog: {} } })
    const wrapper = mount(CatalogAddDialog, { props: { open: false }, attachTo: document.body })
    await wrapper.setProps({ open: true })
    await flushPromises()
    await type('add-catalog-name', 'my-drafts')
    expect((element('add-catalog-check-source') as HTMLButtonElement).disabled).toBe(true)
    await new DOMWrapper(element('add-catalog-submit').closest('form')!).trigger('submit')
    await flushPromises()
    const added = vi.mocked(axios.post).mock.calls[0][1] as Record<string, unknown>
    expect(added).toEqual({ git_ref: 'main', name: 'my-drafts' })
    wrapper.unmount()
  })
})
