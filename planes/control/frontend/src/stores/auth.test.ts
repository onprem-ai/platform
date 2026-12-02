import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import axios from 'axios'
import { useAuthStore } from '@/stores/auth'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))
vi.mock('@/utils/authRedirect', () => ({ redirectToLogin: vi.fn() }))

const ACCOUNT_URL = 'https://keycloak.___probe___.invalid/realms/acme/account'

function status(accountManagementUrl: string | null) {
  return {
    setup_required: false,
    authenticated: true,
    user: { username: '___probe___-bob', email: null, roles: ['viewer'], permissions: [] },
    single_sign_on: null,
    account_recovery: null,
    account_management_url: accountManagementUrl,
  }
}

beforeEach(() => {
  setActivePinia(createPinia())
  vi.mocked(axios.get).mockReset()
  vi.mocked(axios.post).mockReset()
})

describe('the account management link', () => {
  it('is what the control plane named for this session', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: status(ACCOUNT_URL) })
    const store = useAuthStore()
    await store.fetchUser()
    expect(store.accountManagementUrl).toBe(ACCOUNT_URL)
  })

  it('is absent when the control plane names none', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: status(null) })
    const store = useAuthStore()
    await store.fetchUser()
    expect(store.accountManagementUrl).toBeNull()
  })

  it('goes with the session: a password sign-in after it has none', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: status(ACCOUNT_URL) })
    const store = useAuthStore()
    await store.fetchUser()
    store.invalidateSession('___probe___ signed out')
    expect(store.accountManagementUrl).toBeNull()

    vi.mocked(axios.get).mockResolvedValue({ data: status(ACCOUNT_URL) })
    await store.fetchUser()
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        username: '___probe___-admin',
        email: null,
        roles: ['administrator'],
        permissions: ['users:write'],
      },
    })
    await store.login({ username: '___probe___-admin', password: '___probe___' })
    expect(store.accountManagementUrl).toBeNull()
  })
})
