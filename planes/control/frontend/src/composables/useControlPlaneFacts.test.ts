import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import {
  resetControlPlaneFactsForTests,
  useControlPlaneFacts,
} from '@/composables/useControlPlaneFacts'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

beforeEach(() => {
  vi.mocked(axios.get).mockReset()
  resetControlPlaneFactsForTests()
})

describe('useControlPlaneFacts', () => {
  it('asks the control plane once per page load, however many places read it', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: { control_plane_version: '3.0.0', development_checkout: false, features: {} },
    })
    const first = useControlPlaneFacts()
    const second = useControlPlaneFacts()
    await first.ready()
    await second.ready()
    expect(axios.get).toHaveBeenCalledTimes(1)
    expect(axios.get).toHaveBeenCalledWith('/api/version')
  })

  it('follows the control plane\'s flags, and keeps a flagged feature off until it answered', async () => {
    let answer!: (value: unknown) => void
    vi.mocked(axios.get).mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const facts = useControlPlaneFacts()
    expect(facts.featureEnabled('devops_agent')).toBe(false)

    answer({
      data: {
        control_plane_version: '3.0.0',
        development_checkout: true,
        features: { devops_agent: true },
      },
    })
    await facts.ready()
    expect(facts.featureEnabled('devops_agent')).toBe(true)
  })

  it('keeps every flagged feature off when the control plane cannot answer', async () => {
    vi.mocked(axios.get).mockRejectedValue(new Error('Network Error'))
    const facts = useControlPlaneFacts()
    await facts.ready()
    expect(facts.featureEnabled('devops_agent')).toBe(false)
    expect(facts.failureDetail.value).toContain('Network Error')
  })

  it('shows the new version when it is read again after an update', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_version: '3.0.0', development_checkout: false, features: {} } })
    const facts = useControlPlaneFacts()
    await facts.ready()
    expect(facts.newReleaseRuns.value).toBe(false)
    vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_version: '3.1.0', development_checkout: false, features: {} } })
    await facts.readAgain()
    expect(facts.reportedVersion.value).toBe('3.1.0')
    expect(facts.newReleaseRuns.value).toBe(true)
  })

  it('keeps the last answer when reading it again fails', async () => {
    const warned = vi.spyOn(console, 'warn').mockImplementation(() => undefined)
    vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_version: '3.0.0', development_checkout: false, features: { locations: true } } })
    const facts = useControlPlaneFacts()
    await facts.ready()
    vi.mocked(axios.get).mockRejectedValue(new Error('___probe___ refused'))
    await facts.readAgain()
    expect(facts.reportedVersion.value).toBe('3.0.0')
    expect(facts.featureEnabled('locations')).toBe(true)
    expect(facts.newReleaseRuns.value).toBe(false)
    expect(String(warned.mock.calls[0]?.[0])).toContain('___probe___ refused')
    warned.mockRestore()
  })
})
