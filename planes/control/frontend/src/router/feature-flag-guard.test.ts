import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import type { RouteLocationNormalized } from 'vue-router'
import { featureFlagGuard } from '@/router/feature-flag-guard'
import { RouteNames } from '@/router/route-names'
import { resetControlPlaneFactsForTests } from '@/composables/useControlPlaneFacts'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

function to(meta: Record<string, unknown>): RouteLocationNormalized {
  return { meta } as unknown as RouteLocationNormalized
}

function answering(features: Record<string, boolean>): void {
  vi.mocked(axios.get).mockResolvedValue({
    data: { control_plane_version: '3.0.0', development_checkout: false, features },
  })
}

beforeEach(() => {
  vi.mocked(axios.get).mockReset()
  resetControlPlaneFactsForTests()
})

describe('featureFlagGuard', () => {
  it('lets a page without a flag through without asking', async () => {
    expect(await featureFlagGuard(to({ title: 'x' }), to({}), () => undefined)).toBe(true)
    expect(axios.get).not.toHaveBeenCalled()
  })

  it('opens a flagged page the control plane has on', async () => {
    answering({ devops_agent: true })
    expect(await featureFlagGuard(to({ featureFlag: 'devops_agent' }), to({}), () => undefined))
      .toBe(true)
  })

  it('sends a flagged page the control plane has off to the home page', async () => {
    answering({ devops_agent: false })
    expect(await featureFlagGuard(to({ featureFlag: 'devops_agent' }), to({}), () => undefined))
      .toEqual({ name: RouteNames.Home })
  })
})
