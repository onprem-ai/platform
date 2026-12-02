import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { toast } from 'vue-sonner'

import PlaygroundGatewaySelector from '@/components/playground/PlaygroundGatewaySelector.vue'
import { useApiKeys, type ApiGatewayKeyView } from '@/composables/useApiKeys'

vi.mock('vue-sonner', () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}))

// The factory owns the shared state (it runs before this file's module body,
// so module-level consts cannot be referenced from it); the test reaches the
// same instances by calling the composable, exactly as the component does.
vi.mock('@/composables/useApiKeys', async () => {
  const { ref } = await import('vue')
  const apiKeys = ref<Array<Record<string, unknown>>>([])
  const fetchApiKeys = vi.fn()
  const revealApiSecret = vi.fn()
  return { useApiKeys: () => ({ apiKeys, fetchApiKeys, revealApiSecret }) }
})

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ can: () => true }),
}))

// The mocked composable's functions are vi.fn()s; the component's own type
// hides that, so the test reads them through vi.mocked.
const { apiKeys } = useApiKeys()
const fetchApiKeys = vi.mocked(useApiKeys().fetchApiKeys)
const revealApiSecret = vi.mocked(useApiKeys().revealApiSecret)

const ENDPOINT_OPTIONS = [
  { type: 'public', label: 'Gateway public endpoint', baseUrl: 'https://gw.example' },
] as const

function keyFixture(name: string): ApiGatewayKeyView {
  return {
    api_gateway_key_id: `id-${name}`,
    name,
    key_prefix: 'onprem-abc',
    created_at: '2026-09-06T09:00:00Z',
    created_by_username: '___probe___-admin',
    revoked_at: null,
    secret_stored: true,
    secret_unavailable_reason: null,
    regenerate_unavailable_reason: null,
    revoke_unavailable_reason: null,
    last_used_at: null,
    total_tokens: null,
  }
}

let wrapper: VueWrapper | null = null

const settle = () => new Promise((resolve) => setTimeout(resolve, 0))

async function settleTimes(count: number): Promise<void> {
  for (let attempt = 0; attempt < count; attempt += 1) {
    await settle()
  }
}

beforeEach(() => {
  // restoreMocks wipes implementations between tests, so the defaults are
  // (re)installed here, per test.
  apiKeys.value = []
  fetchApiKeys.mockReset().mockResolvedValue(undefined)
  revealApiSecret.mockReset().mockResolvedValue({ name: 'service-playground', key: 'onprem-revealed' })
  vi.mocked(toast.error).mockReset()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

function mountSelector(): VueWrapper {
  wrapper = mount(PlaygroundGatewaySelector, {
    props: {
      selectedEndpointType: null,
      endpointOptions: [...ENDPOINT_OPTIONS],
      configurationError: null,
    },
    attachTo: document.body,
  })
  return wrapper
}

describe('the playground gateway selector', () => {
  it('auto-picks the playground key after the keys load', async () => {
    apiKeys.value = [keyFixture('service-smoke-test'), keyFixture('service-playground')]
    const mounted = mountSelector()
    await settleTimes(5)

    expect(fetchApiKeys).toHaveBeenCalled()
    // The exact-name match wins over an earlier list position.
    expect(revealApiSecret).toHaveBeenCalledWith('id-service-playground')
    // The revealed key takes the paste seat: the panels read one source.
    const input = document.body.querySelector<HTMLInputElement>('#playground-api-key')
    expect(input?.value).toBe('onprem-revealed')
    expect(mounted.emitted('update:pastedApiKey')?.at(-1)).toEqual(['onprem-revealed'])
  })

  it('leaves the seat empty when no playground key exists', async () => {
    apiKeys.value = [keyFixture('ops key')]
    mountSelector()
    await settleTimes(5)

    expect(revealApiSecret).not.toHaveBeenCalled()
    const input = document.body.querySelector<HTMLInputElement>('#playground-api-key')
    expect(input?.value).toBe('')
  })

  it('shows no helper paragraph under the key field', async () => {
    mountSelector()
    await settleTimes(3)

    const text = document.body.textContent ?? ''
    expect(text).not.toContain('Paste a key to run requests')
    expect(text).not.toContain('memory only')
    expect(text).not.toContain('Keys are created on')
  })
})
