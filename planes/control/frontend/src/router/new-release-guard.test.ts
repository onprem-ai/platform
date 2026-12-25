import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import type { RouteLocationNormalized } from 'vue-router'
import { newReleaseGuard } from '@/router/new-release-guard'
import { resetControlPlaneFactsForTests, useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import { loadPage } from '@/utils/loadPage'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))
vi.mock('@/utils/loadPage', () => ({ loadPage: vi.fn(), reloadPage: vi.fn() }))

function route(name: string, fullPath: string, meta: Record<string, unknown> = {}): RouteLocationNormalized {
  return { name, fullPath, meta } as unknown as RouteLocationNormalized
}

function answering(version: string): void {
  vi.mocked(axios.get).mockResolvedValue({
    data: { control_plane_version: version, development_checkout: false, features: {} },
  })
}

const guard = (to: RouteLocationNormalized, from: RouteLocationNormalized) =>
  newReleaseGuard(to, from, () => undefined)

beforeEach(() => {
  vi.mocked(axios.get).mockReset()
  vi.mocked(loadPage).mockReset()
  resetControlPlaneFactsForTests()
})

describe('newReleaseGuard', () => {
  it('opens the next page from the control plane after it was updated', async () => {
    answering('3.0.0')
    await useControlPlaneFacts().ready()
    answering('3.1.0')
    await useControlPlaneFacts().readAgain()
    expect(guard(route('Alerts', '/alerts?severity=critical'), route('Home', '/home'))).toBe(false)
    expect(loadPage).toHaveBeenCalledExactlyOnceWith('/alerts?severity=critical')
  })

  it('stays inside the loaded UI while the control plane runs the same release', async () => {
    answering('3.0.0')
    await useControlPlaneFacts().ready()
    await useControlPlaneFacts().readAgain()
    expect(guard(route('Alerts', '/alerts'), route('Home', '/home'))).toBe(true)
    expect(loadPage).not.toHaveBeenCalled()
  })

  it('keeps the page a person is on, so nothing typed there is lost', async () => {
    answering('3.0.0')
    await useControlPlaneFacts().ready()
    answering('3.1.0')
    await useControlPlaneFacts().readAgain()
    expect(guard(route('Alerts', '/alerts?q=a'), route('Alerts', '/alerts'))).toBe(true)
    expect(guard(route('B', '/b', { pageKey: 'x' }), route('A', '/a', { pageKey: 'x' }))).toBe(true)
    expect(loadPage).not.toHaveBeenCalled()
  })
})
