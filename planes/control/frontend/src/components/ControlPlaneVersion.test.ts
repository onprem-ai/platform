import { readdir, readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import axios from 'axios'
import ControlPlaneVersion from '@/components/ControlPlaneVersion.vue'
import { resetControlPlaneFactsForTests } from '@/composables/useControlPlaneFacts'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

function mountVersion() {
  return mount(ControlPlaneVersion, { attachTo: document.body })
}

beforeEach(() => {
  vi.mocked(axios.get).mockReset()
  // The answer is shared per page load; every test is a fresh page load.
  resetControlPlaneFactsForTests()
})

afterEach(() => {
  document.body.innerHTML = ''
})

describe('ControlPlaneVersion', () => {
  it('asks the control plane rather than trusting its own bundle', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_version: '3.0.0' } })

    mountVersion()
    await settle()

    expect(axios.get).toHaveBeenCalledWith('/api/version')
  })

  it('shows the version the control plane reported', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_version: '3.0.0' } })

    const wrapper = mountVersion()
    await settle()

    expect(wrapper.get('[data-testid="control-plane-version"]').text()).toBe('3.0.0')
    expect(wrapper.get('[data-testid="control-plane-version"]').attributes('title')).toBe(
      'Control plane version 3.0.0',
    )
  })

  it('shows no dev badge on an installed control plane', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: { control_plane_version: '3.0.0', development_checkout: false },
    })

    const wrapper = mountVersion()
    await settle()

    expect(wrapper.find('[data-testid="control-plane-version-dev"]').exists()).toBe(false)
  })

  it('appends a dev badge when the control plane runs from a development checkout', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: { control_plane_version: '3.0.0', development_checkout: true },
    })

    const wrapper = mountVersion()
    await settle()

    const version = wrapper.get('[data-testid="control-plane-version"]')
    expect(version.text()).toBe('3.0.0dev')
    expect(wrapper.get('[data-testid="control-plane-version-dev"]').text()).toBe('dev')
    expect(version.attributes('title')).toBe(
      'Control plane version 3.0.0, running from a development checkout',
    )
  })

  it('says it is not reported and keeps the reason when the control plane cannot answer', async () => {
    vi.mocked(axios.get).mockRejectedValue({
      response: { status: 503, data: { detail: 'Control plane is starting up' } },
    })

    const wrapper = mountVersion()
    await settle()

    const version = wrapper.get('[data-testid="control-plane-version"]')
    expect(version.text()).toBe('Not reported')
    expect(version.attributes('title')).toContain('Control plane is starting up')
  })

  it('keeps a plain transport failure as the reason', async () => {
    vi.mocked(axios.get).mockRejectedValue(new Error('Network Error'))

    const wrapper = mountVersion()
    await settle()

    expect(wrapper.get('[data-testid="control-plane-version"]').attributes('title')).toContain(
      'Network Error',
    )
  })

  it('treats a reported empty version as not reported rather than showing a blank', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_version: '' } })

    const wrapper = mountVersion()
    await settle()

    expect(wrapper.get('[data-testid="control-plane-version"]').text()).toBe('Not reported')
  })

  it('is never fed a version baked into the bundle', async () => {
    // A build-time version would describe this bundle, not the control plane serving the API, and
    // would keep advertising an old release after the control plane was upgraded. Read it at runtime.
    const viteConfig = await readFile(join(process.cwd(), 'vite.config.js'), 'utf-8')
    const sourceRoot = join(process.cwd(), 'src')
    const sources = (await readdir(sourceRoot, { recursive: true }))
      // This file names the ban it enforces, so it is the one source allowed to contain it.
      .filter((entry) => typeof entry === 'string' && /\.(ts|vue|js)$/.test(entry) && !entry.endsWith('ControlPlaneVersion.test.ts'))
      .map((entry) => join(sourceRoot, entry))
    const bakedInto = await Promise.all(
      sources.map(async (sourcePath) => {
        const text = await readFile(sourcePath, 'utf-8')
        return /VITE_[A-Z_]*VERSION|__APP_VERSION__/.test(text) ? sourcePath : null
      }),
    )

    expect(viteConfig).not.toMatch(/VITE_[A-Z_]*VERSION|__APP_VERSION__/)
    expect(bakedInto.filter(Boolean)).toEqual([])
  })
})
