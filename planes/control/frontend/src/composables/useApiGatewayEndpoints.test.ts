/**
 * The endpoints composable shows the LAN URL the way the mode says: the stored
 * manual statement in 'manual' mode, and in 'automatic' mode the URL the control
 * plane detected (or its reason why there is none). The browser checks nothing
 * itself, so detection works on a computer that does not trust the inference
 * port's certificate.
 */

import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'

import {
  resetApiGatewayEndpointsForTests,
  useApiGatewayEndpoints,
  type ApiGatewayEndpoints,
} from '@/composables/useApiGatewayEndpoints'

vi.mock('axios', () => ({ default: { get: vi.fn() } }))

const axiosGet = vi.mocked(axios.get)

function endpointsResponse(
  overrides: Partial<ApiGatewayEndpoints> = {},
): ApiGatewayEndpoints {
  return {
    api_gateway_lan_base_url: null,
    api_gateway_lan_base_url_mode: 'automatic',
    api_gateway_public_base_url: null,
    api_gateway_lan_base_url_detected: 'https://192.168.1.20',
    api_gateway_lan_base_url_detection_unavailable_reason: null,
    ...overrides,
  }
}

beforeEach(() => {
  axiosGet.mockReset()
  resetApiGatewayEndpointsForTests()
})

describe('manual mode', () => {
  it('uses the stored statement and shows no detection', async () => {
    axiosGet.mockResolvedValue({
      data: endpointsResponse({
        api_gateway_lan_base_url: 'http://10.0.0.5:8450',
        api_gateway_lan_base_url_mode: 'manual',
        api_gateway_lan_base_url_detected: null,
      }),
    })
    const { refresh, lanBaseUrl, lanBaseUrlMode, lanUrlDetection } = useApiGatewayEndpoints()

    await refresh()

    expect(lanBaseUrl.value).toBe('http://10.0.0.5:8450')
    expect(lanBaseUrlMode.value).toBe('manual')
    expect(lanUrlDetection.value).toBeNull()
  })
})

describe('automatic mode', () => {
  it('shows the URL the control plane detected, and the browser fetches nothing else', async () => {
    axiosGet.mockResolvedValue({ data: endpointsResponse() })
    const fetchSpy = vi.spyOn(globalThis, 'fetch')
    const { refresh, lanBaseUrl, lanUrlDetection } = useApiGatewayEndpoints()

    await refresh()

    expect(lanBaseUrl.value).toBe('https://192.168.1.20')
    expect(lanUrlDetection.value).toEqual({
      status: 'detected',
      base_url: 'https://192.168.1.20',
    })
    expect(fetchSpy).not.toHaveBeenCalled()
    fetchSpy.mockRestore()
  })

  it('shows the control plane\'s reason when it detected none', async () => {
    const reason = 'The API gateway is not answering, so there is no LAN URL to show.'
    axiosGet.mockResolvedValue({
      data: endpointsResponse({
        api_gateway_lan_base_url_detected: null,
        api_gateway_lan_base_url_detection_unavailable_reason: reason,
      }),
    })
    const { refresh, lanBaseUrl, lanUrlDetection } = useApiGatewayEndpoints()

    await refresh()

    expect(lanBaseUrl.value).toBeNull()
    expect(lanUrlDetection.value).toEqual({ status: 'unavailable', reason })
  })
})

describe('the shared load', () => {
  it('serves every page from one request, and reload after a save', async () => {
    axiosGet.mockResolvedValue({
      data: endpointsResponse({
        api_gateway_lan_base_url: 'http://10.0.0.5:8450',
        api_gateway_lan_base_url_mode: 'manual',
      }),
    })
    const first = useApiGatewayEndpoints()
    await first.refresh()
    const second = useApiGatewayEndpoints()
    await second.refresh()

    expect(axiosGet).toHaveBeenCalledTimes(1)

    axiosGet.mockResolvedValue({
      data: endpointsResponse({
        api_gateway_lan_base_url: 'http://10.0.0.6:8450',
        api_gateway_lan_base_url_mode: 'manual',
      }),
    })
    await second.reload()

    expect(axiosGet).toHaveBeenCalledTimes(2)
    expect(second.lanBaseUrl.value).toBe('http://10.0.0.6:8450')
    expect(first.lanBaseUrl.value).toBe('http://10.0.0.6:8450')
  })

  it('carries the complete reason when the endpoints request fails', async () => {
    axiosGet.mockRejectedValue(new Error('network is down'))
    const { refresh, error, lanBaseUrl } = useApiGatewayEndpoints()

    await refresh()

    expect(error.value).toContain('Failed to load the API gateway endpoints')
    expect(error.value).toContain('network is down')
    expect(lanBaseUrl.value).toBeNull()
  })

  it('refuses a response that is not the endpoints shape', async () => {
    axiosGet.mockResolvedValue({ data: { deploy_profiles: [] } })
    const { refresh, error, endpoints } = useApiGatewayEndpoints()

    await refresh()

    expect(error.value).toContain('API gateway endpoints response is invalid')
    expect(endpoints.value).toBeNull()
  })
})
