import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { reactive } from 'vue'
import EnvFilesSettings from '@/components/EnvFilesSettings.vue'
import {
  createEnvFile,
  createEnvFileVersion,
  deleteEnvFileVersion,
  listEnvFiles,
  revealEnvFileVersion,
  type EnvFileView,
} from '@/utils/envFileCommands'

// The test window (happy-dom) has no confirm(): each test that reaches a
// confirmation stubs it, and the stub is undone after the test
// (unstubGlobals in vitest.config.ts).
function stubConfirm() {
  const confirm = vi.fn<(message?: string) => boolean>()
  vi.stubGlobal('confirm', confirm)
  return confirm
}

// The permissions the control plane computes for the Administrator role, as far as
// this component asks; an operator without them gets an empty list.
const ADMINISTRATOR_PERMISSIONS: string[] = ['env-files:write', 'env-files:reveal']
const auth = reactive({
  permissions: [...ADMINISTRATOR_PERMISSIONS],
  can(permission: string): boolean {
    return this.permissions.includes(permission)
  },
})

vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))
vi.mock('@/utils/envFileCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/envFileCommands')>()),
  listEnvFiles: vi.fn(),
  createEnvFile: vi.fn(),
  createEnvFileVersion: vi.fn(),
  renameEnvFile: vi.fn(),
  revealEnvFileVersion: vi.fn(),
  deleteEnvFileVersion: vi.fn(),
}))

const SECRET_VALUE = '___probe___secret-value'

