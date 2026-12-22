import { beforeEach, describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import type { RouteLocationNormalized } from 'vue-router'
import { authenticationGuard } from '@/router/authentication-guard'
import { takeKeptFragment } from '@/utils/authRedirect'

// The guard sends a browser without a session to the login page and names the page to
// come back to. A fragment stays in the browser (utils/authRedirect.ts): the link an AI
// agent sends carries its values there (/mcp-access/confirm#agent-key-half-digest=...).
const auth = reactive({
  setupRequired: false,
  isAuthenticated: false,
  ensureInitialized: async () => undefined,
})
vi.mock('@/stores/auth', () => ({ useAuthStore: () => auth }))

function to(fullPath: string, isPublic = false): RouteLocationNormalized {
  return {
    path: fullPath.split(/[?#]/)[0],
    fullPath,
    matched: [{ meta: { public: isPublic } }],
  } as unknown as RouteLocationNormalized
}

const from = to('/')

beforeEach(() => {
  sessionStorage.clear()
  auth.setupRequired = false
  auth.isAuthenticated = false
})

describe('authenticationGuard', () => {
  it('lets a signed-in browser through', async () => {
    auth.isAuthenticated = true
    expect(await authenticationGuard(to('/servers'), from, () => undefined)).toBe(true)
  })

  it('lets a public page through without a session', async () => {
    expect(await authenticationGuard(to('/login', true), from, () => undefined)).toBe(true)
  })

  it('sends a browser without a session to the login page, with the page to come back to', async () => {
    expect(await authenticationGuard(to('/servers?node=a'), from, () => undefined)).toBe(
      '/login?redirect=%2Fservers%3Fnode%3Da',
    )
  })

  it('keeps the fragment of the link an AI agent sent in the browser, never in the login address', async () => {
    const path = '/mcp-access/confirm'
    const fragment = '#agent-key-half-digest=abc&ticket=t.1&name=agent-a'
    const login = await authenticationGuard(to(path + fragment), from, () => undefined)

    expect(login).toBe('/login?redirect=%2Fmcp-access%2Fconfirm')
    expect(String(login)).not.toContain('ticket')
    // The page takes it back after the sign-in.
    expect(takeKeptFragment(path)).toBe(fragment)
  })

  it('sends everything but the recovery page to setup while setup is required', async () => {
    auth.setupRequired = true
    expect(await authenticationGuard(to('/servers'), from, () => undefined)).toBe('/setup')
    expect(await authenticationGuard(to('/recovery'), from, () => undefined)).toBe(true)
  })
})
