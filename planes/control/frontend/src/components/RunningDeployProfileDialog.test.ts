import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import RunningDeployProfileDialog from '@/components/RunningDeployProfileDialog.vue'
import { getRunningDeployProfile, type RunningDeployProfileView } from '@/utils/inferenceServiceCommands'

vi.mock('@/utils/inferenceServiceCommands', () => ({ getRunningDeployProfile: vi.fn() }))
vi.mock('@/components/CodeEditor.vue', () => ({
  default: {
    props: ['modelValue', 'readonly', 'language'],
    template: '<textarea data-testid="code-editor" :value="modelValue" :readonly="readonly" />',
  },
}))

const PROFILE: RunningDeployProfileView = {
  inference_service_id: '___probe___-service',
  model_catalog_id: 'onprem-ai',
  model_catalog_revision_id: '___probe___-revision',
  deploy_profile_path: 'rtx6k/___probe___',
  deploy_profile_edited: true,
  files: [
    { relative_path: 'ai-deploy.yaml', size_bytes: 20, sha256: 'a'.repeat(64), content: '___probe___: edited\n', language: 'yaml', differs_from_catalog_profile: true, diff_from_catalog_profile: null },
    { relative_path: 'compose.yaml', size_bytes: 20, sha256: 'b'.repeat(64), content: '___probe___: same\n', language: 'yaml', differs_from_catalog_profile: false, diff_from_catalog_profile: null },
    { relative_path: 'logo.png', size_bytes: 2048, sha256: 'c'.repeat(64), content: null, language: null, differs_from_catalog_profile: false, diff_from_catalog_profile: null },
  ],
}

const byTestId = <T extends HTMLElement = HTMLElement>(testId: string): T | null =>
  document.body.querySelector<T>(`[data-testid="${testId}"]`)

function mountDialog() {
  return mount(RunningDeployProfileDialog, {
    attachTo: document.body,
    props: { open: true, inferenceServiceId: '___probe___-service', title: '___probe___-model' },
  })
}

afterEach(() => {
  document.body.innerHTML = ''
})

describe('the running deploy profile dialog', () => {
  it('shows a spinner, then opens the first changed file read-only and marks it', async () => {
    let answer: (value: RunningDeployProfileView) => void = () => {}
    vi.mocked(getRunningDeployProfile).mockReset().mockImplementation(() => new Promise((resolve) => { answer = resolve }))
    const wrapper = mountDialog()
    await flushPromises()
    expect(byTestId('running-deploy-profile-loading')).not.toBeNull()

    answer(PROFILE)
    await flushPromises()
    expect(byTestId('running-deploy-profile-state')!.textContent).toContain('Edited at deploy')
    const select = byTestId<HTMLSelectElement>('running-deploy-profile-file')!
    expect(select.value).toBe('ai-deploy.yaml')
    expect(select.textContent).toContain('ai-deploy.yaml (changed)')
    expect(byTestId<HTMLTextAreaElement>('code-editor')!.readOnly).toBe(true)
    expect(byTestId<HTMLTextAreaElement>('code-editor')!.value).toBe('___probe___: edited\n')

    select.value = 'logo.png'
    select.dispatchEvent(new Event('change'))
    await flushPromises()
    expect(byTestId('running-deploy-profile-not-text')!.textContent).toContain('c'.repeat(64))
    wrapper.unmount()
  })

  it('says why when the control plane cannot answer', async () => {
    vi.mocked(getRunningDeployProfile).mockReset().mockRejectedValue(new Error('___probe___ unreachable'))
    const wrapper = mountDialog()
    await flushPromises()
    expect(byTestId('running-deploy-profile-error')).not.toBeNull()
    wrapper.unmount()
  })
})