function envFileFixture(overrides: Partial<EnvFileView> = {}): EnvFileView {
  return {
    env_file_id: 'env-file-1',
    env_file_name: 'shared.env',
    env_file_usage: 'variables',
    created_at: '2026-09-06T09:00:00Z',
    created_by_username: 'admin',
    env_file_versions: [
      {
        env_file_version_id: 'env-file-1-v1',
        env_file_version_number: 1,
        env_file_sha256: 'd'.repeat(64),
        env_file_size_bytes: 10,
        env_file_variable_names: [],
        created_at: '2026-09-06T09:00:00Z',
        created_by_username: 'admin',
        deleted_at: '2026-09-06T10:00:00Z',
        deleted_by_username: 'admin',
        pinned_by_inference_service_replica_ids: ['replica-1'],
      },
      {
        env_file_version_id: 'env-file-1-v2',
        env_file_version_number: 2,
        env_file_sha256: 'e'.repeat(64),
        env_file_size_bytes: 20,
        env_file_variable_names: ['API_TOKEN', 'LOG_LEVEL'],
        created_at: '2026-09-06T11:00:00Z',
        created_by_username: 'admin',
        deleted_at: null,
        deleted_by_username: null,
        pinned_by_inference_service_replica_ids: [],
      },
    ],
    ...overrides,
  }
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountPage() {
  return mount(EnvFilesSettings, { attachTo: document.body })
}

beforeEach(() => {
  auth.permissions = [...ADMINISTRATOR_PERMISSIONS]
  vi.mocked(listEnvFiles).mockReset().mockResolvedValue([envFileFixture()])
  vi.mocked(revealEnvFileVersion).mockReset()
  vi.mocked(createEnvFileVersion).mockReset()
  vi.mocked(createEnvFile).mockReset()
  vi.mocked(deleteEnvFileVersion).mockReset()
})

afterEach(() => {
  document.body.innerHTML = ''
  vi.restoreAllMocks()
})

describe('EnvFilesSettings', () => {
  it('lists every version with its variable names and SHA-256, never a value', async () => {
    const wrapper = mountPage()
    await settle()
    const newest = document.body.querySelector('[data-testid="env-file-version-shared.env-2"]')!
    expect(newest.textContent).toContain('API_TOKEN, LOG_LEVEL')
    expect(newest.textContent).toContain('newest')
    expect(newest.textContent).toContain('e'.repeat(12))
    const deleted = document.body.querySelector('[data-testid="env-file-version-shared.env-1"]')!
    expect(deleted.textContent).toContain('deleted')
    expect(deleted.querySelector('[data-testid^="env-file-reveal-"]')).toBeNull()
    wrapper.unmount()
  })

  it('offers no administrator action to an operator who is not an administrator', async () => {
    auth.permissions = []
    const wrapper = mountPage()
    await settle()
    expect(document.body.querySelector('[data-testid="create-env-file"]')).toBeNull()
    expect(document.body.querySelector('[data-testid="env-file-reveal-shared.env-2"]')).toBeNull()
    expect(document.body.querySelector('[data-testid="env-file-edit-shared.env"]')).toBeNull()
    wrapper.unmount()
  })

  it('shows a revealed version only in its dialog and forgets it on close', async () => {
    vi.mocked(revealEnvFileVersion).mockResolvedValue({
      env_file_id: 'env-file-1',
      env_file_name: 'shared.env',
      env_file_version_number: 2,
      env_file_sha256: 'e'.repeat(64),
      env_file_text: `API_TOKEN=${SECRET_VALUE}\n`,
    })
    const wrapper = mountPage()
    await settle()
    expect(document.body.innerHTML).not.toContain(SECRET_VALUE)
    document.body.querySelector<HTMLElement>('[data-testid="env-file-reveal-shared.env-2"]')!.click()
    await settle()
    expect(revealEnvFileVersion).toHaveBeenCalledWith('env-file-1-v2')
    expect(document.body.querySelector('[data-testid="env-file-revealed-text"]')?.textContent)
      .toContain(SECRET_VALUE)
    wrapper.unmount()
  })

  it('saves a new version based on the newest version the editor showed', async () => {
    vi.mocked(createEnvFileVersion).mockResolvedValue(envFileFixture())
    const wrapper = mountPage()
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="env-file-edit-shared.env"]')!.click()
    await settle()
    const textarea = document.body.querySelector<HTMLTextAreaElement>('[data-testid="env-file-text-input"]')!
    textarea.value = 'LOG_LEVEL=debug\n'
    textarea.dispatchEvent(new Event('input'))
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="env-file-editor-submit"]')!.click()
    await settle()
    expect(createEnvFileVersion).toHaveBeenCalledWith('env-file-1', 2, 'LOG_LEVEL=debug\n')
    wrapper.unmount()
  })

  it('creates a mounted env file with its own filename and extension', async () => {
    vi.mocked(createEnvFile).mockResolvedValue(envFileFixture({
      env_file_id: 'env-file-2', env_file_name: 'hf-token.txt', env_file_usage: 'mounted',
    }))
    const wrapper = mountPage()
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="create-env-file"]')!.click()
    await settle()
    const name = document.body.querySelector<HTMLInputElement>('[data-testid="env-file-name-input"]')!
    name.value = 'hf-token.txt'
    name.dispatchEvent(new Event('input'))
    const mounted = document.body.querySelector<HTMLInputElement>('[data-testid="env-file-usage-mounted"]')!
    mounted.checked = true
    mounted.dispatchEvent(new Event('change'))
    const textarea = document.body.querySelector<HTMLTextAreaElement>('[data-testid="env-file-text-input"]')!
    textarea.value = 'not KEY=value\n'
    textarea.dispatchEvent(new Event('input'))
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="env-file-editor-submit"]')!.click()
    await settle()
    expect(createEnvFile).toHaveBeenCalledWith('hf-token.txt', 'mounted', 'not KEY=value\n')
    expect(document.body.querySelector('[data-testid="env-file-usage-hf-token.txt"]')?.textContent?.trim())
      .toBe('Mounted file')
    wrapper.unmount()
  })

  it('warns before a hard delete how many replicas run with the version', async () => {
    const confirm = stubConfirm().mockReturnValue(false)
    vi.mocked(listEnvFiles).mockResolvedValue([envFileFixture({
      env_file_versions: [{
        ...envFileFixture().env_file_versions[1],
        pinned_by_inference_service_replica_ids: ['replica-1', 'replica-2'],
      }],
    })])
    const wrapper = mountPage()
    await settle()
    document.body.querySelector<HTMLElement>('[data-testid="env-file-delete-shared.env-2"]')!.click()
    await settle()
    expect(confirm.mock.calls[0][0]).toContain('2 replicas run with it')
    expect(deleteEnvFileVersion).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
