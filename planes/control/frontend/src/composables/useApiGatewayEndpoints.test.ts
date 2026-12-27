/**
 * The endpoints composable shows the URLs the control plane answered, for every
 * control-plane machine, and derives none itself.
 */

import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'

import {
  resetApiGatewayEndpointsForTests,
  useApiGatewayEndpoints,
  type ApiGatewayEndpoints,
  type ControlPlaneMachineApiUrls,
} from '@/composables/useApiGatewayEndpoints'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

const axiosGet = vi.mocked(axios.get)

function machine(overrides: Partial<ControlPlaneMachineApiUrls> = {}): ControlPlaneMachineApiUrls {
  return {
    control_plane_node_id: '4cbf4a5d-0000-4000-8000-000000000001',
    hostname: 'cp-1',
    api_url: null,
    lan_api_urls: ['https://192.168.1.20'],
    lan_api_urls_unavailable_reason: null,
    plain_http_api_urls: [],
    ...overrides,
  }
}

function endpointsResponse(overrides: Partial<ApiGatewayEndpoints> = {}): ApiGatewayEndpoints {
  return {
    control_plane_machines: [machine()],
    api_url_for_examples: 'https://192.168.1.20',
    api_gateway_not_running_reason: null,
    ...overrides,
  }
}

beforeEach(() => {
  axiosGet.mockReset()
  resetApiGatewayEndpointsForTests()
})

describe('the URLs', () => {
  it('are the ones the control plane answered, and the browser fetches nothing else', async () => {
    axiosGet.mockResolvedValue({ data: endpointsResponse() })
    const fetchSpy = vi.spyOn(globalThis, 'fetch')
    const { refresh, machines, apiUrlForExamples, apiUrlChoices } = useApiGatewayEndpoints()

    expect(machines.value).toBeNull()
    await refresh()

    expect(machines.value).toEqual([machine()])
    expect(apiUrlForExamples.value).toBe('https://192.168.1.20')
    expect(apiUrlChoices.value).toEqual([{ label: 'LAN address', url: 'https://192.168.1.20' }])
    expect(fetchSpy).not.toHaveBeenCalled()
    fetchSpy.mockRestore()
  })

  it('offer the URL for examples first, and name the machine only when there are several', async () => {
    const shared = 'https://ai.example.com'
    axiosGet.mockResolvedValue({
      data: endpointsResponse({
        control_plane_machines: [
          machine({ api_url: shared, lan_api_urls: ['https://192.168.1.20', 'https://10.0.0.20'] }),
          machine({
            control_plane_node_id: '4cbf4a5d-0000-4000-8000-000000000002',
            hostname: 'cp-2',
            api_url: shared,
            lan_api_urls: ['https://192.168.1.21:8443'],
          }),
        ],
        api_url_for_examples: shared,
      }),
    })
    const { refresh, apiUrlChoices } = useApiGatewayEndpoints()

    await refresh()

    // The name both machines share is one choice.
    expect(apiUrlChoices.value).toEqual([
      { label: 'API address of cp-1', url: shared },
      { label: 'LAN address of cp-1', url: 'https://192.168.1.20' },
      { label: 'LAN address of cp-1', url: 'https://10.0.0.20' },
      { label: 'LAN address of cp-2', url: 'https://192.168.1.21:8443' },
    ])
  })

  it('carry the control plane\'s reason when there is none', async () => {
    const reason = 'This machine has no network address that other machines can reach.'
    axiosGet.mockResolvedValue({
      data: endpointsResponse({
        control_plane_machines: [
          machine({ lan_api_urls: [], lan_api_urls_unavailable_reason: reason }),
        ],
        api_url_for_examples: null,
      }),
    })
    const { refresh, noApiUrlReason, apiUrlChoices } = useApiGatewayEndpoints()

    expect(noApiUrlReason.value).toBeNull()
    await refresh()

    expect(noApiUrlReason.value).toBe(reason)
    expect(apiUrlChoices.value).toEqual([])
  })
})

describe('the shared load', () => {
  it('serves every page from one request', async () => {
    axiosGet.mockResolvedValue({ data: endpointsResponse() })
    const first = useApiGatewayEndpoints()
    const second = useApiGatewayEndpoints()
    await Promise.all([first.refresh(), second.refresh()])
    await second.refresh()

    expect(axiosGet).toHaveBeenCalledTimes(1)
    expect(second.machines.value).toEqual(first.machines.value)
  })

  it('carries the complete reason when the request fails, and asks again the next time', async () => {
    axiosGet.mockRejectedValueOnce(new Error('network is down'))
    const { refresh, error, machines } = useApiGatewayEndpoints()

    await refresh()

    expect(error.value).toContain('Failed to load the API gateway endpoints')
    expect(error.value).toContain('network is down')
    expect(machines.value).toBeNull()

    axiosGet.mockResolvedValue({ data: endpointsResponse() })
    await refresh()
    expect(error.value).toBeNull()
    expect(machines.value).toHaveLength(1)
  })

  it('refuses a response that is not the endpoints shape', async () => {
    axiosGet.mockResolvedValue({ data: { deploy_profiles: [] } })
    const { refresh, error, endpoints } = useApiGatewayEndpoints()

    await refresh()

    expect(error.value).toContain('API gateway endpoints response is invalid')
    expect(endpoints.value).toBeNull()
  })
})
